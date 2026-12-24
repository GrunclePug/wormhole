package relay

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	maxFrame     = 16 << 20  // one client message
	maxStored    = 256 << 20 // all mailboxes together
	trimAbove    = 1 << 20   // a mailbox forgets delivered messages past this
	maxID        = 256       // app IDs, sides, mailbox IDs, phases, message IDs
	idleLimit    = 11 * time.Minute
	pruneEvery   = time.Minute
	pingEvery    = time.Minute
	writeTimeout = time.Minute
)

var (
	errCrowded  = errors.New("crowded")
	errFull     = errors.New("the relay is full")
	errNotBound = errors.New("must bind first")
)

// mailboxServer introduces pairs of clients to each other. Each claims the same
// nameplate, which names a mailbox, and they exchange messages through that.
type mailboxServer struct {
	mu         sync.Mutex
	nameplates map[key]*nameplate
	mailboxes  map[key]*mailbox
	stored     int // bytes in all mailbox logs
	pruned     time.Time
}

// key is a nameplate or mailbox ID within its application.
type key struct{ app, id string }

type nameplate struct {
	mailbox string
	sides   map[string]bool // whether the side still holds it
}

type mailbox struct {
	sides     map[string]bool // whether the side still has it open
	listeners []*client
	log       []entry
	dropped   int // entries trimmed from the front of log
	size      int // bytes in log
	touched   time.Time
}

// entry is a stored message, already encoded for delivery.
type entry []byte

// client is one WebSocket connection. Its fields are guarded by
// mailboxServer.mu, except for conn and wake.
type client struct {
	conn *websocket.Conn
	wake chan struct{} // there may be something to deliver

	app, side string
	nameplate string
	claimed   bool
	released  bool
	allocated bool
	opened    bool
	closed    bool
	mailboxID string
	box       *mailbox // while listening
	next      int      // position in box's log, counting dropped entries
}

func newMailboxServer() *mailboxServer {
	return &mailboxServer{
		nameplates: make(map[key]*nameplate),
		mailboxes:  make(map[key]*mailbox),
	}
}

func (s *mailboxServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Nothing here depends on who the browser user is, so any origin may
	// connect, as with the reference server.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxFrame)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	c := &client{conn: conn, wake: make(chan struct{}, 1)}
	defer s.disconnect(c)

	if c.send(ctx, map[string]any{"type": "welcome", "welcome": map[string]any{}}) != nil {
		return
	}
	go func() {
		defer cancel()
		s.deliver(ctx, c)
	}()

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var req request
		if err := json.Unmarshal(data, &req); err != nil {
			conn.Close(websocket.StatusUnsupportedData, "malformed message")
			return
		}
		if c.send(ctx, map[string]any{"type": "ack", "id": req.ID}) != nil {
			return
		}
		reply, err := s.handle(c, req)
		if err != nil {
			// Echo the request, as clients expect, but not a whole message body.
			req.Body = ""
			reply = map[string]any{"type": "error", "error": err.Error(), "orig": req}
		}
		if reply != nil && c.send(ctx, reply) != nil {
			return
		}
	}
}

func (c *client) send(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.write(ctx, data)
}

func (c *client) write(ctx context.Context, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return c.conn.Write(ctx, websocket.MessageText, data)
}

// request holds the fields of every client-to-server message.
type request struct {
	Type      string          `json:"type"`
	ID        json.RawMessage `json:"id,omitempty"`
	AppID     string          `json:"appid,omitempty"`
	Side      string          `json:"side,omitempty"`
	Nameplate string          `json:"nameplate,omitempty"`
	Mailbox   string          `json:"mailbox,omitempty"`
	Phase     string          `json:"phase,omitempty"`
	Body      string          `json:"body,omitempty"`
	Ping      json.RawMessage `json:"ping,omitempty"`
}

func (s *mailboxServer) handle(c *client, req request) (map[string]any, error) {
	for _, id := range []string{req.AppID, req.Side, req.Nameplate, req.Mailbox, req.Phase, string(req.ID), string(req.Ping)} {
		if len(id) > maxID {
			return nil, errors.New("identifier too long")
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()

	switch req.Type {
	case "ping":
		return map[string]any{"type": "pong", "pong": req.Ping}, nil
	case "bind":
		if c.side != "" {
			return nil, errors.New("already bound")
		}
		if req.AppID == "" || req.Side == "" {
			return nil, errors.New("bind requires 'appid' and 'side'")
		}
		c.app, c.side = req.AppID, req.Side
		return nil, nil
	}
	if c.side == "" {
		return nil, errNotBound
	}

	switch req.Type {
	case "list":
		// Listing the nameplates in use would let anyone interfere with them.
		return map[string]any{"type": "nameplates", "nameplates": []any{}}, nil
	case "allocate":
		return s.allocate(c)
	case "claim":
		return s.claim(c, req.Nameplate)
	case "release":
		return s.release(c, req.Nameplate)
	case "open":
		return nil, s.open(c, req.Mailbox)
	case "add":
		return nil, s.add(c, req)
	case "close":
		return s.close(c, req.Mailbox)
	}
	return nil, errors.New("unknown type")
}

func (s *mailboxServer) allocate(c *client) (map[string]any, error) {
	if c.allocated {
		return nil, errors.New("only one allocate per connection")
	}
	id, err := s.freeNameplate(c.app)
	if err != nil {
		return nil, err
	}
	if _, err := s.claimSide(c, id); err != nil {
		return nil, err
	}
	c.allocated = true
	return map[string]any{"type": "allocated", "nameplate": id}, nil
}

// freeNameplate picks a random unused nameplate, as short as possible.
func (s *mailboxServer) freeNameplate(app string) (string, error) {
	for low := 1; low < 1_000_000; low *= 10 {
		var free []string
		for n := low; n < low*10; n++ {
			id := strconv.Itoa(n)
			if _, used := s.nameplates[key{app, id}]; !used {
				free = append(free, id)
			}
		}
		if len(free) > 0 {
			return free[mathrand.IntN(len(free))], nil
		}
	}
	return "", errFull
}

func (s *mailboxServer) claim(c *client, id string) (map[string]any, error) {
	if c.claimed {
		return nil, errors.New("only one claim per connection")
	}
	if id == "" || strings.Trim(id, "0123456789") != "" {
		return nil, errors.New("a nameplate is a number")
	}
	box, err := s.claimSide(c, id)
	if err != nil {
		return nil, err
	}
	c.claimed, c.nameplate = true, id
	return map[string]any{"type": "claimed", "mailbox": box}, nil
}

// claimSide gives c's side a hold on a nameplate and on its mailbox, making
// both if they don't exist. Claiming it again from the same side is harmless.
func (s *mailboxServer) claimSide(c *client, id string) (mailboxID string, err error) {
	np := s.nameplates[key{c.app, id}]
	if np == nil {
		np = &nameplate{mailbox: strings.ToLower(rand.Text()), sides: make(map[string]bool)}
		s.nameplates[key{c.app, id}] = np
	}
	if held, known := np.sides[c.side]; known && !held {
		return "", errors.New("reclaimed")
	} else if !known && len(np.sides) >= 2 {
		return "", errCrowded
	}
	if _, err := s.openSide(c, np.mailbox); err != nil {
		return "", err
	}
	np.sides[c.side] = true
	return np.mailbox, nil
}

func (s *mailboxServer) release(c *client, id string) (map[string]any, error) {
	if c.released {
		return nil, errors.New("only one release per connection")
	}
	if id == "" {
		id = c.nameplate
	}
	if id == "" || (c.claimed && id != c.nameplate) {
		return nil, errors.New("release must follow a claim of the same nameplate")
	}
	c.released = true
	k := key{c.app, id}
	if np := s.nameplates[k]; np != nil {
		if _, known := np.sides[c.side]; known {
			np.sides[c.side] = false
		}
		if !anyTrue(np.sides) {
			delete(s.nameplates, k)
		}
	}
	return map[string]any{"type": "released"}, nil
}

// openSide gives c's side a hold on a mailbox, making it if it doesn't exist.
func (s *mailboxServer) openSide(c *client, id string) (*mailbox, error) {
	k := key{c.app, id}
	box := s.mailboxes[k]
	if box == nil {
		box = &mailbox{sides: make(map[string]bool)}
		s.mailboxes[k] = box
	}
	if _, known := box.sides[c.side]; !known && len(box.sides) >= 2 {
		return nil, errCrowded
	}
	box.sides[c.side] = true
	box.touched = time.Now()
	return box, nil
}

func (s *mailboxServer) open(c *client, id string) error {
	if c.opened {
		return errors.New("only one open per connection")
	}
	if id == "" {
		return errors.New("open requires 'mailbox'")
	}
	box, err := s.openSide(c, id)
	if err != nil {
		return err
	}
	c.opened, c.mailboxID, c.box, c.next = true, id, box, box.dropped
	box.listeners = append(box.listeners, c)
	c.nudge()
	return nil
}

func (s *mailboxServer) add(c *client, req request) error {
	if c.box == nil {
		return errors.New("must open a mailbox before adding to it")
	}
	if req.Phase == "" {
		return errors.New("add requires 'phase'")
	}
	msg, err := json.Marshal(map[string]any{
		"type": "message", "side": c.side, "phase": req.Phase, "body": req.Body, "id": req.ID,
	})
	if err != nil {
		return fmt.Errorf("encoding message: %w", err)
	}
	box := c.box
	s.trim(box)
	if s.stored+len(msg) > maxStored {
		return errFull
	}
	box.log = append(box.log, msg)
	box.size += len(msg)
	s.stored += len(msg)
	box.touched = time.Now()
	for _, l := range box.listeners {
		l.nudge()
	}
	return nil
}

// trim forgets old messages of a long conversation once both sides have them.
// Until then the log must stay whole, for a side that has yet to connect.
func (s *mailboxServer) trim(box *mailbox) {
	if box.size < trimAbove || len(box.listeners) < 2 {
		return
	}
	seen := box.dropped + len(box.log)
	for _, l := range box.listeners {
		seen = min(seen, l.next)
	}
	n := seen - box.dropped
	if n == 0 {
		return
	}
	for _, e := range box.log[:n] {
		box.size -= len(e)
		s.stored -= len(e)
	}
	box.log = slices.Clone(box.log[n:])
	box.dropped = seen
}

func (s *mailboxServer) close(c *client, id string) (map[string]any, error) {
	if c.closed {
		return nil, errors.New("only one close per connection")
	}
	if id == "" {
		id = c.mailboxID
	}
	if id == "" || (c.opened && id != c.mailboxID) {
		return nil, errors.New("close must follow an open of the same mailbox")
	}
	c.closed = true
	s.unlisten(c)
	k := key{c.app, id}
	if box := s.mailboxes[k]; box != nil {
		if _, known := box.sides[c.side]; known {
			box.sides[c.side] = false
		}
		if !anyTrue(box.sides) {
			s.deleteMailbox(k)
		}
	}
	return map[string]any{"type": "closed"}, nil
}

func (s *mailboxServer) disconnect(c *client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unlisten(c)
}

func (s *mailboxServer) unlisten(c *client) {
	if c.box == nil {
		return
	}
	c.box.touched = time.Now()
	c.box.listeners = slices.DeleteFunc(c.box.listeners, func(o *client) bool { return o == c })
	c.box = nil
}

func (s *mailboxServer) deleteMailbox(k key) {
	box := s.mailboxes[k]
	for _, l := range slices.Clone(box.listeners) {
		s.unlisten(l)
	}
	s.stored -= box.size
	delete(s.mailboxes, k)
	for nk, np := range s.nameplates {
		if nk.app == k.app && np.mailbox == k.id {
			delete(s.nameplates, nk)
		}
	}
}

// prune drops mailboxes that nobody has been connected to for a while.
func (s *mailboxServer) prune() {
	now := time.Now()
	if now.Sub(s.pruned) < pruneEvery {
		return
	}
	s.pruned = now
	for k, box := range s.mailboxes {
		if len(box.listeners) == 0 && now.Sub(box.touched) > idleLimit {
			s.deleteMailbox(k)
		}
	}
}

func (c *client) nudge() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// deliver writes the messages of c's mailbox to c, at whatever pace c takes
// them, until the connection ends.
func (s *mailboxServer) deliver(ctx context.Context, c *client) {
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	for {
		if msg := s.nextFor(c); msg != nil {
			if c.write(ctx, msg) != nil {
				return
			}
			continue
		}
		select {
		case <-c.wake:
		case <-ping.C:
			pctx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := c.conn.Ping(pctx)
			cancel()
			if err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func (s *mailboxServer) nextFor(c *client) entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.box == nil || c.next-c.box.dropped >= len(c.box.log) {
		return nil
	}
	msg := c.box.log[c.next-c.box.dropped]
	c.next++
	return msg
}

func anyTrue(m map[string]bool) bool {
	for _, v := range m {
		if v {
			return true
		}
	}
	return false
}
