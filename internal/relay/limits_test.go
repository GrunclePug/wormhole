package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"net/netip"
	"os"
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
		for range 4 {
			c.add("x", 1000)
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
	// Nor can one with a single mailbox.
	for last := culprits[4]; last.box != nil; {
		last.add("x", 1000)
	}
	if victim.gone {
		t.Error("the victim is gone")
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

// TestOnlyTheLargestMailboxGoes: a newcomer with a large message used to push
// out everyone else, and so did one whose own mailbox had just gone.
func TestOnlyTheLargestMailboxGoes(t *testing.T) {
	s := newMailboxServer()
	s.limits.stored, s.limits.mailbox = 20_000, 15_000
	var others []*member
	for i := range 3 {
		m := join(t, s, "a", fmt.Sprint(i))
		if err := m.add("x", 6000); err != nil {
			t.Fatal(err)
		}
		others = append(others, m)
	}
	newcomer, peer := join(t, s, "a", "9"), join(t, s, "b", "9")
	if err := newcomer.add("x", 7500); !errors.Is(err, errFull) {
		t.Errorf("a large message: %v", err)
	}
	if newcomer.gone || !peer.gone { // which would wait for the message
		t.Errorf("disconnected: %v, %v", newcomer.gone, peer.gone)
	}
	for i, m := range others {
		if m.gone {
			t.Errorf("mailbox %d went", i)
		}
	}
	if err := join(t, s, "a", "9").add("x", 1000); err != nil {
		t.Errorf("a small message: %v", err)
	}
	s.check(t)
}

// TestAbandonedMailboxesGoFirst: many small ones used to push out whoever had a
// larger one, though they were still using it.
func TestAbandonedMailboxesGoFirst(t *testing.T) {
	s := newMailboxServer()
	s.limits.stored = 20_000
	a, b := join(t, s, "a", "1"), join(t, s, "b", "1")
	// Someone who is about to open their mailbox is not connected to it yet.
	early := newMember(t, s, "e")
	mailbox := early.must(request{Type: "claim", Nameplate: "2"})["mailbox"]
	for i := range 100 {
		c := join(t, s, "c", fmt.Sprint(10+i))
		if err := c.add("x", 1000); err != nil {
			t.Fatal(err)
		}
		s.disconnect(c.client)
		if i%10 == 0 {
			if err := a.add("x", 500); err != nil {
				t.Fatal(err)
			}
		}
	}
	if a.gone || b.gone || b.take() != "xxxxxxxxxx" {
		t.Error("the mailbox in use is gone")
	}
	if late := newMember(t, s, "l"); late.must(request{Type: "claim", Nameplate: "2"})["mailbox"] != mailbox {
		t.Error("the empty mailbox is gone")
	}
	s.check(t)
}

func TestNumberOfMailboxesIsLimited(t *testing.T) {
	s := newMailboxServer()
	s.limits.mailboxes = 2
	join(t, s, "a", "1")
	join(t, s, "b", "1")
	gone := join(t, s, "a", "2")
	c := newMember(t, s, "c")
	if _, err := s.handle(c.client, request{Type: "claim", Nameplate: "3"}); !errors.Is(err, errFull) {
		t.Errorf("got %v", err)
	}
	if len(s.nameplates) != 2 {
		t.Errorf("%d nameplates", len(s.nameplates))
	}
	// Mailboxes that nobody uses don't keep others out.
	s.disconnect(gone.client)
	c.must(request{Type: "claim", Nameplate: "3"})
	if s.nameplates[key{"app", "1"}] == nil || s.nameplates[key{"app", "2"}] != nil || len(s.mailboxes) != 2 {
		t.Errorf("left: %v", s.nameplates)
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
	s.limits.reading = 1 << 20
	srv := httptest.NewServer(s)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dropped := make(chan error, 3)
	for range cap(dropped) {
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		if _, _, err := c.Read(ctx); err != nil { // the welcome
			t.Fatal(err)
		}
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
	if n := s.unfinished(); n > s.limits.reading {
		t.Errorf("%d bytes held", n)
	}
}

func (s *mailboxServer) unfinished() int64 {
	s.readMu.Lock()
	defer s.readMu.Unlock()
	return s.readSum
}

// TestLargestRequestGoes: whoever came last used to be dropped, even with a small
// request.
func TestLargestRequestGoes(t *testing.T) {
	s := newMailboxServer()
	s.limits.reading = 100
	gone := make(map[string]bool)
	member := func(name string) *client { return &client{cancel: func() { gone[name] = true }} }
	a, b, honest := member("a"), member("b"), member("honest")
	for i, step := range []struct {
		c    *client
		n    int64
		ok   bool
		sum  int64
		gone string
	}{
		{a, 40, true, 40, ""},
		{b, 50, true, 90, ""},
		{honest, 20, true, 60, "b"},
		{honest, 10, true, 70, ""},
		{a, 40, false, 110, ""}, // it is the largest itself
	} {
		clear(gone)
		ok := s.countReading(step.c, step.n)
		if ok != step.ok || s.readSum != step.sum || len(gone) > 1 || step.gone != "" && !gone[step.gone] || step.gone == "" && len(gone) > 0 {
			t.Errorf("step %d: %v, %d bytes, gone %v", i, ok, s.readSum, gone)
		}
	}
	for _, c := range []*client{a, b, honest} {
		s.doneReading(c)
	}
	if s.readSum != 0 || len(s.reading) != 0 {
		t.Errorf("%d bytes left over", s.readSum)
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
	if n := s.unfinished(); n < size-freeFrame {
		t.Errorf("%d bytes count", n)
	}
	c.CloseNow()
	for s.unfinished() != 0 {
		if ctx.Err() != nil {
			t.Fatal("it still counts after the client left")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.5":        "192.0.2.5/32",
		"::ffff:192.0.2.5": "192.0.2.5/32",
		"2001:db8::1:2":    "2001:db8::/64",
		"::1":              "::1/128",
	} {
		if got := origin(&net.TCPAddr{IP: net.ParseIP(in), Port: 1}); got.String() != want {
			t.Errorf("%s: %s", in, got)
		}
	}
	zoned := origin(&net.TCPAddr{IP: net.ParseIP("fe80::1"), Zone: "eth0"})
	if zoned.String() != "fe80::/64" {
		t.Errorf("with a zone: %s", zoned)
	}
}

// TestGuests: one client used to be able to take every place.
func TestGuests(t *testing.T) {
	l := limitGuests(nil)
	l.max, l.maxEach = 5, 2
	a, b, local := netip.MustParsePrefix("192.0.2.1/32"), netip.MustParsePrefix("192.0.2.2/32"), netip.MustParsePrefix("127.0.0.1/32")
	for i, step := range []struct {
		from netip.Prefix
		ok   bool
	}{{a, true}, {a, true}, {a, false}, {b, true}, {local, true}, {local, true}, {b, false}, {local, false}} {
		if ok := l.enter(step.from); ok != step.ok {
			t.Errorf("step %d: %v", i, ok)
		}
	}
	l.leave(a)
	if !l.enter(b) {
		t.Error("nobody can take the place of a client that left")
	}
	for _, p := range []netip.Prefix{a, b, b, local, local} {
		l.leave(p)
	}
	if l.all != 0 || len(l.each) != 0 {
		t.Errorf("%d left, %v", l.all, l.each)
	}
}

// TestGuestsLeave counts real connections to both halves of the relay, however
// they end.
func TestGuestsLeave(t *testing.T) {
	srv, err := Listen(t.Context(), "127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mailbox, transit := srv.mailboxLn.(*guestListener), srv.transitLn.(*guestListener)
	mailbox.max, transit.max = 2, 2
	go srv.Serve(t.Context())
	for range 10 {
		for _, open := range []func() io.Closer{
			func() io.Closer {
				c, _, err := websocket.Dial(t.Context(), srv.MailboxURL(), nil)
				if err != nil {
					t.Fatal(err)
				}
				return closer(c.CloseNow)
			},
			func() io.Closer {
				var both [2]net.Conn
				for i := range both {
					c, err := net.Dial("tcp", transit.Addr().String())
					if err != nil {
						t.Fatal(err)
					}
					fmt.Fprintf(c, "please relay %064d for side %016d\n", 0, i)
					both[i] = c
				}
				for _, c := range both {
					c.SetReadDeadline(time.Now().Add(5 * time.Second))
					if line, err := readLine(c); line != "ok" {
						t.Fatalf("%q, %v", line, err)
					}
				}
				return closer(func() error { return errors.Join(both[0].Close(), both[1].Close()) })
			},
		} {
			open().Close()
			for _, l := range []*guestListener{mailbox, transit} {
				for deadline := time.Now().Add(5 * time.Second); l.count() > 0; time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("%d connections still count", l.count())
					}
				}
			}
		}
	}
	// Those that don't fit are turned away.
	var conns []net.Conn
	for range 3 {
		c, err := net.Dial("tcp", transit.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		conns = append(conns, c)
	}
	conns[2].SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conns[2].Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("the third connection got in: %v", err)
	}
}

type closer func() error

func (c closer) Close() error { return c() }

func (l *guestListener) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.all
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
