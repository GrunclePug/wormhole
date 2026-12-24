package tunnel

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/wormhole/internal/relay/relaytest"
	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transit"
)

var loopback = transit.Options{Relay: "tcp:127.0.0.1:1", Listen: "127.0.0.1:0"}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// connectPair returns both ends of a tunnel.
func connectPair(t *testing.T, ctx context.Context) (host, client *Tunnel) {
	t.Helper()
	url, _ := relaytest.Start(t)
	open := func(connect func(context.Context, *rendezvous.Session, transit.Options) (*Tunnel, error)) (*Tunnel, error) {
		sess, err := rendezvous.NewSessionWithCode(ctx, url, "test", "1-a-b")
		if err != nil {
			return nil, err
		}
		defer sess.Close(ctx, rendezvous.MoodHappy)
		if _, err := sess.EstablishKey(ctx); err != nil {
			return nil, err
		}
		return connect(ctx, sess, loopback)
	}
	type result struct {
		t   *Tunnel
		err error
	}
	ch := make(chan result, 1)
	go func() { h, err := open(Host); ch <- result{h, err} }()
	client, err := open(Join)
	if err != nil {
		t.Fatal(err)
	}
	r := <-ch
	if r.err != nil {
		t.Fatal(r.err)
	}
	t.Cleanup(func() { client.Close(); r.t.Close() })
	return r.t, client
}

// target runs handle for every connection to the address it returns.
func target(t *testing.T, handle func(*net.TCPConn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); handle(c.(*net.TCPConn)) }()
		}
	}()
	return ln.Addr().String()
}

type running struct {
	host, client chan error
	addr         string
}

// run starts both ends of a tunnel to targetAddr.
func run(t *testing.T, ctx, hostCtx context.Context, targetAddr string) running {
	t.Helper()
	h, c := connectPair(t, ctx)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := running{make(chan error, 1), make(chan error, 1), ln.Addr().String()}
	go func() { r.host <- h.Forward(hostCtx, targetAddr, io.Discard) }()
	go func() { r.client <- c.Listen(ctx, ln) }()
	return r
}

func dial(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(10 * time.Second))
	return c.(*net.TCPConn)
}

func waitFor(t *testing.T, what string, ch chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s is still running", what)
		return nil
	}
}

// TestRequestAndReply finishes its requests with a half-close, as a client of
// a one-shot protocol does, over several connections at once.
func TestRequestAndReply(t *testing.T) {
	ctx := testContext(t)
	payload := strings.Repeat("0123456789abcdef", 100_000)
	r := run(t, ctx, ctx, target(t, func(c *net.TCPConn) {
		data, _ := io.ReadAll(c)
		c.Write(bytes.ToUpper(data))
	}))
	errc := make(chan error, 4)
	for range cap(errc) {
		c := dial(t, r.addr)
		go func() {
			io.WriteString(c, payload)
			c.CloseWrite()
			got, err := io.ReadAll(c)
			if err == nil && string(got) != strings.ToUpper(payload) {
				err = errors.New("wrong reply")
			}
			errc <- err
		}()
	}
	for range cap(errc) {
		if err := waitFor(t, "a request", errc); err != nil {
			t.Error(err)
		}
	}
}

// TestLeaving: when one end stops, both must return, even with a connection
// still open. Neither used to.
func TestLeaving(t *testing.T) {
	for _, tt := range []string{"host stops", "client stops"} {
		t.Run(tt, func(t *testing.T) {
			ctx := testContext(t)
			hostCtx, stopHost := context.WithCancel(ctx)
			clientCtx, stopClient := context.WithCancel(ctx)
			defer stopHost()
			defer stopClient()
			h, c := connectPair(t, ctx)
			addr := target(t, func(c *net.TCPConn) { io.Copy(c, c) })
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			host, client := make(chan error, 1), make(chan error, 1)
			go func() { host <- h.Forward(hostCtx, addr, io.Discard) }()
			go func() { client <- c.Listen(clientCtx, ln) }()

			conn := dial(t, ln.Addr().String())
			io.WriteString(conn, "x")
			if _, err := io.ReadFull(conn, make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			stopped, other := host, client
			if tt == "host stops" {
				stopHost()
			} else {
				stopClient()
				stopped, other = client, host
			}
			if err := waitFor(t, "the end that stopped", stopped); !errors.Is(err, context.Canceled) {
				t.Errorf("it returned %v", err)
			}
			if err := waitFor(t, "the other end", other); !errors.Is(err, ErrPeerLeft) {
				t.Errorf("the other end returned %v", err)
			}
			if _, err := conn.Read(make([]byte, 1)); err == nil {
				t.Error("the connection is still open")
			}
			if c, err := net.Dial("tcp", ln.Addr().String()); err == nil {
				c.Close()
				t.Error("still listening")
			}
		})
	}
}

// TestAbortedDownload: yamux doesn't tell the host that nobody reads any more.
func TestAbortedDownload(t *testing.T) {
	old := stallTimeout
	stallTimeout = 100 * time.Millisecond
	t.Cleanup(func() { stallTimeout = old })

	ctx := testContext(t)
	ended := make(chan error, 1)
	r := run(t, ctx, ctx, target(t, func(c *net.TCPConn) {
		for {
			if _, err := c.Write(make([]byte, 32<<10)); err != nil {
				ended <- nil
				return
			}
		}
	}))
	c := dial(t, r.addr)
	if _, err := io.ReadFull(c, make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	c.SetLinger(0)
	c.Close()
	waitFor(t, "the endless download", ended)
}

func TestTargetDown(t *testing.T) {
	ctx := testContext(t)
	r := run(t, ctx, ctx, "127.0.0.1:1")
	if data, err := io.ReadAll(dial(t, r.addr)); err != nil || len(data) > 0 {
		t.Fatalf("got %q, %v", data, err)
	}
}

// TestPipe is what ssh uses: it must end when the server is done, though
// nothing closes its input. It used to hang.
func TestPipe(t *testing.T) {
	ctx := testContext(t)
	host, client := connectPair(t, ctx)
	addr := target(t, func(c *net.TCPConn) {
		buf := make([]byte, 5)
		io.ReadFull(c, buf)
		c.Write(bytes.ToUpper(buf))
	})
	go host.Forward(ctx, addr, io.Discard)

	in, inW := io.Pipe()
	defer inW.Close()
	go io.WriteString(inW, "hello")
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- client.Pipe(ctx, in, &out) }()
	if err := waitFor(t, "Pipe", done); err != nil || out.String() != "HELLO" {
		t.Fatalf("got %q, %v", out.String(), err)
	}
}

func TestAddress(t *testing.T) {
	for in, want := range map[string]string{
		"3000":              "127.0.0.1:3000",
		":3000":             "127.0.0.1:3000", // to net.Listen, this means every interface
		"0.0.0.0:3000":      "0.0.0.0:3000",
		"db.example:5432":   "db.example:5432",
		"[::1]:22":          "[::1]:22",
		"0":                 "127.0.0.1:0",
		"65536":             "",
		"-1":                "",
		"http":              "",
		"localhost:http":    "",
		"localhost":         "",
		"":                  "",
		"4-purple-sausages": "",
	} {
		if got, err := Address(in); got != want || (err == nil) != (want != "") {
			t.Errorf("Address(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}
