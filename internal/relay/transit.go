package relay

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/grunclepug/wormhole/internal/bridge"
)

const (
	handshakeTimeout = 30 * time.Second
	partnerTimeout   = 5 * time.Minute
	maxHandshake     = 256
)

// Clients open with this line. Two with the same token and different sides are
// joined; a client that reconnects must not be joined to itself.
var handshakeRE = regexp.MustCompile(`^please relay ([0-9a-fA-F]{64})(?: for side ([0-9a-fA-F]{16}))?$`)

type transitServer struct {
	mu      sync.Mutex
	waiting map[string][]*waiter // by token
}

// waiter is a connection whose partner has not arrived yet.
type waiter struct {
	conn    *net.TCPConn
	side    string
	partner *net.TCPConn // guarded by transitServer.mu
}

func newTransitServer() *transitServer {
	return &transitServer{waiting: make(map[string][]*waiter)}
}

func (s *transitServer) serve(ctx context.Context, ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			// Such as when we are out of file descriptors, which will pass.
			slog.Warn("transit relay", "error", err)
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
			}
			continue
		}
		go func() {
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			s.handle(conn.(*net.TCPConn))
		}()
	}
}

func (s *transitServer) handle(conn *net.TCPConn) {
	conn.SetDeadline(time.Now().Add(handshakeTimeout))
	line, err := readLine(conn)
	if err != nil {
		conn.Close()
		return
	}
	m := handshakeRE.FindStringSubmatch(line)
	if m == nil {
		io.WriteString(conn, "bad handshake\n")
		conn.Close()
		return
	}
	token, side := m[1], m[2]

	s.mu.Lock()
	if i := slices.IndexFunc(s.waiting[token], func(w *waiter) bool {
		return w.side == "" || side == "" || w.side != side
	}); i >= 0 {
		// Hand over to the goroutine of the one who waited, and wake it.
		w := s.waiting[token][i]
		w.partner = conn
		s.remove(token, w)
		w.conn.SetReadDeadline(time.Now())
		s.mu.Unlock()
		return
	}
	w := &waiter{conn: conn, side: side}
	s.waiting[token] = append(s.waiting[token], w)
	// Set this before anyone can find w, or it could undo their wake-up.
	conn.SetDeadline(time.Now().Add(partnerTimeout))
	s.mu.Unlock()

	// A client must stay silent until it gets its "ok". So this read ends
	// because the partner arrived, or because the client left or misbehaved.
	n, _ := conn.Read(make([]byte, 1))

	s.mu.Lock()
	partner := w.partner
	s.remove(token, w)
	s.mu.Unlock()

	if n > 0 {
		io.WriteString(conn, "impatient\n")
	}
	if n > 0 || partner == nil {
		conn.Close()
		if partner != nil {
			partner.Close()
		}
		return
	}

	for _, c := range []*net.TCPConn{conn, partner} {
		c.SetDeadline(time.Now().Add(handshakeTimeout))
		if _, err := io.WriteString(c, "ok\n"); err != nil {
			conn.Close()
			partner.Close()
			return
		}
		c.SetDeadline(time.Time{})
	}
	bridge.Join(conn, partner)
}

// remove forgets w. The caller holds s.mu.
func (s *transitServer) remove(token string, w *waiter) {
	left := slices.DeleteFunc(s.waiting[token], func(o *waiter) bool { return o == w })
	if len(left) == 0 {
		delete(s.waiting, token)
		return
	}
	s.waiting[token] = left
}

// readLine reads up to a newline and not a byte further, because what follows
// belongs to the peer.
func readLine(r io.Reader) (string, error) {
	var line []byte
	b := make([]byte, 1)
	for len(line) < maxHandshake {
		if _, err := io.ReadFull(r, b); err != nil {
			return "", err
		}
		if b[0] == '\n' {
			return string(line), nil
		}
		line = append(line, b[0])
	}
	return "", errors.New("handshake line too long")
}
