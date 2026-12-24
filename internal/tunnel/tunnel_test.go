package tunnel

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/grunclepug/wormhole/internal/relay/relaytest"
	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transit"
	"github.com/hashicorp/yamux"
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

// TestStopWhileBusy: what was still on its way used to turn a normal end into
// "connection reset by peer" for the other side.
func TestStopWhileBusy(t *testing.T) {
	for range 5 {
		ctx := testContext(t)
		hostCtx, stopHost := context.WithCancel(ctx)
		defer stopHost()
		h, c := connectPair(t, ctx)
		arrived := make(chan error, 1)
		go h.Forward(hostCtx, target(t, func(c *net.TCPConn) {
			io.ReadFull(c, make([]byte, 1<<20))
			arrived <- nil
			io.Copy(io.Discard, c)
		}), io.Discard)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		client := make(chan error, 1)
		go func() { client <- c.Listen(ctx, ln) }()
		conn := dial(t, ln.Addr().String())
		go func() {
			for buf := make([]byte, 64<<10); ; {
				if _, err := conn.Write(buf); err != nil {
					return
				}
			}
		}()
		waitFor(t, "the upload", arrived)
		stopHost()
		if err := waitFor(t, "the client", client); err != ErrPeerLeft {
			t.Errorf("got %v", err)
		}
	}
}

// TestAbortedDownload: yamux doesn't tell the host that nobody reads any more.
func TestAbortedDownload(t *testing.T) {
	for _, finishFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("after the request ended=%v", finishFirst), func(t *testing.T) {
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
			if finishFirst {
				c.CloseWrite()
			}
			if _, err := io.ReadFull(c, make([]byte, 1000)); err != nil {
				t.Fatal(err)
			}
			c.SetLinger(0)
			c.Close()
			waitFor(t, "the endless download", ended)
		})
	}
}

// TestBrokenConnections: a download that was cut short must not look complete.
func TestBrokenConnections(t *testing.T) {
	t.Run("the target is down", func(t *testing.T) {
		ctx := testContext(t)
		r := run(t, ctx, ctx, "127.0.0.1:1")
		if data, err := io.ReadAll(dial(t, r.addr)); err == nil {
			t.Fatalf("got %q and a normal end", data)
		}
	})
	t.Run("the target breaks", func(t *testing.T) {
		ctx := testContext(t)
		r := run(t, ctx, ctx, target(t, func(c *net.TCPConn) {
			io.WriteString(c, "part")
			io.ReadFull(c, make([]byte, 2))
			c.SetLinger(0)
		}))
		c := dial(t, r.addr)
		if _, err := io.ReadFull(c, make([]byte, 4)); err != nil {
			t.Fatal(err)
		}
		io.WriteString(c, "go")
		if data, err := io.ReadAll(c); err == nil {
			t.Fatalf("got %q and a normal end", data)
		}
	})
	t.Run("the host stops", func(t *testing.T) {
		ctx := testContext(t)
		hostCtx, stopHost := context.WithCancel(ctx)
		defer stopHost()
		r := run(t, ctx, hostCtx, target(t, func(c *net.TCPConn) {
			io.WriteString(c, "part")
			io.Copy(io.Discard, c)
		}))
		c := dial(t, r.addr)
		if _, err := io.ReadFull(c, make([]byte, 4)); err != nil {
			t.Fatal(err)
		}
		stopHost()
		if data, err := io.ReadAll(c); err == nil {
			t.Fatalf("got %q and a normal end", data)
		}
	})
	t.Run("the client breaks", func(t *testing.T) {
		ctx := testContext(t)
		upload := make(chan error, 1)
		r := run(t, ctx, ctx, target(t, func(c *net.TCPConn) {
			_, err := io.Copy(io.Discard, c)
			if err == nil {
				err = errors.New("a normal end")
			} else {
				err = nil
			}
			upload <- err
		}))
		c := dial(t, r.addr)
		io.WriteString(c, "part")
		c.SetLinger(0)
		c.Close()
		if err := waitFor(t, "the target", upload); err != nil {
			t.Error(err)
		}
	})
}

// TestConnectionLimit has a client that opens connections without end.
func TestConnectionLimit(t *testing.T) {
	ctx := testContext(t)
	host, client := connectPair(t, ctx)
	var open, most atomic.Int32
	addr := target(t, func(c *net.TCPConn) {
		most.Store(max(most.Load(), open.Add(1)))
		defer open.Add(-1)
		io.Copy(io.Discard, c)
	})
	go host.Forward(ctx, addr, io.Discard)

	const total = maxConns + 100
	streams := make(chan *yamux.Stream, total)
	go func() {
		for range total {
			s, err := client.mux.OpenStream()
			if err != nil {
				t.Error(err)
				return
			}
			streams <- s
		}
	}()
	var opened []*yamux.Stream
	for len(opened) < maxConns {
		opened = append(opened, <-streams)
	}
	time.Sleep(200 * time.Millisecond)
	if n := most.Load(); n > maxConns {
		t.Errorf("%d connections at once", n)
	}
	// The rest must get their turn.
	for _, s := range opened {
		s.Close()
	}
	for len(opened) < total {
		select {
		case s := <-streams:
			opened = append(opened, s)
			s.Close()
		case <-ctx.Done():
			t.Fatalf("only %d connections went through", len(opened))
		}
	}
}

// TestListenerLimit has a program at the client's end open connections without
// end. Every one of them used to get a goroutine and a file descriptor.
func TestListenerLimit(t *testing.T) {
	ctx := testContext(t)
	_, client := connectPair(t, ctx) // a host that accepts nothing
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go client.Listen(ctx, ln)
	for range maxConns + 100 {
		dial(t, ln.Addr().String())
	}
	time.Sleep(100 * time.Millisecond)
	if n := client.open.Load(); n != maxConns {
		t.Errorf("%d connections at once", n)
	}
}

// frame builds a yamux frame.
func frame(kind byte, flags uint16, id, length uint32) []byte {
	b := binary.BigEndian.AppendUint16([]byte{0, kind}, flags)
	b = binary.BigEndian.AppendUint32(b, id)
	return binary.BigEndian.AppendUint32(b, length)
}

const (
	flagSYN = 1
	flagRST = 8
)

// attack connects to a host that forwards to addr, as a client that writes
// whatever it likes.
func attack(t *testing.T, ctx context.Context, addr string) (*Tunnel, io.Writer, chan error) {
	t.Helper()
	host, client := connectPair(t, ctx)
	done := make(chan error, 1)
	go func() { done <- host.Forward(ctx, addr, io.Discard) }()
	return host, client.line.ReadWriteCloser, done
}

// TestResetStreams: resetting a stream makes yamux forget it at once. Its
// connection has to end too, even if the target has nothing to say. Otherwise a
// client could make the host open any number of those.
func TestResetStreams(t *testing.T) {
	ctx := testContext(t)
	host, conn, _ := attack(t, ctx, target(t, func(*net.TCPConn) { <-ctx.Done() }))
	await := func(want int32) {
		t.Helper()
		for host.open.Load() != want || host.mux.NumStreams() != int(want) {
			if ctx.Err() != nil {
				t.Fatalf("%d connections and %d streams, not %d", host.open.Load(), host.mux.NumStreams(), want)
			}
			time.Sleep(time.Millisecond)
		}
	}
	const streams = 100
	for i := range uint32(streams) {
		conn.Write(append(frame(frameData, flagSYN, 2*i+1, 2), 0, 0)) // an empty request
	}
	await(streams)
	time.Sleep(50 * time.Millisecond) // for the requests to arrive
	for i := range uint32(streams) {
		conn.Write(frame(frameData, flagRST, 2*i+1, 0))
	}
	await(0)
}

// TestPingFlood: every ping used to cost a goroutine for up to three minutes.
func TestPingFlood(t *testing.T) {
	ctx := testContext(t)
	_, conn, done := attack(t, ctx, "127.0.0.1:1")
	flood := bytes.Repeat(frame(framePing, flagSYN, 0, 7), 5000)
	go func() {
		for ctx.Err() == nil {
			if _, err := conn.Write(flood); err != nil {
				return
			}
		}
	}()
	if err := waitFor(t, "the host", done); !errors.Is(err, errPings) {
		t.Errorf("got %v", err)
	}
}

// TestPingsOverTime: a tunnel that has been open for days must not let more
// through at once.
func TestPingsOverTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &line{}
		ping := frame(framePing, flagSYN, 0, 1)
		for range 1000 {
			if err := l.scan(ping); err != nil {
				t.Fatal(err)
			}
			time.Sleep(30 * time.Second)
		}
		time.Sleep(24 * time.Hour)
		if err := l.scan(bytes.Repeat(ping, maxPings)); err != nil {
			t.Error(err)
		}
		if err := l.scan(ping); err != errPings {
			t.Errorf("got %v", err)
		}
	})
}

// TestScan feeds the same frames in pieces of every size.
func TestScan(t *testing.T) {
	data := slices.Concat(
		frame(frameData, 0, 1, 30), bytes.Repeat([]byte{0, framePing}, 15), // not a header
		frame(1, 0, 1, 1<<30), // a window update has a length, but no data
		frame(framePing, flagSYN, 0, 1),
		frame(frameData, 0, 1, 0),
		frame(frameGoAway, 0, 0, 0),
	)
	for size := 1; size <= len(data); size++ {
		l := &line{}
		for piece := range slices.Chunk(data, size) {
			if l.goodbye {
				t.Fatalf("pieces of %d: goodbye before the end", size)
			}
			if err := l.scan(piece); err != nil {
				t.Fatal(err)
			}
		}
		if !l.goodbye || l.pings != 1 || l.have != 0 || l.skip != 0 {
			t.Errorf("pieces of %d: %+v", size, l)
		}
	}
}

// TestLostLine: only a peer that says goodbye has left.
func TestLostLine(t *testing.T) {
	for name, breakIt := range map[string]func(host *Tunnel){
		"garbage": func(h *Tunnel) { h.line.Write([]byte("not what yamux expects")) },
		"cut":     func(h *Tunnel) { h.line.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := testContext(t)
			host, client := connectPair(t, ctx)
			done := make(chan error, 1)
			go func() { done <- client.Forward(ctx, "127.0.0.1:1", io.Discard) }()
			breakIt(host)
			if err := waitFor(t, "the client", done); !errors.Is(err, errLost) {
				t.Errorf("got %v", err)
			}
		})
	}
}

// TestGoneAfterHalfClose: the target has to notice when the program at the
// other end is gone, even if that had finished its request.
func TestGoneAfterHalfClose(t *testing.T) {
	ctx := testContext(t)
	ended := make(chan error, 1)
	r := run(t, ctx, ctx, target(t, func(c *net.TCPConn) {
		io.WriteString(c, "x")
		io.Copy(io.Discard, c) // until the end of the request
		for {
			time.Sleep(10 * time.Millisecond)
			if _, err := io.WriteString(c, "still here"); err != nil {
				ended <- nil
				return
			}
		}
	}))
	c := dial(t, r.addr)
	c.CloseWrite()
	io.ReadFull(c, make([]byte, 1))
	c.SetLinger(0)
	c.Close()
	waitFor(t, "the target", ended)
}

// TestPeerGivesUpWhileConnecting: it used to take a minute to find out.
func TestPeerGivesUpWhileConnecting(t *testing.T) {
	ctx := testContext(t)
	url, _ := relaytest.Start(t)
	open := func() *rendezvous.Session {
		s, err := rendezvous.NewSessionWithCode(ctx, url, "test", "1-a-b")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close(ctx, "") })
		return s
	}
	us, peer := open(), open()
	go func() {
		if _, err := peer.EstablishKey(ctx); err != nil {
			return
		}
		peer.SendAppMessage(ctx, []byte(`{"transit":{}}`))
		time.Sleep(200 * time.Millisecond)
		peer.SendAppMessage(ctx, []byte(`{"error":"cancelled"}`))
	}()
	if _, err := us.EstablishKey(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := Join(ctx, us, loopback); err == nil || !strings.Contains(err.Error(), `gave up: "cancelled"`) {
		t.Errorf("got %v", err)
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
	go func() { done <- client.Pipe(ctx, in, &out, true) }()
	if err := waitFor(t, "Pipe", done); err != nil || out.String() != "HELLO" {
		t.Fatalf("got %q, %v", out.String(), err)
	}
}

type closableBuffer struct {
	bytes.Buffer
	closed chan struct{}
}

func (b *closableBuffer) Close() error { close(b.closed); return nil }

// TestPipeHalfClose: a target that finishes first used to end the upload to it,
// which looked like a success.
func TestPipeHalfClose(t *testing.T) {
	const size = 2 << 20
	ctx := testContext(t)
	host, client := connectPair(t, ctx)
	got := make(chan int64, 1)
	go host.Forward(ctx, target(t, func(c *net.TCPConn) {
		io.WriteString(c, "bye")
		c.CloseWrite()
		time.Sleep(50 * time.Millisecond)
		n, _ := io.Copy(io.Discard, c)
		got <- n
	}), io.Discard)

	in, inW := io.Pipe()
	out := &closableBuffer{closed: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- client.Pipe(ctx, in, out, false) }()
	<-out.closed // tells whoever reads it, such as ssh
	inW.Write(make([]byte, size))
	inW.Close()
	if err := waitFor(t, "Pipe", done); err != nil || out.String() != "bye" {
		t.Errorf("got %q, %v", out.String(), err)
	}
	if n := <-got; n != size {
		t.Errorf("%d bytes arrived", n)
	}

	// If it closes the connection, the upload has failed.
	host, client = connectPair(t, ctx)
	go host.Forward(ctx, target(t, func(c *net.TCPConn) {}), io.Discard)
	if err := client.Pipe(ctx, endless{}, io.Discard, false); err != errBrokeOff {
		t.Errorf("target closed: %v", err)
	}
}

// TestPipeOnOneSocket: socat, for example, gives a program one socket for both
// standard input and output. Whoever is at its other end has to see ours end.
func TestPipeOnOneSocket(t *testing.T) {
	ctx := testContext(t)
	host, client := connectPair(t, ctx)
	go host.Forward(ctx, target(t, func(c *net.TCPConn) { io.WriteString(c, "bye") }), io.Discard)

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Dup(fds[0])
	if err != nil {
		t.Fatal(err)
	}
	in, out, caller := os.NewFile(uintptr(fds[0]), "in"), os.NewFile(uintptr(fd), "out"), os.NewFile(uintptr(fds[1]), "caller")
	defer in.Close()
	go func() {
		defer caller.Close()
		if got, err := io.ReadAll(caller); err != nil || string(got) != "bye" {
			t.Errorf("got %q, %v", got, err)
		}
	}()
	done := make(chan error, 1)
	go func() { done <- client.Pipe(ctx, in, out, false) }()
	if err := waitFor(t, "Pipe", done); err != nil {
		t.Error(err)
	}
}

// TestPipeLosesTheTarget: nobody looks at the end of a target that has nothing
// more to say. The first case used to count as a success, the second to hang.
func TestPipeLosesTheTarget(t *testing.T) {
	ctx := testContext(t)
	for _, inputEnds := range []bool{true, false} {
		host, client := connectPair(t, ctx)
		gone := make(chan struct{})
		go host.Forward(ctx, target(t, func(c *net.TCPConn) {
			c.CloseWrite()
			time.Sleep(50 * time.Millisecond) // or the reset overtakes the end
			c.SetLinger(0)
			c.Close()
			close(gone)
		}), io.Discard)
		in, inW := io.Pipe()
		defer inW.Close()
		done := make(chan error, 1)
		go func() { done <- client.Pipe(ctx, in, io.Discard, false) }()
		<-gone
		io.WriteString(inW, "too late")
		if inputEnds {
			inW.Close()
		}
		if err := waitFor(t, "Pipe", done); err != errBrokeOff {
			t.Errorf("input ends: %v; got %v", inputEnds, err)
		}
	}
}

type endless struct{}

func (endless) Read(p []byte) (int, error) { return len(p), nil }

func TestPipeFailure(t *testing.T) {
	ctx := testContext(t)
	quiet := target(t, func(c *net.TCPConn) { io.Copy(io.Discard, c) })
	host, client := connectPair(t, ctx)
	go host.Forward(ctx, "127.0.0.1:1", io.Discard)
	if err := client.Pipe(ctx, strings.NewReader("hello"), io.Discard, false); !errors.Is(err, errBrokeOff) {
		t.Errorf("target down: %v", err)
	}

	host, client = connectPair(t, ctx)
	hostCtx, stopHost := context.WithCancel(ctx)
	go host.Forward(hostCtx, target(t, func(c *net.TCPConn) { stopHost(); io.Copy(io.Discard, c) }), io.Discard)
	in, inW := io.Pipe()
	defer inW.Close()
	if err := client.Pipe(ctx, in, io.Discard, false); !errors.Is(err, ErrPeerLeft) {
		t.Errorf("host stopped: %v", err)
	}

	// Such as when standard input is a directory.
	host, client = connectPair(t, ctx)
	go host.Forward(ctx, quiet, io.Discard)
	if err := client.Pipe(ctx, iotest.ErrReader(errors.New("unreadable")), io.Discard, false); err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Errorf("input fails: %v", err)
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
