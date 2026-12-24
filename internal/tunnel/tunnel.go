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
	"time"

	"github.com/grunclepug/wormhole/internal/bridge"
	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transit"
	"github.com/hashicorp/yamux"
)

const dialTimeout = 10 * time.Second

// stallTimeout is how long the peer may leave us waiting to send on a
// connection it has already finished its own side of.
var stallTimeout = 2 * time.Minute

// ErrPeerLeft means the other side ended the tunnel.
var ErrPeerLeft = errors.New("the other side closed the tunnel")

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
}

func connect(ctx context.Context, sess *rendezvous.Session, role transit.Role, opts transit.Options,
	start func(io.ReadWriteCloser, *yamux.Config) (*yamux.Session, error)) (*Tunnel, error) {
	key, err := sess.DeriveKey(rendezvous.DefaultAppID+"/tunnel-key", 32)
	if err != nil {
		return nil, err
	}
	tr, err := transit.New(role, key, sess.Side(), opts)
	if err != nil {
		return nil, err
	}
	defer tr.Close()

	data, err := json.Marshal(hintsMessage{tr.Hints()})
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
	tr.AddPeerHints(peer.Transit)
	pipe, err := tr.Connect(ctx)
	if err != nil {
		return nil, err
	}

	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	// A busy slow line can hold up a keepalive for a while.
	cfg.ConnectionWriteTimeout = 30 * time.Second
	// This would cut off replies that take longer than it after a client has
	// finished its request. See stream for what we do instead.
	cfg.StreamCloseTimeout = 0
	mux, err := start(pipe, cfg)
	if err != nil {
		pipe.Close()
		return nil, err
	}
	t := &Tunnel{mux: mux}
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

// ended explains why the tunnel stopped working.
func ended(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return ErrPeerLeft
}

// Forward connects whatever the client opens to target, until ctx ends or the
// client leaves. The client can reach nothing but target.
func (t *Tunnel) Forward(ctx context.Context, target string, status io.Writer) error {
	defer t.Close()
	for {
		s, err := t.mux.AcceptStreamWithContext(ctx)
		if err != nil {
			return ended(ctx)
		}
		t.conns.Go(func() {
			dialer := net.Dialer{Timeout: dialTimeout}
			conn, err := dialer.DialContext(t.ctx, "tcp", target)
			if err != nil {
				s.Close()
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
	defer ln.Close()
	stop := context.AfterFunc(t.ctx, func() { ln.Close() })
	defer stop()
	stopCtx := context.AfterFunc(ctx, func() { ln.Close() })
	defer stopCtx()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() == nil && t.ctx.Err() == nil {
				return fmt.Errorf("accepting connections: %w", err)
			}
			return ended(ctx)
		}
		t.conns.Go(func() {
			s, err := t.mux.OpenStream()
			if err != nil {
				conn.Close()
				return
			}
			t.join(conn, s)
		})
	}
}

// Pipe opens one connection through the tunnel and joins it to in and out. It
// returns when the target has finished sending.
func (t *Tunnel) Pipe(ctx context.Context, in io.Reader, out io.Writer) error {
	defer t.Close()
	stop := context.AfterFunc(ctx, func() { t.mux.Close() })
	defer stop()

	s, err := t.mux.OpenStream()
	if err != nil {
		return ended(ctx)
	}
	// Nothing can interrupt a read from in, so this may outlive us.
	go func() {
		_, _ = io.Copy(s, in)
		s.Close()
	}()
	if _, err := io.Copy(out, s); err != nil {
		return err
	}
	return ctx.Err()
}

func (t *Tunnel) join(conn net.Conn, s *yamux.Stream) {
	stop := context.AfterFunc(t.ctx, func() { conn.Close() })
	defer stop()
	bridge.Join(conn, &stream{Stream: s})
}

// stream notices when the peer has lost interest in it. yamux can't tell us
// that the peer stopped reading, so an aborted download would block its sender
// for as long as the tunnel lasts. A peer that has finished sending must
// therefore keep reading.
type stream struct {
	*yamux.Stream
	peerDone atomic.Bool
}

func (s *stream) Read(p []byte) (int, error) {
	n, err := s.Stream.Read(p)
	if err != nil {
		s.peerDone.Store(true)
		s.extend()
	}
	return n, err
}

func (s *stream) Write(p []byte) (int, error) {
	if s.peerDone.Load() {
		s.extend()
	}
	return s.Stream.Write(p)
}

func (s *stream) extend() {
	_ = s.SetWriteDeadline(time.Now().Add(stallTimeout))
}
