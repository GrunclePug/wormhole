// Package bridge joins two network connections.
package bridge

import (
	"io"
	"net"
	"sync"
	"time"
)

// Join copies data both ways between a and b until both directions are done,
// then closes both. When one side finishes sending, Join passes that on as a
// half-close, so the other side can still send the rest of its reply.
func Join(a, b net.Conn) {
	defer a.Close()
	defer b.Close()

	var wg sync.WaitGroup
	wg.Go(func() { oneWay(a, b) })
	wg.Go(func() { oneWay(b, a) })
	wg.Wait()
}

func oneWay(dst, src net.Conn) {
	if _, err := io.Copy(dst, src); err != nil {
		// One of them is broken, so the other direction is pointless too.
		abort(dst)
		abort(src)
		return
	}
	closeWrite(dst)
}

func abort(c net.Conn) {
	// Closing a yamux stream doesn't interrupt a Read on it. A deadline does.
	_ = c.SetDeadline(time.Unix(1, 0))
	_ = c.Close()
}

func closeWrite(c net.Conn) {
	if hc, ok := c.(interface{ CloseWrite() error }); ok {
		_ = hc.CloseWrite()
		return
	}
	// Closing a yamux stream only ends our side of it.
	_ = c.Close()
}
