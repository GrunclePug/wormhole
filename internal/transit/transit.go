// Package transit connects two clients that share a key, directly or through a
// relay, and gives them an encrypted connection.
package transit

import (
	"context"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// Role decides which half of the handshake a side speaks. The sender picks the
// connection to use.
type Role string

const (
	RoleSender   Role = "sender"
	RoleReceiver Role = "receiver"
)

const (
	connectTimeout   = 60 * time.Second // to get any connection
	handshakeTimeout = 15 * time.Second // on one direct connection
	relayDelay       = 2 * time.Second  // head start for direct connections

	// maxStrangers bounds the incoming connections that may be in the middle of
	// the handshake. Anyone who can reach us can make them.
	maxStrangers = 64
)

// Options says how to reach the peer. The zero value uses the public relay and
// listens on every interface, as the reference client does.
type Options struct {
	Relay string
	// Listen is the address for direct connections from the peer.
	Listen string
}

// Transit negotiates one connection.
type Transit struct {
	role  Role
	side  string
	relay address
	key   []byte

	listener net.Listener
	direct   []address // where the peer can reach our listener
	peer     []hint

	mu     sync.Mutex
	chosen bool // the sender has told the peer which connection to use
}

// New starts listening for the peer. The caller must Close the result.
func New(role Role, key []byte, opts Options) (*Transit, error) {
	if len(key) != keySize {
		return nil, fmt.Errorf("transit: key must be %d bytes, got %d", keySize, len(key))
	}
	if opts.Relay == "" {
		opts.Relay = DefaultRelay
	}
	if opts.Listen == "" {
		opts.Listen = ":0"
	}
	relay, err := parseRelay(opts.Relay)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", opts.Listen)
	if err != nil {
		return nil, fmt.Errorf("listening for direct connections: %w", err)
	}

	addr := ln.Addr().(*net.TCPAddr)
	hosts := []string{addr.IP.String()}
	if addr.IP.IsUnspecified() {
		hosts = localAddresses()
	}
	t := &Transit{role: role, side: newSide(), relay: relay, key: key, listener: ln}
	for _, h := range hosts {
		t.direct = append(t.direct, address{Type: typeDirect, Hostname: h, Port: addr.Port})
	}
	return t, nil
}

// newSide identifies us to the transit relay, which must not join two of our
// own connections. It isn't the side that the mailbox server knows, or the two
// could tell that they are serving the same people.
func newSide() string {
	b := make([]byte, 8)
	rand.Read(b) // never fails: crypto/rand aborts the program instead
	return hex.EncodeToString(b)
}

// Close stops listening. It leaves an established connection alone.
func (t *Transit) Close() {
	_ = t.listener.Close()
}

// Hints returns what the peer needs to reach us.
func (t *Transit) Hints() Hints {
	msg := Hints{Abilities: []ability{{typeDirect}, {typeRelay}}}
	var hints []hint
	for _, a := range t.direct {
		hints = append(hints, hint{address: a})
	}
	hints = append(hints, hint{address: address{Type: typeRelay}, Hints: []address{t.relay}})
	for _, h := range hints {
		raw, err := json.Marshal(h)
		if err != nil {
			panic(err) // strings and finite numbers always encode
		}
		msg.Hints = append(msg.Hints, raw)
	}
	return msg
}

// AddPeerHints records where the peer can be reached. Hints we don't
// understand are skipped.
func (t *Transit) AddPeerHints(msg Hints) {
	for _, raw := range msg.Hints {
		var h hint
		if len(t.peer) < maxHints && len(raw) <= maxHint && json.Unmarshal(raw, &h) == nil {
			t.peer = append(t.peer, h)
		}
	}
}

// Connect tries every route at once and returns the first connection on which
// both sides proved they know the key.
func (t *Transit) Connect(ctx context.Context) (*RecordPipe, error) {
	defer t.Close()
	ctx, cancel := context.WithTimeoutCause(ctx, connectTimeout,
		errors.New("could not reach the other side, directly or through the relay"))
	defer cancel()

	// Losing candidates see ctx end and close their own connections.
	winner := make(chan net.Conn)
	try := func(conn net.Conn, relayed bool) {
		if err := t.negotiate(ctx, conn, relayed); err != nil {
			conn.Close()
			return
		}
		select {
		case winner <- conn:
		case <-ctx.Done():
			conn.Close()
		}
	}
	dial := func(addr string, relayed bool, delay time.Duration) {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
		var d net.Dialer
		if conn, err := d.DialContext(ctx, "tcp", addr); err == nil {
			try(conn, relayed)
		}
	}

	go func() {
		slots := make(chan struct{}, maxStrangers)
		for {
			slots <- struct{}{}
			conn, err := t.listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { <-slots }()
				try(conn, false)
			}()
		}
	}()

	direct, relays := t.routes()
	for _, addr := range direct {
		go dial(addr, false, 0)
	}
	delay := relayDelay
	if len(direct) == 0 {
		delay = 0
	}
	for _, addr := range relays {
		go dial(addr, true, delay)
	}

	select {
	case conn := <-winner:
		send, receive := "transit_record_sender_key", "transit_record_receiver_key"
		if t.role == RoleReceiver {
			send, receive = receive, send
		}
		return newRecordPipe(conn, t.derive(send), t.derive(receive)), nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// routes returns the addresses to dial. Both sides try both relays, because
// that is the only way to meet if they were configured differently.
func (t *Transit) routes() (direct, relays []string) {
	seen := map[string]bool{t.relay.addr(): true}
	relays = []string{t.relay.addr()}
	for _, h := range t.peer {
		if h.usable() {
			direct = append(direct, h.addr())
		}
		if h.Type != typeRelay {
			continue
		}
		for _, r := range h.Hints {
			if r.usable() && !seen[r.addr()] && len(relays) < maxHints {
				seen[r.addr()] = true
				relays = append(relays, r.addr())
			}
		}
	}
	return direct, relays
}

func (t *Transit) derive(purpose string) []byte {
	key, err := hkdf.Key(sha256.New, t.key, nil, purpose, keySize)
	if err != nil {
		panic(err) // only possible for absurd lengths
	}
	return key
}

// negotiate runs the handshake on one connection. It returns nil if this is
// the connection both sides will use.
func (t *Transit) negotiate(ctx context.Context, conn net.Conn, relayed bool) error {
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	if relayed {
		// The relay says "ok" once the peer is there too, which can take as
		// long as ctx allows.
		if _, err := fmt.Fprintf(conn, "please relay %x for side %s\n", t.derive("transit_relay_token"), t.side); err != nil {
			return err
		}
		if err := expect(conn, "ok\n"); err != nil {
			return err
		}
	}
	if err := conn.SetDeadline(time.Now().Add(handshakeTimeout)); err != nil {
		return err
	}

	ours := fmt.Sprintf("transit sender %x ready\n\n", t.derive("transit_sender"))
	theirs := fmt.Sprintf("transit receiver %x ready\n\n", t.derive("transit_receiver"))
	if t.role == RoleReceiver {
		ours, theirs = theirs, ours
	}
	if _, err := io.WriteString(conn, ours); err != nil {
		return err
	}
	if err := expect(conn, theirs); err != nil {
		return err
	}

	if t.role == RoleReceiver {
		if err := expect(conn, "go\n"); err != nil {
			return err
		}
	} else if err := t.choose(conn); err != nil {
		return err
	}

	if !stop() {
		return ctx.Err()
	}
	return conn.SetDeadline(time.Time{})
}

// choose tells the peer to use conn, unless it was already told to use another.
func (t *Transit) choose(conn net.Conn) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.chosen {
		_, _ = io.WriteString(conn, "nevermind\n")
		return errors.New("another connection was faster")
	}
	if _, err := io.WriteString(conn, "go\n"); err != nil {
		return err
	}
	t.chosen = true
	return nil
}

func expect(r io.Reader, want string) error {
	got := make([]byte, len(want))
	if _, err := io.ReadFull(r, got); err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(got, []byte(want)) != 1 {
		return errors.New("unexpected handshake")
	}
	return nil
}
