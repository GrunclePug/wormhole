package relay

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

// member is a client that talks to the server without a connection.
type member struct {
	t *testing.T
	s *mailboxServer
	*client
	gone bool // the server ended the connection
}

func newMember(t *testing.T, s *mailboxServer, side string) *member {
	t.Helper()
	m := &member{t: t, s: s, client: &client{wake: make(chan struct{}, 1)}}
	m.cancel = func() { m.gone = true }
	m.must(request{Type: "bind", AppID: "app", Side: side})
	return m
}

func join(t *testing.T, s *mailboxServer, side, nameplate string) *member {
	t.Helper()
	m := newMember(t, s, side)
	reply := m.must(request{Type: "claim", Nameplate: nameplate})
	m.must(request{Type: "open", Mailbox: reply["mailbox"].(string)})
	return m
}

func (m *member) must(req request) map[string]any {
	m.t.Helper()
	reply, err := m.s.handle(m.client, req)
	if err != nil {
		m.t.Fatalf("%s: %v", req.Type, err)
	}
	return reply
}

func (m *member) add(phase string, size int) error {
	_, err := m.s.handle(m.client, request{Type: "add", Phase: phase, Body: strings.Repeat("0", size)})
	return err
}

// take delivers what is waiting for m and returns the phases.
func (m *member) take() (phases string) {
	for msg := m.s.nextFor(m.client); msg != nil; msg = m.s.nextFor(m.client) {
		_, rest, _ := strings.Cut(string(msg), `"phase":"`)
		phase, _, _ := strings.Cut(rest, `"`)
		phases += phase
		m.s.delivered(m.client)
	}
	return phases
}

func (s *mailboxServer) check(t *testing.T) {
	t.Helper()
	total := 0
	for _, box := range s.mailboxes {
		total += box.size
	}
	if total != s.stored {
		t.Errorf("stored = %d, but the mailboxes hold %d", s.stored, total)
	}
}

// TestOneClientCannotFillTheRelay: everyone else used to get "the relay is
// full" for as long as the culprit stayed connected.
func TestOneClientCannotFillTheRelay(t *testing.T) {
	s := newMailboxServer()
	s.limits.stored, s.limits.mailbox = 10_000, 6_000
	victim := join(t, s, "v", "1")
	if err := victim.add("x", 500); err != nil {
		t.Fatal(err)
	}
	var culprits []*member
	for i := range 5 {
		c := join(t, s, "c", fmt.Sprint(10+i))
		culprits = append(culprits, c)
		for c.add("x", 1000) == nil {
		}
	}
	if err := victim.add("y", 500); err != nil {
		t.Errorf("the victim can't add: %v", err)
	}
	if victim.gone || victim.take() != "xy" {
		t.Error("the victim lost its mailbox")
	}
	if !culprits[0].gone {
		t.Error("the largest mailbox is still there")
	}
	s.check(t)
}

// TestClosedMailboxLetsGo: a side can be connected twice, and close the mailbox
// on one of its connections. The other could go on receiving a message that no
// longer counted, so any number of those fitted into the relay.
func TestClosedMailboxLetsGo(t *testing.T) {
	s := newMailboxServer()
	a, again := join(t, s, "a", "1"), join(t, s, "a", "1")
	a.add("x", 1000)
	a.must(request{Type: "close"})
	if len(s.mailboxes) != 0 || !again.gone {
		t.Errorf("%d mailboxes, disconnected: %v", len(s.mailboxes), again.gone)
	}
	s.check(t)
}

func TestNumberOfMailboxesIsLimited(t *testing.T) {
	s := newMailboxServer()
	s.limits.mailboxes = 1
	join(t, s, "a", "1")
	join(t, s, "b", "1")
	c := &client{app: "app", side: "c"}
	if _, err := s.handle(c, request{Type: "claim", Nameplate: "2"}); !errors.Is(err, errFull) {
		t.Errorf("got %v", err)
	}
	if len(s.nameplates) != 1 {
		t.Errorf("%d nameplates", len(s.nameplates))
	}
}

func TestIdleMailboxesGoAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newMailboxServer()
		stays, leaves := join(t, s, "a", "1"), join(t, s, "b", "2")
		leaves.add("x", 1000)
		s.disconnect(leaves.client)
		time.Sleep(idleLimit + pruneEvery)
		stays.must(request{Type: "ping"})
		if len(s.mailboxes) != 1 || len(s.nameplates) != 1 || s.nameplates[key{"app", "1"}] == nil {
			t.Errorf("%d mailboxes, %d nameplates", len(s.mailboxes), len(s.nameplates))
		}
		s.check(t)
	})
}

// TestTrimKeepsWhatAnyoneNeeds: a side that is connected twice used to pass for
// both sides.
func TestTrimKeepsWhatAnyoneNeeds(t *testing.T) {
	s := newMailboxServer()
	a, again, b := join(t, s, "a", "1"), join(t, s, "a", "1"), join(t, s, "b", "1")
	s.disconnect(b.client)
	for i := range 4 {
		a.add(fmt.Sprint(i), trimAbove)
		a.take()
		again.take()
	}
	b = join2(t, s, "b", a.mailboxID)
	if got := b.take(); got != "0123" {
		t.Errorf("b got phases %q", got)
	}
	a.add("4", 1) // now both sides have the rest
	if box := a.box; len(box.log) != 1 {
		t.Errorf("%d messages are left", len(box.log))
	}
	if got := a.take() + b.take(); got != "44" {
		t.Errorf("after trimming: %q", got)
	}
	s.check(t)
}

// join2 is for a side that comes back, which only opens the mailbox.
func join2(t *testing.T, s *mailboxServer, side, mailbox string) *member {
	t.Helper()
	m := newMember(t, s, side)
	m.must(request{Type: "open", Mailbox: mailbox})
	return m
}

func TestNameplatesWithManyTaken(t *testing.T) {
	s := newMailboxServer()
	for n := range 1000 {
		s.nameplates[key{"app", fmt.Sprint(n)}] = &nameplate{}
	}
	if id, err := s.freeNameplate("app"); err != nil || len(id) < 4 || s.nameplates[key{"app", id}] != nil {
		t.Errorf("got %q, %v", id, err)
	}
}

// TestUnfinishedMessages: many clients that each stop short of the end of a
// large message must not add up.
func TestUnfinishedMessages(t *testing.T) {
	s := newMailboxServer()
	s.limits.clients, s.limits.reading = 3, 1<<20
	srv := httptest.NewServer(s)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dial := func() (*websocket.Conn, error) {
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err == nil {
			t.Cleanup(func() { c.CloseNow() })
			_, _, err = c.Read(ctx) // the welcome
		}
		return c, err
	}
	var conns []*websocket.Conn
	for range 3 {
		c, err := dial()
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	if _, err := dial(); err == nil {
		t.Error("the fourth client got in")
	}
	dropped := make(chan error, len(conns))
	for _, c := range conns {
		w, err := c.Writer(ctx, websocket.MessageText)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(make([]byte, 700<<10))
		go func() { _, _, err := c.Read(ctx); dropped <- err }()
	}
	<-dropped
	if ctx.Err() != nil {
		t.Error("nobody was dropped")
	}
	if n := s.reading.Load(); n > s.limits.reading {
		t.Errorf("%d bytes held", n)
	}
}

// TestDeafClient: a request used to stop counting once it had arrived, though
// it stayed in memory for as long as the client didn't take the reply.
func TestDeafClient(t *testing.T) {
	s := newMailboxServer()
	srv := httptest.NewServer(s)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	const size = 10 << 20 // more than fits into the socket's buffers
	for _, m := range []string{
		`{"type":"bind","appid":"a","side":"s"}`,
		`{"type":"open","mailbox":"m"}`,
		`{"type":"add","phase":"0","body":"` + strings.Repeat("0", size) + `"}`, // comes back
		`{"type":"add","phase":"1","body":"` + strings.Repeat("0", size) + `"}`,
	} {
		if err := c.Write(ctx, websocket.MessageText, []byte(m)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond) // for the reply to get in line
	}
	if n := s.reading.Load(); n < size-freeFrame {
		t.Errorf("%d bytes count", n)
	}
	c.CloseNow()
	for s.clients.Load() > 0 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	if n := s.reading.Load(); n != 0 {
		t.Errorf("%d bytes still count after the client left", n)
	}
}

// flakyListener fails once, as Accept does when there are no file descriptors.
type flakyListener struct {
	net.Listener
	failed atomic.Bool
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if l.failed.CompareAndSwap(false, true) {
		return nil, &net.OpError{Op: "accept", Err: syscall.EMFILE}
	}
	return l.Listener.Accept()
}

func TestTransitSurvivesAcceptErrors(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go newTransitServer().serve(t.Context(), &flakyListener{Listener: ln})
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintln(c, "nonsense")
	if line, err := readLine(c); err != nil || line != "bad handshake" {
		t.Errorf("got %q, %v", line, err)
	}
}
