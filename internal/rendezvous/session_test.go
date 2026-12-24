package rendezvous_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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

// TestReflectedMessages: a relay that plays our own messages back to us, under
// our side or another, must not get a session out of it.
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
