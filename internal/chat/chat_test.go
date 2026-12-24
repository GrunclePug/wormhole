package chat

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grunclepug/wormhole/internal/relay/relaytest"
	"github.com/grunclepug/wormhole/internal/rendezvous"
)

func newSessions(t *testing.T) (ctx context.Context, a, b *rendezvous.Session) {
	t.Helper()
	return newSessionsVia(t, func(url string) string { return url })
}

// newSessionsVia has a use the address that via returns for the relay's.
func newSessionsVia(t *testing.T, via func(url string) string) (ctx context.Context, a, b *rendezvous.Session) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	url, _ := relaytest.Start(t)
	open := func(url string) *rendezvous.Session {
		s, err := rendezvous.NewSessionWithCode(ctx, url, "test", "1-a-b")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close(ctx, "") })
		return s
	}
	a, b = open(via(url)), open(url)
	errc := make(chan error, 1)
	go func() { _, err := a.EstablishKey(ctx); errc <- err }()
	if _, err := b.EstablishKey(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	return ctx, a, b
}

// side is one end of a chat that the test types into and reads from.
type side struct {
	in     *io.PipeWriter
	out    *bufio.Reader
	status bytes.Buffer // read it only after done
	done   chan error
}

func start(ctx context.Context, sess *rendezvous.Session, silent, receiveOnly bool) *side {
	return startWith(ctx, sess, Options{Silent: silent, ReceiveOnly: receiveOnly})
}

func startWith(ctx context.Context, sess *rendezvous.Session, opts Options) *side {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &side{in: inW, out: bufio.NewReader(outR), done: make(chan error, 1)}
	go func() {
		opts.In, opts.Out, opts.Status = inR, outW, &s.status
		err := Run(ctx, sess, opts)
		outW.Close()
		s.done <- err
	}()
	return s
}

func (s *side) expect(t *testing.T, want string) {
	t.Helper()
	if got, err := s.out.ReadString('\n'); err != nil || got != want+"\n" {
		t.Fatalf("got %.80q, %v; want %.80q", got, err, want)
	}
}

func (s *side) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-s.done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("still running")
		return nil
	}
}

func TestConversation(t *testing.T) {
	ctx, sa, sb := newSessions(t)
	a, b := startWith(ctx, sa, Options{Interactive: true}), startWith(ctx, sb, Options{Interactive: true})
	io.WriteString(a.in, "hello\n\n  \n")
	a.expect(t, "[you]  hello")
	b.expect(t, "[peer] hello")
	io.WriteString(b.in, "hi there\n")
	b.expect(t, "[you]  hi there")
	a.expect(t, "[peer] hi there")
	io.WriteString(a.in, "/quit\n")
	if err := a.wait(t); err != nil {
		t.Error(err)
	}
	if err := b.wait(t); err != nil || !strings.Contains(b.status.String(), "left") {
		t.Errorf("%v, status %q", err, b.status.String())
	}
}

// TestSilentPipe is `producer | wormhole chat -s` into `wormhole listen -s`.
func TestSilentPipe(t *testing.T) {
	ctx, sa, sb := newSessions(t)
	a, b := start(ctx, sa, true, false), start(ctx, sb, true, true)
	long := strings.Repeat("x", 100_000) // used to end the chat without a word
	go func() {
		io.WriteString(a.in, "one\n\n/quit\nDOS\r\n"+long+"\nlast line, unterminated")
		a.in.Close()
	}()
	b.expect(t, "one")
	b.expect(t, "")
	b.expect(t, "/quit") // is only a command when typed
	b.expect(t, "DOS\r")
	b.expect(t, long)
	b.expect(t, "last line, unterminated")
	if err := errors.Join(a.wait(t), b.wait(t)); err != nil {
		t.Error(err)
	}
	if a.status.Len()+b.status.Len() > 0 {
		t.Errorf("not silent: %q %q", a.status.String(), b.status.String())
	}
}

// newSlowSessions is newSessions, but nothing that a sends gets through while slow
// is locked.
func newSlowSessions(t *testing.T) (ctx context.Context, a, b *rendezvous.Session, slow *sync.Mutex) {
	slow = new(sync.Mutex)
	ctx, a, b = newSessionsVia(t, func(url string) string {
		addr := strings.TrimSuffix(strings.TrimPrefix(url, "ws://"), "/v1")
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			defer ln.Close()
			us, err := ln.Accept()
			if err != nil {
				return
			}
			defer us.Close()
			server, err := net.Dial("tcp", addr)
			if err != nil {
				return
			}
			defer server.Close()
			go io.Copy(us, server)
			for buf := make([]byte, 1000); ; {
				n, err := us.Read(buf)
				slow.Lock()
				server.Write(buf[:n])
				slow.Unlock()
				if err != nil {
					return
				}
			}
		}()
		return "ws://" + ln.Addr().String() + "/v1"
	})
	return ctx, a, b, slow
}

// TestSlowConnection: a chat used to end as soon as the last line was on its way.
// Closing the connection could then cut it off, and nobody noticed.
func TestSlowConnection(t *testing.T) {
	ctx, sa, sb, slow := newSlowSessions(t)
	a, b := start(ctx, sa, true, false), start(ctx, sb, true, true)
	slow.Lock()
	io.WriteString(a.in, "one\ntwo\n")
	a.in.Close()
	select {
	case err := <-a.done:
		t.Errorf("it left before anything had arrived: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	slow.Unlock()
	b.expect(t, "one")
	b.expect(t, "two")
	if err := errors.Join(a.wait(t), b.wait(t)); err != nil {
		t.Error(err)
	}
}

// TestQuitWithoutAnswer: a user who leaves doesn't want to wait forever.
func TestQuitWithoutAnswer(t *testing.T) {
	defer func(d time.Duration) { quitTimeout = d }(quitTimeout)
	quitTimeout = 200 * time.Millisecond
	ctx, sa, _, slow := newSlowSessions(t)
	a := startWith(ctx, sa, Options{Interactive: true})
	slow.Lock()
	defer slow.Unlock()
	io.WriteString(a.in, "/quit\n")
	if err := a.wait(t); err == nil || !strings.Contains(err.Error(), "does not answer") {
		t.Errorf("got %v", err)
	}
}

// TestConnectionLostAtTheEnd: the other side may not have everything.
func TestConnectionLostAtTheEnd(t *testing.T) {
	ctx, sa, _ := newSessions(t)
	sa.Close(ctx, "")
	a := start(ctx, sa, true, false)
	a.in.Close()
	if err := a.wait(t); err == nil {
		t.Error("no error")
	}
}

func TestPeerCannotControlTheTerminal(t *testing.T) {
	ctx, sa, sb := newSessions(t)
	b := start(ctx, sb, false, true)
	if err := send(ctx, sa, message{Type: typeChat, Text: "a\x1b[2J\r\n[you]  I agree"}); err != nil {
		t.Fatal(err)
	}
	b.expect(t, `[peer] a\u{1b}[2J\r\n[you]  I agree`)
}

// TestInterrupt: Ctrl+C used to leave the other side waiting.
func TestInterrupt(t *testing.T) {
	ctx, sa, sb := newSessions(t)
	actx, cancel := context.WithCancel(ctx)
	a, b := start(actx, sa, false, true), start(ctx, sb, false, true)
	cancel()
	if err := a.wait(t); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if err := b.wait(t); err != nil {
		t.Errorf("other side: %v", err)
	}
}

func TestLineTooLong(t *testing.T) {
	ctx, sa, _ := newSessions(t)
	a := start(ctx, sa, true, false)
	go io.WriteString(a.in, strings.Repeat("x", maxLine+1))
	if err := a.wait(t); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("got %v", err)
	}
}

func TestInputNotUTF8(t *testing.T) {
	ctx, sa, _ := newSessions(t)
	a := start(ctx, sa, true, false)
	go io.WriteString(a.in, "caf\xe9\n")
	if err := a.wait(t); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Fatalf("got %v", err)
	}
}

// TestPeerLeavesEarly: whoever pipes something in must learn that not all of it
// arrived.
func TestPeerLeavesEarly(t *testing.T) {
	ctx, sa, sb := newSessions(t)
	a := start(ctx, sa, true, false)
	if err := send(ctx, sb, message{Type: typeLeave}); err != nil {
		t.Fatal(err)
	}
	if err := a.wait(t); err == nil || !strings.Contains(err.Error(), "before the end") {
		t.Fatalf("got %v", err)
	}
}

func TestOutputFails(t *testing.T) {
	ctx, sa, sb := newSessions(t)
	full := errors.New("disk full")
	r, w := io.Pipe()
	r.CloseWithError(full)
	done := make(chan error, 1)
	go func() { done <- Run(ctx, sb, Options{Out: w, Status: io.Discard, Silent: true, ReceiveOnly: true}) }()
	a := startWith(ctx, sa, Options{Interactive: true})
	go io.WriteString(a.in, "hello\n")
	if err := <-done; !errors.Is(err, full) {
		t.Fatalf("got %v", err)
	}
	a.expect(t, "[you]  hello")
	select {
	case err := <-a.done:
		t.Errorf("the other side thinks that it went well: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}
