package relay

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"
)

type TransitServer struct {
	mu      sync.Mutex
	pending map[string]net.Conn
}

func NewTransitServer() *TransitServer {
	return &TransitServer{
		pending: make(map[string]net.Conn),
	}
}

func (ts *TransitServer) ListenAndServe(ctx context.Context, addr string) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("transit listen on %s: %w", addr, err)
	}
	defer ln.Close()

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			default:
				return err
			}
		}

		go ts.handleConn(ctx, conn)
	}
}

func (ts *TransitServer) handleConn(ctx context.Context, conn net.Conn) {
	_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	reader := bufio.NewReader(conn)
	line, err := reader.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return
	}

	line = strings.TrimSpace(line)
	const prefix = "please refer to me as "
	if !strings.HasPrefix(line, prefix) {
		_ = conn.Close()
		return
	}

	token := strings.TrimPrefix(line, prefix)
	if token == "" {
		_ = conn.Close()
		return
	}

	ts.mu.Lock()
	partner, ok := ts.pending[token]
	if !ok {
		// First peer
		ts.pending[token] = conn
		ts.mu.Unlock()

		// Acknowledge registration
		_, _ = conn.Write([]byte("ok\n"))
		return
	}

	// Second peer arrived! Remove pending
	delete(ts.pending, token)
	ts.mu.Unlock()

	// Acknowledge second peer
	_, _ = conn.Write([]byte("ok\n"))

	// Reset deadlines for streaming
	_ = conn.SetDeadline(time.Time{})
	_ = partner.SetDeadline(time.Time{})

	// Bridge connections bidirectionally
	bridge(conn, partner)
}

func bridge(c1, c2 net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)

	pipe := func(dst, src net.Conn) {
		defer wg.Done()
		defer dst.Close()
		defer src.Close()
		_, _ = io.Copy(dst, src)
	}

	go pipe(c1, c2)
	go pipe(c2, c1)

	wg.Wait()
}
