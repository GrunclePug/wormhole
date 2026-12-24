// Package rendezvous connects two clients through a Magic Wormhole mailbox
// server and establishes the shared key between them. The server is untrusted:
// it sees nameplates, sizes and timing, never keys or contents.
package rendezvous

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	// maxFrame bounds one WebSocket message from the server. A mailbox body is
	// hex inside JSON, so it is a little over twice the plaintext.
	maxFrame = 16 << 20

	// maxPending bounds the peer messages held until someone asks for them.
	// Past it the client stops reading, which pushes back on the server.
	maxPending = 32 << 20

	// maxID bounds the short strings from the server: nameplates, sides and
	// phases.
	maxID = 256

	// writeChunk splits what we send into WebSocket frames. Answers to pings
	// go in between, so that a big message on a slow line doesn't hold them up
	// until the server gives up on us.
	writeChunk = 32 << 10

	closeTimeout = 2 * time.Second
)

// serverTimeout is for connecting, and for each answer that should come at once.
var serverTimeout = 30 * time.Second // a variable for the tests

// client speaks the mailbox protocol over one WebSocket connection. The read
// loop records what the server says; callers wait for the state they need.
type client struct {
	relayURL string
	appID    string
	side     string

	conn   *websocket.Conn
	cancel context.CancelFunc

	mu        sync.Mutex
	changed   chan struct{} // closed and replaced whenever the state below changes
	welcomed  bool
	nameplate string
	mailbox   string
	closed    bool
	err       error                  // why the connection is unusable
	pending   map[string]peerMessage // by phase; the first message of a phase wins
	pendingN  int                    // bytes in pending
	sent      string                 // the phase of our last message
	stored    string                 // the last of ours that the server has
	refused   bool                   // the server didn't take something of ours
}

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b) // never fails: crypto/rand aborts the program instead
	return hex.EncodeToString(b)
}

func newClient(relayURL, appID string) *client {
	if relayURL == "" {
		relayURL = DefaultRelayURL
	}
	if appID == "" {
		appID = DefaultAppID
	}
	return &client{
		relayURL: relayURL,
		appID:    appID,
		side:     randomHex(8),
		changed:  make(chan struct{}),
		pending:  make(map[string]peerMessage),
	}
}

// connect dials the server, waits for its welcome and binds our side.
func (c *client) connect(ctx context.Context) error {
	dialCtx, stop := context.WithTimeout(ctx, serverTimeout)
	defer stop()
	if strings.HasPrefix(c.relayURL, "wss:") {
		// Checking the server's certificate needs all those that the system
		// trusts. Reading them takes long enough to do it during the dial.
		go x509.SystemCertPool()
	}
	conn, _, err := websocket.Dial(dialCtx, c.relayURL, nil)
	if err != nil {
		return fmt.Errorf("connecting to relay %s: %w", c.relayURL, err)
	}
	conn.SetReadLimit(maxFrame)
	c.conn = conn

	// The connection outlives ctx, so that close can still say goodbye after a
	// cancellation.
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	c.cancel = cancel
	go c.readLoop(runCtx)

	if err := c.awaitReply(ctx, func() bool { return c.welcomed }); err != nil {
		c.abort()
		return err
	}
	if err := c.send(ctx, bindMsg{Type: "bind", AppID: c.appID, Side: c.side}); err != nil {
		c.abort()
		return fmt.Errorf("binding to relay: %w", err)
	}
	return nil
}

func (c *client) send(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	w, err := c.conn.Writer(ctx, websocket.MessageBinary)
	if err != nil {
		return err
	}
	for chunk := range slices.Chunk(data, writeChunk) {
		if _, err := w.Write(chunk); err != nil {
			return err
		}
	}
	return w.Close()
}

// broadcast wakes everyone in await. The caller holds c.mu.
func (c *client) broadcast() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// await blocks until ready reports true. It checks ready before the connection
// error, so what the server delivered before a disconnect still counts. ready
// runs with c.mu held.
func (c *client) await(ctx context.Context, ready func() bool) error {
	for {
		c.mu.Lock()
		if ready() {
			c.mu.Unlock()
			return nil
		}
		err, changed := c.err, c.changed
		c.mu.Unlock()
		if err != nil {
			return err
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// awaitReply is await for something that the server should answer at once.
func (c *client) awaitReply(ctx context.Context, ready func() bool) error {
	waitCtx, stop := context.WithTimeout(ctx, serverTimeout)
	defer stop()
	err := c.await(waitCtx, ready)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return errors.New("the relay does not answer")
	}
	return err
}

func (c *client) readLoop(ctx context.Context) {
	for {
		_, data, err := c.conn.Read(ctx)
		if err != nil {
			c.fail(fmt.Errorf("relay connection lost: %w", err))
			return
		}
		var msg serverMsg
		if err := json.Unmarshal(data, &msg); err != nil {
			c.fail(fmt.Errorf("malformed message from relay: %w", err))
			return
		}
		c.handle(msg)

		// Leave the rest in the socket until there is room again.
		if err := c.awaitRoom(ctx); err != nil {
			return
		}
	}
}

func (c *client) awaitRoom(ctx context.Context) error {
	for {
		c.mu.Lock()
		full, changed := c.pendingN > maxPending, c.changed
		c.mu.Unlock()
		if !full {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *client) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = err
	}
	c.broadcast()
}

func (c *client) handle(msg serverMsg) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.broadcast()

	switch msg.Type {
	case "welcome":
		var w struct {
			Error string `json:"error"`
		}
		// A welcome with an error means the server refuses to serve us.
		if json.Unmarshal(msg.Welcome, &w) == nil && w.Error != "" {
			c.err = fmt.Errorf("the relay refused the connection: %.200q", w.Error)
			return
		}
		c.welcomed = true
	case "allocated":
		c.nameplate = msg.Nameplate
	case "claimed":
		c.mailbox = msg.Mailbox
	case "closed":
		c.closed = true
	case "message":
		// The server echoes our own messages back.
		if msg.Side == c.side {
			c.stored = msg.Phase
			return
		}
		if _, dup := c.pending[msg.Phase]; dup || len(msg.Side) > maxID || len(msg.Phase) > maxID {
			return
		}
		m := peerMessage{side: msg.Side, body: msg.Body}
		c.pending[msg.Phase] = m
		c.pendingN += m.cost()
	case "error":
		c.refused = true
		if c.err == nil {
			c.err = relayError(msg.Error)
		}
	}
}

func relayError(reason string) error {
	if reason == "crowded" {
		return errors.New("the relay says two others are already using this code; start again with a new one")
	}
	return fmt.Errorf("the relay reported an error: %.200q", reason)
}

func (c *client) allocate(ctx context.Context) (string, error) {
	if err := c.send(ctx, allocateMsg{Type: "allocate"}); err != nil {
		return "", err
	}
	var nameplate string
	err := c.awaitReply(ctx, func() bool {
		nameplate = c.nameplate
		return nameplate != ""
	})
	if err != nil {
		return "", err
	}
	// It becomes part of the code we show. Anything but a number could make
	// that look like a different code, one that the relay knows.
	if !isNameplate(nameplate) {
		return "", fmt.Errorf("the relay assigned an invalid nameplate: %.100q", nameplate)
	}
	return nameplate, nil
}

func (c *client) claim(ctx context.Context, nameplate string) (string, error) {
	if err := c.send(ctx, claimMsg{Type: "claim", Nameplate: nameplate}); err != nil {
		return "", err
	}
	var mailbox string
	err := c.awaitReply(ctx, func() bool {
		mailbox = c.mailbox
		return mailbox != ""
	})
	return mailbox, err
}

func (c *client) release(ctx context.Context, nameplate string) error {
	return c.send(ctx, releaseMsg{Type: "release", Nameplate: nameplate})
}

func (c *client) open(ctx context.Context, mailbox string) error {
	return c.send(ctx, openMsg{Type: "open", Mailbox: mailbox})
}

func (c *client) add(ctx context.Context, phase string, body []byte) error {
	c.mu.Lock()
	c.sent = phase
	c.mu.Unlock()
	return c.send(ctx, addMsg{Type: "add", Phase: phase, Body: hex.EncodeToString(body), ID: randomHex(4)})
}

// flush waits until the server has our last message, and so all of them.
func (c *client) flush(ctx context.Context) error {
	return c.await(ctx, func() bool { return c.stored == c.sent && !c.refused })
}

// receive takes the peer's message for a phase, waiting for it if need be.
func (c *client) receive(ctx context.Context, phase string) (side string, body []byte, err error) {
	var msg peerMessage
	err = c.await(ctx, func() bool {
		m, ok := c.pending[phase]
		if !ok {
			return false
		}
		msg = m
		delete(c.pending, phase)
		c.pendingN -= m.cost()
		c.broadcast()
		return true
	})
	if err != nil {
		return "", nil, err
	}
	body, err = hex.DecodeString(msg.body)
	if err != nil {
		return "", nil, fmt.Errorf("decoding phase %q: %w", phase, err)
	}
	return msg.side, body, nil
}

// abort drops the connection without a goodbye.
func (c *client) abort() {
	if c.cancel != nil {
		c.cancel()
	}
	if c.conn != nil {
		_ = c.conn.CloseNow()
	}
}

// close releases the nameplate and mailbox and drops the connection. It gives
// the server a moment to confirm, so that messages sent just before still go
// out, but never waits longer than closeTimeout.
func (c *client) close(ctx context.Context, nameplate, mailbox, mood string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	defer c.abort()

	if nameplate != "" {
		if err := c.release(ctx, nameplate); err != nil {
			return
		}
	}
	if mailbox == "" {
		return
	}
	if err := c.send(ctx, closeMsg{Type: "close", Mailbox: mailbox, Mood: mood}); err != nil {
		return
	}
	_ = c.await(ctx, func() bool { return c.closed })
}
