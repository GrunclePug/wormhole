package chat

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/wormhole/internal/relay/relaytest"
	"github.com/grunclepug/wormhole/internal/rendezvous"
)

func newSessions(t *testing.T) (ctx context.Context, a, b *rendezvous.Session) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	url, _ := relaytest.Start(t)
	open := func() *rendezvous.Session {
		s, err := rendezvous.NewSessionWithCode(ctx, url, "test", "1-a-b")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close(ctx, "") })
		return s
	}
	a, b = open(), open()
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
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := &side{in: inW, out: bufio.NewReader(outR), done: make(chan error, 1)}
	go func() {
		err := Run(ctx, sess, Options{In: inR, Out: outW, Status: &s.status, Silent: silent, ReceiveOnly: receiveOnly})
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
	a, b := start(ctx, sa, false, false), start(ctx, sb, false, false)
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
		io.WriteString(a.in, "one\n\n"+long+"\nlast line, unterminated")
		a.in.Close()
	}()
	b.expect(t, "one")
	b.expect(t, "")
	b.expect(t, long)
	b.expect(t, "last line, unterminated")
	if err := errors.Join(a.wait(t), b.wait(t)); err != nil {
		t.Error(err)
	}
	if a.status.Len()+b.status.Len() > 0 {
		t.Errorf("not silent: %q %q", a.status.String(), b.status.String())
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
