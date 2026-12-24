// Package bridge joins two network connections.
package bridge

import (
	"io"
	"net"
	"sync"
	"time"
)

// Conn is a connection that can finish sending and still receive.
type Conn interface {
	net.Conn
	CloseWrite() error
}

// Join copies data both ways between a and b until both directions are done,
// then closes both. When one side finishes sending, Join passes that on, so the
// other side can still send the rest of its reply. When one side breaks, the
// other is cut off too, in a way that doesn't look like a normal end.
func Join(a, b Conn) {
	defer a.Close()
	defer b.Close()

	var wg sync.WaitGroup
	wg.Go(func() { oneWay(a, b) })
	wg.Go(func() { oneWay(b, a) })
	wg.Wait()
}

func oneWay(dst, src Conn) {
	_, err := io.Copy(dst, src)
	if err == nil {
		err = dst.CloseWrite()
	}
	if err != nil {
		Abort(dst)
		Abort(src)
	}
}

// Abort closes c in a way that tells the other side that something broke.
func Abort(c Conn) {
	if tcp, ok := c.(interface{ SetLinger(sec int) error }); ok {
		_ = tcp.SetLinger(0) // makes Close send a reset
	}
	// Closing a yamux stream doesn't interrupt a Read on it. A deadline does.
	_ = c.SetDeadline(time.Unix(1, 0))
	_ = c.Close()
}
