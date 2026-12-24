// Package tunnel carries TCP connections over a wormhole. One side, the host,
// connects them to a target it chose. The other side, the client, opens them.
package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/grunclepug/wormhole/internal/bridge"
	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transit"
	"github.com/hashicorp/yamux"
)

const (
	dialTimeout = 10 * time.Second

	// maxConns bounds the connections that the client can have open, and so the
	// memory and file descriptors they cost the host. More have to wait. It
	// must be more than the 256 streams that yamux lets wait, which count too.
	maxConns = 512
)

var (
	// ErrPeerLeft means the other side ended the tunnel.
	ErrPeerLeft = errors.New("the other side closed the tunnel")

	errLost     = errors.New("the connection to the other side was lost")
	errBrokeOff = errors.New("the connection broke off: the other side lost it or could not reach its port")
)

// Address completes the address of a port. Without a host, that is this
// machine only, never all of its interfaces.
func Address(s string) (string, error) {
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		if _, numErr := strconv.Atoi(s); numErr != nil {
			return "", fmt.Errorf("%q is neither a port nor <host>:<port>", s)
		}
		host, port = "", s
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return "", fmt.Errorf("%q: the port must be a number up to 65535", s)
	}
	if host == "" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), nil
}

// IsLoopback tells whether only this machine can reach addr.
func IsLoopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}

// Tunnel is an open connection to the other side.
type Tunnel struct {
	mux    *yamux.Session
	line   *line
	ctx    context.Context // done once the connection is gone
	cancel context.CancelFunc
	conns  sync.WaitGroup
	open   atomic.Int32 // connections that Forward or Listen handles
}

// Host connects to the client. Follow it with Forward.
func Host(ctx context.Context, sess *rendezvous.Session, opts transit.Options) (*Tunnel, error) {
	return connect(ctx, sess, transit.RoleSender, opts, yamux.Server)
}

// Join connects to the host. Follow it with Listen or Pipe.
func Join(ctx context.Context, sess *rendezvous.Session, opts transit.Options) (*Tunnel, error) {
	return connect(ctx, sess, transit.RoleReceiver, opts, yamux.Client)
}

type hintsMessage struct {
	Transit transit.Hints `json:"transit"`
	Error   *string       `json:"error,omitempty"` // instead, if the peer gave up
}

func parse(data []byte) (m hintsMessage, err error) {
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("the other side sent something unexpected: %w", err)
	}
	if m.Error != nil {
		return m, fmt.Errorf("the other side gave up: %.200q", *m.Error)
	}
	return m, nil
}

func connect(ctx context.Context, sess *rendezvous.Session, role transit.Role, opts transit.Options,
	start func(io.ReadWriteCloser, *yamux.Config) (*yamux.Session, error)) (*Tunnel, error) {
	key, err := sess.DeriveKey(rendezvous.DefaultAppID+"/tunnel-key", 32)
	if err != nil {
		return nil, err
	}
	tr, err := transit.New(role, key, opts)
	if err != nil {
		return nil, err
	}
	defer tr.Close()

	data, err := json.Marshal(hintsMessage{Transit: tr.Hints()})
	if err != nil {
		return nil, err
	}
	if err := sess.SendAppMessage(ctx, data); err != nil {
		return nil, err
	}
	if data, err = sess.ReceiveAppMessage(ctx); err != nil {
		return nil, err
	}
	peer, err := parse(data)
	if err != nil {
		return nil, err
	}
	tr.AddPeerHints(peer.Transit)
	watched, stop := sess.Watch(ctx, func(data []byte) error {
		_, err := parse(data)
		return err
	})
	pipe, err := tr.Connect(watched)
	stop()
	if err != nil {
		return nil, err
	}

	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	// A keepalive has to queue behind the data of every connection, which can
	// take minutes on a slow line.
	cfg.ConnectionWriteTimeout = 3 * time.Minute
	// A connection may have to wait for others to finish, and a reader may take
	// a break. These would end the whole tunnel, or throw data away.
	cfg.StreamOpenTimeout = 0
	cfg.StreamCloseTimeout = 0
	l := &line{ReadWriteCloser: pipe}
	mux, err := start(l, cfg)
	if err != nil {
		pipe.Close()
		return nil, err
	}
	t := &Tunnel{mux: mux, line: l}
	t.ctx, t.cancel = context.WithCancel(context.Background())
	go func() {
		<-mux.CloseChan()
		t.cancel()
	}()
	return t, nil
}

// Close ends the tunnel and every connection in it.
func (t *Tunnel) Close() {
	t.hangUp()
	t.cancel()
	t.conns.Wait()
}

// hangUp says goodbye and gives the other side a second to close the
// connection. If we closed it first, whatever is still on its way to us would
// turn that into a failure, and the goodbye might get lost.
func (t *Tunnel) hangUp() {
	go t.mux.GoAway()
	select {
	case <-t.mux.CloseChan():
	case <-time.After(time.Second):
	}
	_ = t.mux.Close()
}

// ended closes the tunnel, which has stopped working, and explains why it did.
func (t *Tunnel) ended(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_ = t.mux.Close() // also waits for the last use of line
	switch err := t.line.err; {
	case err == io.EOF && t.line.goodbye:
		return ErrPeerLeft
	case err == nil, err == io.EOF, errors.Is(err, net.ErrClosed):
		return errLost
	default:
		return fmt.Errorf("%w: %w", errLost, err)
	}
}

// closeOnCancel ends the tunnel, and whatever waits for it, when ctx ends.
func (t *Tunnel) closeOnCancel(ctx context.Context) (stop func() bool) {
	return context.AfterFunc(ctx, t.hangUp)
}

// Forward connects whatever the client opens to target, until ctx ends or the
// client leaves. The client can reach nothing but target.
func (t *Tunnel) Forward(ctx context.Context, target string, status io.Writer) error {
	defer t.Close()
	defer t.closeOnCancel(ctx)()
	for {
		t.awaitRoom()
		s, err := t.mux.AcceptStream()
		if err != nil {
			return t.ended(ctx)
		}
		t.open.Add(1)
		t.conns.Go(func() {
			defer t.open.Add(-1)
			dialer := net.Dialer{Timeout: dialTimeout}
			conn, err := dialer.DialContext(t.ctx, "tcp", target)
			if err != nil {
				_ = s.Close() // without an end, so the client sees a failure
				if t.ctx.Err() == nil {
					fmt.Fprintf(status, "The other side tried to connect: %v\n", err)
				}
				return
			}
			t.join(conn, s)
		})
	}
}

// awaitRoom waits until there are fewer than maxConns connections. A stream can
// outlive its connection, if the client doesn't close it, and the other way
// around, if the client resets it.
func (t *Tunnel) awaitRoom() {
	for (t.mux.NumStreams() >= maxConns || t.open.Load() >= maxConns) && t.ctx.Err() == nil {
		time.Sleep(20 * time.Millisecond)
	}
}

// Listen passes connections to ln through the tunnel, until ctx ends or the
// host leaves. It closes ln.
func (t *Tunnel) Listen(ctx context.Context, ln net.Listener) error {
	defer t.Close()
	defer t.closeOnCancel(ctx)()
	defer ln.Close()
	defer context.AfterFunc(t.ctx, func() { ln.Close() })()

	for {
		t.awaitRoom()
		conn, err := ln.Accept()
		switch {
		case err == nil:
		case t.ctx.Err() != nil:
			return t.ended(ctx)
		case errors.Is(err, syscall.EMFILE), errors.Is(err, syscall.ENFILE):
			time.Sleep(100 * time.Millisecond) // it will pass
			continue
		default:
			return fmt.Errorf("accepting connections: %w", err)
		}
		t.open.Add(1)
		t.conns.Go(func() {
			defer t.open.Add(-1)
			s, err := t.mux.OpenStream()
			if err != nil {
				bridge.Abort(conn.(*net.TCPConn))
				return
			}
			t.join(conn, s)
		})
	}
}

// Pipe opens one connection through the tunnel and joins it to in and out. It
// returns when both directions are done. The target may finish first and still
// read, so when it does, Pipe closes out, if it can, and goes on with in. But
// if in is a user, who can't know that, it returns.
func (t *Tunnel) Pipe(ctx context.Context, in io.Reader, out io.Writer, isUser bool) error {
	defer t.Close()
	defer t.closeOnCancel(ctx)()

	ys, err := t.mux.OpenStream()
	if err != nil {
		return t.ended(ctx)
	}
	s := newStream(ys, func() {})
	defer s.Close()
	// Nothing can interrupt a read from in, so this may outlive us.
	sent := make(chan error, 1)
	go func() {
		_, err := io.Copy(s, in)
		if err == nil {
			err = s.CloseWrite()
		}
		sent <- err
		if err != nil {
			_ = s.Close() // the other side then does the same
		}
	}()

	if _, err = io.Copy(out, s); err == nil && !isUser {
		if c, ok := out.(io.Closer); ok {
			_ = c.Close()
		}
		select {
		case err = <-sent:
		case <-t.ctx.Done():
			err = errBrokeOff
		}
		if err == nil {
			// The host closes the stream when the target has everything.
			select {
			case <-s.closed:
				return nil
			case <-t.ctx.Done():
				err = errBrokeOff
			}
		}
	}
	switch {
	case ctx.Err() != nil, err == errBrokeOff && t.mux.IsClosed():
		return t.ended(ctx)
	case err == errBrokeOff:
		select {
		case why := <-sent:
			if why != nil && why != errBrokeOff {
				return why // reading in failed
			}
		default:
		}
	}
	return err
}

func (t *Tunnel) join(conn net.Conn, s *yamux.Stream) {
	tcp := conn.(*net.TCPConn)
	defer context.AfterFunc(t.ctx, func() { bridge.Abort(tcp) })()
	bridge.Join(tcp, newStream(s, func() { bridge.Abort(tcp) }))
}
