package relay

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	maxFrame     = 16 << 20 // one client message
	freeFrame    = 64 << 10 // the part of it that doesn't count towards limits.reading
	chunkSize    = 32 << 10
	trimAbove    = 1 << 20 // a mailbox forgets delivered messages past this
	maxID        = 256     // app IDs, sides, mailbox IDs, phases, message IDs
	idleLimit    = 11 * time.Minute
	pruneEvery   = time.Minute
	pingEvery    = time.Minute
	writeTimeout = time.Minute // for one chunk
)

// limits keep the relay from running out of memory, whatever its clients do.
type limits struct {
	mailboxes int
	mailbox   int   // bytes stored in one mailbox
	stored    int   // bytes stored in all of them
	reading   int64 // bytes of unfinished requests from all clients
}

var defaultLimits = limits{
	mailboxes: 100_000,
	mailbox:   32 << 20,
	stored:    256 << 20,
	reading:   128 << 20,
}

var (
	errCrowded  = errors.New("crowded")
	errFull     = errors.New("the relay is full")
	errNotBound = errors.New("must bind first")
)

// mailboxServer introduces pairs of clients to each other. Each claims the same
// nameplate, which names a mailbox, and they exchange messages through that.
type mailboxServer struct {
	limits limits

	readMu  sync.Mutex
	reading map[*client]int64 // bytes of each unfinished request
	readSum int64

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
	nameplate string          // that it was made for, if any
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
// mailboxServer.mu, except for the first three.
type client struct {
	conn   *websocket.Conn
	cancel context.CancelFunc // ends the connection
	wake   chan struct{}      // there may be something to deliver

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
		limits:     defaultLimits,
		reading:    make(map[*client]int64),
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
	c := &client{conn: conn, cancel: cancel, wake: make(chan struct{}, 1)}
	defer s.disconnect(c)
	defer s.doneReading(c)

	if c.send(ctx, map[string]any{"type": "welcome", "welcome": map[string]any{}}) != nil {
		return
	}
	go func() {
		defer cancel()
		s.deliver(ctx, c)
	}()

	for {
		s.doneReading(c)
		data, err := s.read(ctx, c)
		if err != nil {
			return
		}
		var req request
		if err := json.Unmarshal(data, &req); err != nil {
			conn.Close(websocket.StatusUnsupportedData, "malformed message")
			return
		}
		data = nil
		if req.tooLong() { // too long to repeat in a reply, even
			conn.Close(websocket.StatusUnsupportedData, "identifier too long")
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

// read returns the next message. What it reads counts towards limits.reading
// until c has its reply. Otherwise a few clients could fill the memory, by being
// slow to send or to receive.
func (s *mailboxServer) read(ctx context.Context, c *client) ([]byte, error) {
	_, r, err := c.conn.Reader(ctx)
	if err != nil {
		return nil, err
	}
	var data []byte
	for chunk := make([]byte, chunkSize); ; {
		n, err := r.Read(chunk)
		data = append(data, chunk[:n]...)
		if err == io.EOF {
			return data, nil
		}
		if err != nil {
			return nil, err
		}
		if len(data) > freeFrame && !s.countReading(c, int64(n)) {
			return nil, errFull
		}
	}
}

// countReading adds n bytes to c's request. If that is more than the relay has
// room for, whoever has the largest request has to go. It returns false if that
// is c.
func (s *mailboxServer) countReading(c *client, n int64) bool {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	s.reading[c] += n
	s.readSum += n
	for s.readSum > s.limits.reading {
		largest := c
		for other, size := range s.reading {
			if size > s.reading[largest] {
				largest = other
			}
		}
		if largest == c {
			return false
		}
		largest.cancel()
		s.forgetReading(largest)
	}
	return true
}

func (s *mailboxServer) doneReading(c *client) {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	s.forgetReading(c)
}

func (s *mailboxServer) forgetReading(c *client) {
	s.readSum -= s.reading[c]
	delete(s.reading, c)
}

func (c *client) send(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.write(ctx, data)
}

func (c *client) write(ctx context.Context, data []byte) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// This waits for the end of another message, which has timeouts of its own.
	w, err := c.conn.Writer(ctx, websocket.MessageText)
	if err != nil {
		return err
	}
	timeout := time.AfterFunc(writeTimeout, cancel)
	defer timeout.Stop()
	// In pieces, so that answers to pings can go in between.
	for chunk := range slices.Chunk(data, chunkSize) {
		timeout.Reset(writeTimeout)
		if _, err := w.Write(chunk); err != nil {
			return err
		}
	}
	return w.Close()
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

// tooLong tells whether anything but the body is.
func (r *request) tooLong() bool {
	return max(len(r.Type), len(r.ID), len(r.AppID), len(r.Side), len(r.Nameplate),
		len(r.Mailbox), len(r.Phase), len(r.Ping)) > maxID
}

func (s *mailboxServer) handle(c *client, req request) (map[string]any, error) {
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

// freeNameplate picks a random unused nameplate. It is a short one unless many
// of those are taken.
func (s *mailboxServer) freeNameplate(app string) (string, error) {
	for low := 1; low <= 10_000_000; low *= 10 {
		for range 20 {
			id := strconv.Itoa(low + mathrand.IntN(9*low))
			if _, used := s.nameplates[key{app, id}]; !used {
				return id, nil
			}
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
		box, err := s.openSide(c, np.mailbox)
		if err != nil {
			return "", err
		}
		box.nameplate = id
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
		if len(s.mailboxes) >= s.limits.mailboxes && !s.dropAbandoned() {
			return nil, errFull
		}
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
	if !s.makeRoom(box, len(msg)) {
		// Without this message, the other side would wait forever for it.
		s.unlisten(c)
		s.deleteMailbox(key{c.app, c.mailboxID})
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

// makeRoom makes room for n more bytes in box. If someone fills up the relay,
// mailboxes that nobody is connected to have to go first, and then the largest.
// It returns false if that is box.
func (s *mailboxServer) makeRoom(box *mailbox, n int) bool {
	if box.size+n > s.limits.mailbox {
		return false
	}
	if s.stored+n > s.limits.stored {
		s.emptyAbandoned(s.limits.stored*7/8 - n)
	}
	for s.stored+n > s.limits.stored {
		k, size := s.largest()
		if box.size+n >= size {
			return false
		}
		s.deleteMailbox(k)
	}
	return true
}

// emptyAbandoned drops mailboxes that nobody has been connected to for the longest
// time, until no more than the given number of bytes is stored. As it has to look
// at all mailboxes, it should make enough room for a while.
func (s *mailboxServer) emptyAbandoned(stored int) {
	var abandoned []key
	for k, box := range s.mailboxes {
		// An empty one frees nothing, and may be about to be opened.
		if len(box.listeners) == 0 && box.size > 0 {
			abandoned = append(abandoned, k)
		}
	}
	slices.SortFunc(abandoned, func(a, b key) int {
		return s.mailboxes[a].touched.Compare(s.mailboxes[b].touched)
	})
	for _, k := range abandoned {
		if s.stored <= stored {
			return
		}
		s.deleteMailbox(k)
	}
}

func (s *mailboxServer) largest() (largest key, size int) {
	for k, box := range s.mailboxes {
		if box.size > size {
			largest, size = k, box.size
		}
	}
	return largest, size
}

// dropAbandoned makes room for a mailbox by dropping the one that nobody has
// been connected to for the longest time, if there is any.
func (s *mailboxServer) dropAbandoned() bool {
	var oldest key
	var touched time.Time
	for k, box := range s.mailboxes {
		if len(box.listeners) == 0 && (touched.IsZero() || box.touched.Before(touched)) {
			oldest, touched = k, box.touched
		}
	}
	if touched.IsZero() {
		return false
	}
	s.deleteMailbox(oldest)
	return true
}

// trim forgets old messages of a long conversation once both sides have them.
// Until then the log must stay whole, for a side that has yet to connect.
func (s *mailboxServer) trim(box *mailbox) {
	if box.size < trimAbove {
		return
	}
	seen := box.dropped + len(box.log)
	here := make(map[string]bool)
	for _, l := range box.listeners {
		here[l.side] = true
		seen = min(seen, l.next)
	}
	if len(here) < 2 {
		return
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

// deleteMailbox also disconnects whoever still listens. They would wait for
// messages that never come, or hold on to one that no longer counts as stored.
func (s *mailboxServer) deleteMailbox(k key) {
	box := s.mailboxes[k]
	for _, l := range slices.Clone(box.listeners) {
		s.unlisten(l)
		l.cancel()
	}
	s.stored -= box.size
	delete(s.mailboxes, k)
	nk := key{k.app, box.nameplate}
	if np := s.nameplates[nk]; np != nil && np.mailbox == k.id {
		delete(s.nameplates, nk)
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
			s.delivered(c)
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
	return c.box.log[c.next-c.box.dropped]
}

func (s *mailboxServer) delivered(c *client) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.next++
}

func anyTrue(m map[string]bool) bool {
	for _, v := range m {
		if v {
			return true
		}
	}
	return false
}
