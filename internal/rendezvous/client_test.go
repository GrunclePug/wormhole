package rendezvous

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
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
