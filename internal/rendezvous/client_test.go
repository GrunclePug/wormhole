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
