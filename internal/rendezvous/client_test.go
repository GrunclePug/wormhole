package rendezvous

import (
	"context"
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
		for buf := make([]byte, 64<<10); err == nil; {
			_, err = msg.Read(buf)
			time.Sleep(500 * time.Microsecond)
		}
		select {
		case err := <-answered:
			if err != nil {
				result <- err.Error()
			}
			result <- ""
		default:
			result <- "no answer to the ping before the end of the message"
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	c := newClient("ws"+strings.TrimPrefix(srv.URL, "http"), "test")
	if err := c.connect(ctx); err != nil {
		t.Fatal(err)
	}
	defer c.abort()
	if err := c.add(ctx, "0", make([]byte, 20<<20)); err != nil {
		t.Fatal(err)
	}
	if msg := <-result; msg != "" {
		t.Fatal(msg)
	}
}
