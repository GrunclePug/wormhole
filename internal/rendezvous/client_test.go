package rendezvous

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/grunclepug/wormhole/internal/crypto/spake2"
)

// TestPingDuringLargeMessage: servers drop a client that doesn't answer their
// pings, which must not have to wait for a large message to go out.
func TestPingDuringLargeMessage(t *testing.T) {
	const size = 20 << 20 // twice that on its way, in hex
	result := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		c.SetReadLimit(-1)
		c.Write(ctx, websocket.MessageText, []byte(`{"type":"welcome","welcome":{}}`))
		c.Read(ctx) // bind
		_, msg, err := c.Reader(ctx)
		if err != nil {
			result <- err.Error()
			return
		}
		answered := make(chan error, 1)
		go func() { answered <- c.Ping(ctx) }()
		buf := make([]byte, 64<<10)
		for got := 0; got < size; { // half of it
			n, err := msg.Read(buf)
			if err != nil {
				result <- err.Error()
				return
			}
			got += n
			time.Sleep(500 * time.Microsecond)
		}
		select {
		case err := <-answered:
			if err != nil {
				result <- err.Error()
			}
			result <- ""
		default:
			result <- "no answer to the ping in the first half of the message"
		}
		io.Copy(io.Discard, msg)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	c := newClient("ws"+strings.TrimPrefix(srv.URL, "http"), "test")
	if err := c.connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.abort()
	if err := c.add(ctx, "0", make([]byte, size)); err != nil {
		t.Fatal(err)
	}
	if msg := <-result; msg != "" {
		t.Fatal(msg)
	}
}

// TestSilentServer: only the welcome used to have a time limit.
func TestSilentServer(t *testing.T) {
	defer func(d time.Duration) { serverTimeout = d }(serverTimeout)
	serverTimeout = 200 * time.Millisecond
	for _, says := range []string{"", `{"type":"welcome","welcome":{}}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			if says != "" {
				c.Write(r.Context(), websocket.MessageText, []byte(says))
			}
			for err == nil {
				_, _, err = c.Read(r.Context())
			}
		}))
		defer srv.Close()
		url := "ws" + strings.TrimPrefix(srv.URL, "http")
		_, _, err := NewSession(t.Context(), url, "", 2)
		_, err2 := NewSessionWithCode(t.Context(), url, "", "7-a")
		for _, err := range []error{err, err2} {
			if err == nil || !strings.Contains(err.Error(), "does not answer") {
				t.Errorf("after %q: %v", says, err)
			}
		}
	}
}

// TestRelease: the release of the nameplate must not hold up the key exchange,
// and has to come by itself even if the peer then falls silent.
func TestRelease(t *testing.T) {
	defer func(d time.Duration) { releaseDelay = d }(releaseDelay)
	releaseDelay = 200 * time.Millisecond
	peer, err := spake2.NewSPAKE2Symmetric([]byte("7-a"), []byte("test"))
	if err != nil {
		t.Fatal(err)
	}
	pake, err := peer.Start()
	if err != nil {
		t.Fatal(err)
	}
	pakeBody := hex.EncodeToString(fmt.Appendf(nil, `{"pake_v1":"%x"}`, pake))

	got := make(chan string, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(got)
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		say := func(format string, args ...any) {
			c.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, format, args...))
		}
		say(`{"type":"welcome","welcome":{}}`)
		for {
			_, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var m struct{ Type, Phase string }
			if err := json.Unmarshal(data, &m); err != nil {
				return
			}
			switch m.Type {
			case "claim":
				say(`{"type":"claimed","mailbox":"m"}`)
			case "open":
				say(`{"type":"message","side":"x","phase":"pake","body":"%s"}`, pakeBody)
			case "close":
				say(`{"type":"closed"}`)
			}
			got <- strings.TrimSpace(m.Type + " " + m.Phase)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s, err := NewSessionWithCode(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), "test", "7-a")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.EstablishKey(ctx) // the peer never confirms the key
	}()
	for _, want := range []string{"bind", "claim", "open", "add pake", "add version", "release"} {
		if msg := <-got; msg != want {
			t.Fatalf("the server got %q, want %q", msg, want)
		}
	}
	cancel()
	<-done
	var rest []string
	for msg := range got {
		rest = append(rest, msg)
	}
	if !slices.Equal(rest, []string{"close"}) {
		t.Errorf("after the release, the server got %q", rest)
	}
}

// TestRefusedMessage: Flush used to look only at whether the server had the last
// message.
func TestRefusedMessage(t *testing.T) {
	c := newClient("", "")
	c.sent = "2"
	c.handle(serverMsg{Type: "message", Side: c.side, Phase: "0"})
	c.handle(serverMsg{Type: "error", Error: "full"})
	c.handle(serverMsg{Type: "message", Side: c.side, Phase: "2"})
	if err := c.flush(t.Context()); err == nil || !strings.Contains(err.Error(), "full") {
		t.Errorf("flush = %v", err)
	}
}
