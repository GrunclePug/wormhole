package rendezvous_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/grunclepug/wormhole/internal/relay/relaytest"
	"github.com/grunclepug/wormhole/internal/rendezvous"
)

const appID = "example.com/test"

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

type result struct {
	verifier []byte
	err      error
}

func establish(ctx context.Context, s *rendezvous.Session) <-chan result {
	ch := make(chan result, 1)
	go func() {
		v, err := s.EstablishKey(ctx)
		ch <- result{v, err}
	}()
	return ch
}

func pair(t *testing.T, ctx context.Context, url string) (a, b *rendezvous.Session) {
	t.Helper()
	a, code, err := rendezvous.NewSession(ctx, url, appID, 2)
	if err != nil {
		t.Fatal(err)
	}
	b, err = rendezvous.NewSessionWithCode(ctx, url, appID, code)
	if err != nil {
		t.Fatal(err)
	}
	ca, cb := establish(ctx, a), establish(ctx, b)
	ra, rb := <-ca, <-cb
	if ra.err != nil || rb.err != nil {
		t.Fatalf("EstablishKey: %v, %v", ra.err, rb.err)
	}
	if len(ra.verifier) != 32 || !bytes.Equal(ra.verifier, rb.verifier) {
		t.Fatalf("verifiers %x and %x", ra.verifier, rb.verifier)
	}
	t.Cleanup(func() {
		a.Close(ctx, rendezvous.MoodHappy)
		b.Close(ctx, rendezvous.MoodHappy)
	})
	return a, b
}

func TestSession(t *testing.T) {
	url, _ := relaytest.Start(t)
	ctx := testContext(t)
	a, b := pair(t, ctx, url)

	for i := range 50 {
		if err := a.SendAppMessage(ctx, fmt.Appendf(nil, "message %d", i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 50 {
		got, err := b.ReceiveAppMessage(ctx)
		if err != nil || string(got) != fmt.Sprintf("message %d", i) {
			t.Fatalf("message %d: %q, %v", i, got, err)
		}
	}
	ka, err := a.DeriveKey("purpose", 32)
	if err != nil {
		t.Fatal(err)
	}
	if kb, _ := b.DeriveKey("purpose", 32); !bytes.Equal(ka, kb) {
		t.Fatal("derived keys differ")
	}
}

// TestLargeMessage: anything above 32 KiB used to break the connection.
func TestLargeMessage(t *testing.T) {
	url, _ := relaytest.Start(t)
	ctx := testContext(t)
	a, b := pair(t, ctx, url)

	big := bytes.Repeat([]byte{0xa5}, rendezvous.MaxMessage)
	if err := a.SendAppMessage(ctx, big); err != nil {
		t.Fatal(err)
	}
	if got, err := b.ReceiveAppMessage(ctx); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("got %d bytes, %v", len(got), err)
	}
	if err := a.SendAppMessage(ctx, append(big, 0)); !errors.Is(err, rendezvous.ErrTooLarge) {
		t.Fatalf("oversized message: %v", err)
	}
}

func TestWrongCode(t *testing.T) {
	url, _ := relaytest.Start(t)
	ctx := testContext(t)
	a, err := rendezvous.NewSessionWithCode(ctx, url, appID, "5-right-words")
	if err != nil {
		t.Fatal(err)
	}
	b, err := rendezvous.NewSessionWithCode(ctx, url, appID, "5-wrong-words")
	if err != nil {
		t.Fatal(err)
	}
	ca, cb := establish(ctx, a), establish(ctx, b)
	for _, r := range []result{<-ca, <-cb} {
		if !errors.Is(r.err, rendezvous.ErrWrongCode) || r.verifier != nil {
			t.Fatalf("EstablishKey = %x, %v", r.verifier, r.err)
		}
	}
	// Nothing may be sent or derived without a confirmed key.
	if err := a.SendAppMessage(ctx, []byte("secret")); !errors.Is(err, rendezvous.ErrNoKeyYet) {
		t.Fatalf("SendAppMessage = %v", err)
	}
	if _, err := a.DeriveKey("x", 32); !errors.Is(err, rendezvous.ErrNoKeyYet) {
		t.Fatalf("DeriveKey = %v", err)
	}
}

func TestThirdPartyIsTurnedAway(t *testing.T) {
	url, _ := relaytest.Start(t)
	ctx := testContext(t)
	for i := range 3 {
		s, err := rendezvous.NewSessionWithCode(ctx, url, appID, "5-some-words")
		if (err == nil) != (i < 2) {
			t.Fatalf("session %d: %v", i, err)
		}
		if err == nil {
			defer s.Close(ctx, rendezvous.MoodErrory)
		}
	}
}

// fakeServer runs a mailbox server that answers however the test likes.
func fakeServer(t *testing.T, serve func(ctx context.Context, c *websocket.Conn)) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		serve(r.Context(), c)
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func say(ctx context.Context, c *websocket.Conn, s string) {
	_ = c.Write(ctx, websocket.MessageText, []byte(s))
}

func TestServerRefusal(t *testing.T) {
	url := fakeServer(t, func(ctx context.Context, c *websocket.Conn) {
		say(ctx, c, `{"type":"welcome","welcome":{"error":"go away"}}`)
		c.Read(ctx)
	})
	_, _, err := rendezvous.NewSession(testContext(t), url, appID, 2)
	if err == nil || !strings.Contains(err.Error(), "go away") {
		t.Fatalf("NewSession = %v", err)
	}
}

// TestCloseDoesNotHang: Close used to wait without limit for a server that
// never confirmed the release of the nameplate.
func TestCloseDoesNotHang(t *testing.T) {
	url := fakeServer(t, func(ctx context.Context, c *websocket.Conn) {
		say(ctx, c, `{"type":"welcome","welcome":{}}`)
		say(ctx, c, `{"type":"claimed","mailbox":"m"}`)
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	})
	s, err := rendezvous.NewSessionWithCode(testContext(t), url, appID, "1-a-b")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { s.Close(context.Background(), rendezvous.MoodHappy); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hangs")
	}
}

// TestReflectedMessages: a relay that plays our own messages back to us must
// not get a session out of it.
func TestReflectedMessages(t *testing.T) {
	url := fakeServer(t, func(ctx context.Context, c *websocket.Conn) {
		say(ctx, c, `{"type":"welcome","welcome":{}}`)
		say(ctx, c, `{"type":"claimed","mailbox":"m"}`)
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			if s := string(data); strings.Contains(s, `"type":"add"`) {
				say(ctx, c, strings.Replace(s, `"type":"add"`, `"type":"message","side":"evil"`, 1))
			}
		}
	})
	s, err := rendezvous.NewSessionWithCode(testContext(t), url, appID, "1-a-b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.EstablishKey(testContext(t)); err == nil {
		t.Fatal("EstablishKey accepted a reflected exchange")
	}
}

// TestRelayCannotChooseTheCode: the nameplate is the start of the code that the
// user reads out. This one shows a code that the relay knows, and hides ours.
func TestRelayCannotChooseTheCode(t *testing.T) {
	for _, nameplate := range []string{`7-crossover-clockwork\n\u001b[8m`, "7-crossover-clockwork", "", strings.Repeat("7", 1000)} {
		url := fakeServer(t, func(ctx context.Context, c *websocket.Conn) {
			say(ctx, c, `{"type":"welcome","welcome":{}}`)
			say(ctx, c, `{"type":"allocated","nameplate":"`+nameplate+`"}`)
			say(ctx, c, `{"type":"claimed","mailbox":"m"}`)
			if nameplate == "" {
				say(ctx, c, `{"type":"error","error":"none left"}`)
			}
			<-ctx.Done()
		})
		if _, code, err := rendezvous.NewSession(testContext(t), url, appID, 2); err == nil || code != "" {
			t.Errorf("NewSession = %q, %v", code, err)
		}
	}
}

// TestRelayCannotFillMemory: only the bodies of messages used to count.
func TestRelayCannotFillMemory(t *testing.T) {
	sent := make(chan int, 1)
	url := fakeServer(t, func(ctx context.Context, c *websocket.Conn) {
		say(ctx, c, `{"type":"welcome","welcome":{}}`)
		say(ctx, c, `{"type":"claimed","mailbox":"m"}`)
		big := strings.Repeat("a", 1<<20)
		for i := range 40 {
			say(ctx, c, fmt.Sprintf(`{"type":"message","side":"%s","phase":"%d","body":""}`, big, i))
			say(ctx, c, fmt.Sprintf(`{"type":"message","side":"x","phase":"%d%s","body":""}`, i, big))
		}
		sent <- 1
		<-ctx.Done()
	})
	ctx := testContext(t)
	s, err := rendezvous.NewSessionWithCode(ctx, url, appID, "1-a-b")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx, "")
	select {
	case <-sent:
	case <-ctx.Done():
		t.Fatal("the client stopped reading, so it held on to these messages")
	}
	if n := heapMiB(); n > 40 {
		t.Errorf("%d MiB in use", n)
	}
}

func heapMiB() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc >> 20
}

// TestManySmallMessages: it is not only what they contain that takes up memory.
func TestManySmallMessages(t *testing.T) {
	const total = 300_000
	var sent atomic.Int32
	padding := strings.Repeat("a", 200)
	url := fakeServer(t, func(ctx context.Context, c *websocket.Conn) {
		say(ctx, c, `{"type":"welcome","welcome":{}}`)
		say(ctx, c, `{"type":"claimed","mailbox":"m"}`)
		for i := range total {
			say(ctx, c, fmt.Sprintf(`{"type":"message","side":"x","phase":"%d%s","body":""}`, i, padding))
			sent.Add(1)
		}
	})
	ctx := testContext(t)
	s, err := rendezvous.NewSessionWithCode(ctx, url, appID, "1-a-b")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(ctx, "")
	for last := int32(-1); last != sent.Load(); time.Sleep(500 * time.Millisecond) {
		last = sent.Load()
	}
	if n := sent.Load(); n == total {
		t.Error("the client never stops reading")
	}
	if n := heapMiB(); n > 60 {
		t.Errorf("%d MiB in use", n)
	}
}

func TestCancelWhileWaiting(t *testing.T) {
	url, _ := relaytest.Start(t)
	ctx, cancel := context.WithCancel(testContext(t))
	s, _, err := rendezvous.NewSession(ctx, url, appID, 2)
	if err != nil {
		t.Fatal(err)
	}
	ch := establish(ctx, s)
	cancel()
	if r := <-ch; !errors.Is(r.err, context.Canceled) {
		t.Fatalf("EstablishKey = %v", r.err)
	}
}
