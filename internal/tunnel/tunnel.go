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
	"syscall"
	"time"

	"github.com/grunclepug/wormhole/internal/bridge"
	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transit"
	"github.com/hashicorp/yamux"
)

const (
	dialTimeout = 10 * time.Second

	// maxStreams bounds the connections that the client can have open, and so
	// the memory and file descriptors they cost the host. More have to wait.
	// It must be more than the 256 that yamux lets wait, which count too.
	maxStreams = 512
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
	var peer hintsMessage
	if err := json.Unmarshal(data, &peer); err != nil {
		return nil, fmt.Errorf("the other side sent something unexpected: %w", err)
	}
	if peer.Error != nil {
		return nil, fmt.Errorf("the other side gave up: %q", *peer.Error)
	}
	tr.AddPeerHints(peer.Transit)
	pipe, err := tr.Connect(ctx)
	if err != nil {
		return nil, err
	}

	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	// A keepalive has to queue behind the data of every connection, which can
	// take minutes on a slow line.
	cfg.ConnectionWriteTimeout = 3 * time.Minute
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
	_ = t.mux.Close()
	t.cancel()
	t.conns.Wait()
}

// line remembers why reading from the connection failed.
type line struct {
	io.ReadWriteCloser
	err error
}

func (l *line) Read(p []byte) (int, error) {
	n, err := l.ReadWriteCloser.Read(p)
	if l.err == nil {
		l.err = err
	}
	return n, err
}

// ended closes the tunnel, which has stopped working, and explains why it did.
func (t *Tunnel) ended(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_ = t.mux.Close() // also waits for the last use of line
	switch err := t.line.err; {
	case err == io.EOF:
		return ErrPeerLeft
	case err == nil, errors.Is(err, net.ErrClosed): // yamux gave up first
		return errLost
	default:
		return fmt.Errorf("%w: %w", errLost, err)
	}
}

// closeOnCancel ends the tunnel, and whatever waits for it, when ctx ends.
func (t *Tunnel) closeOnCancel(ctx context.Context) (stop func() bool) {
	return context.AfterFunc(ctx, func() { _ = t.mux.Close() })
}

// Forward connects whatever the client opens to target, until ctx ends or the
// client leaves. The client can reach nothing but target.
func (t *Tunnel) Forward(ctx context.Context, target string, status io.Writer) error {
	defer t.Close()
	defer t.closeOnCancel(ctx)()
	for {
		// This includes streams that we have closed but the client hasn't.
		for t.mux.NumStreams() >= maxStreams && t.ctx.Err() == nil {
			time.Sleep(20 * time.Millisecond)
		}
		s, err := t.mux.AcceptStream()
		if err != nil {
			return t.ended(ctx)
		}
		t.conns.Go(func() {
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

// Listen passes connections to ln through the tunnel, until ctx ends or the
// host leaves. It closes ln.
func (t *Tunnel) Listen(ctx context.Context, ln net.Listener) error {
	defer t.Close()
	defer t.closeOnCancel(ctx)()
	defer ln.Close()
	defer context.AfterFunc(t.ctx, func() { ln.Close() })()

	for {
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
		t.conns.Go(func() {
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
// returns when the target has finished sending, whether or not in has ended.
func (t *Tunnel) Pipe(ctx context.Context, in io.Reader, out io.Writer) error {
	defer t.Close()
	defer t.closeOnCancel(ctx)()

	ys, err := t.mux.OpenStream()
	if err != nil {
		return t.ended(ctx)
	}
	s := &stream{Stream: ys}
	defer s.Close()
	// Nothing can interrupt a read from in, so this may outlive us.
	go func() {
		if _, err := io.Copy(s, in); err == nil {
			_ = s.CloseWrite()
		}
	}()
	_, err = io.Copy(out, s)
	switch {
	case errors.Is(err, errBrokeOff) && t.mux.IsClosed(), ctx.Err() != nil:
		return t.ended(ctx)
	default:
		return err
	}
}

func (t *Tunnel) join(conn net.Conn, s *yamux.Stream) {
	tcp := conn.(*net.TCPConn)
	defer context.AfterFunc(t.ctx, func() { bridge.Abort(tcp) })()
	bridge.Join(tcp, &stream{Stream: s})
}
