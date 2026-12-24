package relay

import (
	"net"
	"net/netip"
	"sync"
)

const (
	maxGuests = 4096
	maxEach   = 256 // from one address
)

// guestListener accepts a limited number of connections, in all and from each
// address, so that no client can keep the others out. It closes the rest.
type guestListener struct {
	net.Listener
	max, maxEach int

	mu   sync.Mutex
	all  int
	each map[netip.Prefix]int
}

func limitGuests(ln net.Listener) *guestListener {
	return &guestListener{Listener: ln, max: maxGuests, maxEach: maxEach, each: make(map[netip.Prefix]int)}
}

// guestConn leaves when it is closed.
type guestConn struct {
	*net.TCPConn
	leave func()
}

func (c *guestConn) Close() error {
	c.leave()
	return c.TCPConn.Close()
}

func (l *guestListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		from := origin(conn.RemoteAddr())
		if l.enter(from) {
			return &guestConn{conn.(*net.TCPConn), sync.OnceFunc(func() { l.leave(from) })}, nil
		}
		conn.Close()
	}
}

func (l *guestListener) enter(from netip.Prefix) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	// Everyone who comes through a proxy on this machine has its address.
	if l.all >= l.max || l.each[from] >= l.maxEach && !from.Addr().IsLoopback() {
		return false
	}
	l.all++
	l.each[from]++
	return true
}

func (l *guestListener) leave(from netip.Prefix) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all--
	if l.each[from]--; l.each[from] == 0 {
		delete(l.each, from)
	}
}

// origin returns the address, or for IPv6, the network that a single customer
// gets.
func origin(a net.Addr) netip.Prefix {
	addr := a.(*net.TCPAddr).AddrPort().Addr().Unmap().WithZone("")
	bits := addr.BitLen()
	if addr.Is6() && !addr.IsLoopback() {
		bits = 64
	}
	p, _ := addr.Prefix(bits) // fails only for impossible sizes
	return p
}
