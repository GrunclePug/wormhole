package rendezvous

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// RandomHex returns n random bytes formatted as a lowercase hex string.
func RandomHex(n int) string {
	buf := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}

// Client manages the WebSocket connection to the Rendezvous / Mailbox Server.
type Client struct {
	relayURL string
	appID    string
	side     string

	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	writeMu sync.Mutex

	welcomeChan  chan map[string]any
	allocateChan chan string
	claimChan    chan string
	releaseChan  chan struct{}
	closeChan    chan struct{}
	errChan      chan error

	// Message listeners: map from phase to channel
	phaseSubscribers map[string]chan *MessageMsg
	// All messages channel
	allMessages chan *MessageMsg
	// Unhandled messages buffer
	bufferedMessages []*MessageMsg
}

// NewClient initializes a Client.
func NewClient(relayURL, appID, side string) *Client {
	if relayURL == "" {
		relayURL = DefaultRelayURL
	}
	if appID == "" {
		appID = DefaultAppID
	}
	if side == "" {
		side = RandomHex(8) // 16 hex chars (8 bytes)
	}
	return &Client{
		relayURL:         relayURL,
		appID:            appID,
		side:             side,
		welcomeChan:      make(chan map[string]any, 1),
		allocateChan:     make(chan string, 1),
		claimChan:        make(chan string, 1),
		releaseChan:      make(chan struct{}, 1),
		closeChan:        make(chan struct{}, 1),
		errChan:          make(chan error, 1),
		phaseSubscribers: make(map[string]chan *MessageMsg),
		allMessages:      make(chan *MessageMsg, 64),
	}
}

// Side returns the local side identifier.
func (c *Client) Side() string {
	return c.side
}

// AppID returns the bound application identifier.
func (c *Client) AppID() string {
	return c.appID
}

// Connect dials the WebSocket relay server and binds the appID and side.
func (c *Client) Connect(ctx context.Context) error {
	c.ctx, c.cancel = context.WithCancel(ctx)

	conn, _, err := websocket.Dial(c.ctx, c.relayURL, nil)
	if err != nil {
		return fmt.Errorf("connecting to relay %s: %w", c.relayURL, err)
	}
	c.conn = conn

	go c.readLoop()

	// Wait for welcome message or timeout
	select {
	case <-c.welcomeChan:
		// Welcome received
	case err := <-c.errChan:
		return fmt.Errorf("error waiting for welcome: %w", err)
	case <-c.ctx.Done():
		return c.ctx.Err()
	case <-time.After(10 * time.Second):
		// Welcome is optional or may be delayed, proceed to bind
	}

	// Send bind command
	bind := NewBindMsg(c.appID, c.side)
	if err := c.sendJSON(c.ctx, bind); err != nil {
		return fmt.Errorf("sending bind: %w", err)
	}

	return nil
}

func (c *Client) sendJSON(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	// The Python server expects binary WebSocket frames
	return c.conn.Write(ctx, websocket.MessageBinary, data)
}

func (c *Client) readLoop() {
	defer func() {
		c.conn.Close(websocket.StatusNormalClosure, "read loop ended")
	}()

	for {
		msgType, data, err := c.conn.Read(c.ctx)
		if err != nil {
			select {
			case <-c.ctx.Done():
			default:
				select {
				case c.errChan <- err:
				default:
				}
			}
			return
		}

		if msgType != websocket.MessageBinary && msgType != websocket.MessageText {
			continue
		}

		var base BaseMessage
		if err := json.Unmarshal(data, &base); err != nil {
			continue
		}

		c.handleServerMessage(base.Type, data)
	}
}

func (c *Client) handleServerMessage(msgType string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()

	switch msgType {
	case "welcome":
		var msg WelcomeMsg
		if err := json.Unmarshal(data, &msg); err == nil {
			select {
			case c.welcomeChan <- msg.Welcome:
			default:
			}
		}

	case "allocated":
		var msg AllocatedMsg
		if err := json.Unmarshal(data, &msg); err == nil {
			select {
			case c.allocateChan <- msg.Nameplate:
			default:
			}
		}

	case "claimed":
		var msg ClaimedMsg
		if err := json.Unmarshal(data, &msg); err == nil {
			select {
			case c.claimChan <- msg.Mailbox:
			default:
			}
		}

	case "released":
		select {
		case c.releaseChan <- struct{}{}:
		default:
		}

	case "closed":
		select {
		case c.closeChan <- struct{}{}:
		default:
		}

	case "message":
		var msg MessageMsg
		if err := json.Unmarshal(data, &msg); err == nil {
			// Dispatch to phase subscriber if any
			if ch, ok := c.phaseSubscribers[msg.Phase]; ok {
				select {
				case ch <- &msg:
				default:
				}
			} else {
				// Buffer unhandled message
				c.bufferedMessages = append(c.bufferedMessages, &msg)
			}
			// Also send to allMessages
			select {
			case c.allMessages <- &msg:
			default:
			}
		}

	case "error":
		var msg ErrorMsg
		if err := json.Unmarshal(data, &msg); err == nil {
			err := fmt.Errorf("relay server error: %s", msg.Error)
			select {
			case c.errChan <- err:
			default:
			}
		}
	}
}

// Allocate requests a new nameplate from the server.
func (c *Client) Allocate(ctx context.Context) (string, error) {
	if err := c.sendJSON(ctx, AllocateMsg{Type: "allocate"}); err != nil {
		return "", err
	}
	select {
	case nameplate := <-c.allocateChan:
		return nameplate, nil
	case err := <-c.errChan:
		return "", err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Claim claims a nameplate and returns the associated mailbox ID.
func (c *Client) Claim(ctx context.Context, nameplate string) (string, error) {
	if err := c.sendJSON(ctx, ClaimMsg{Type: "claim", Nameplate: nameplate}); err != nil {
		return "", err
	}
	select {
	case mailbox := <-c.claimChan:
		return mailbox, nil
	case err := <-c.errChan:
		return "", err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Release releases a claimed nameplate.
func (c *Client) Release(ctx context.Context, nameplate string) error {
	if err := c.sendJSON(ctx, ReleaseMsg{Type: "release", Nameplate: nameplate}); err != nil {
		return err
	}
	select {
	case <-c.releaseChan:
		return nil
	case err := <-c.errChan:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Open opens a mailbox and subscribes to its message stream.
func (c *Client) Open(ctx context.Context, mailbox string) error {
	return c.sendJSON(ctx, OpenMsg{Type: "open", Mailbox: mailbox})
}

// Add posts a message to the open mailbox. Body bytes will be hex-encoded.
func (c *Client) Add(ctx context.Context, phase string, body []byte) error {
	msg := AddMsg{
		Type:  "add",
		Phase: phase,
		Body:  hex.EncodeToString(body),
		ID:    RandomHex(4),
	}
	return c.sendJSON(ctx, msg)
}

// WaitForPhase waits for a message on a given phase from the peer (filtering out our own side).
func (c *Client) WaitForPhase(ctx context.Context, phase string) (*MessageMsg, error) {
	c.mu.Lock()
	// Check if already buffered
	for i, m := range c.bufferedMessages {
		if m.Phase == phase && m.Side != c.side {
			// Remove from buffer and return
			c.bufferedMessages = append(c.bufferedMessages[:i], c.bufferedMessages[i+1:]...)
			c.mu.Unlock()
			return m, nil
		}
	}

	ch := make(chan *MessageMsg, 4)
	c.phaseSubscribers[phase] = ch
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.phaseSubscribers, phase)
		c.mu.Unlock()
	}()

	for {
		select {
		case msg := <-ch:
			if msg.Side != c.side {
				return msg, nil
			}
			// Ignore echoes of our own messages
		case err := <-c.errChan:
			return nil, err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Close closes the open mailbox and WebSocket connection.
func (c *Client) Close(ctx context.Context, mailbox, mood string) error {
	if mood == "" {
		mood = "happy"
	}
	_ = c.sendJSON(ctx, CloseMsg{Type: "close", Mailbox: mailbox, Mood: mood})

	select {
	case <-c.closeChan:
	case <-time.After(2 * time.Second):
	case <-ctx.Done():
	}

	if c.cancel != nil {
		c.cancel()
	}
	if c.conn != nil {
		_ = c.conn.Close(websocket.StatusNormalClosure, "closed")
	}
	return nil
}
