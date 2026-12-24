package tunnel

import (
	"encoding/binary"
	"errors"
	"io"
	"time"
)

// yamux frames start with a header: a version byte, the type of frame, two
// bytes of flags, four of stream ID and four of length.
const (
	frameHeader = 12
	frameData   = 0 // followed by as many bytes as length says
	framePing   = 2
	frameGoAway = 3
)

// yamux pings every 30 seconds, and starts a goroutine for every ping it gets.
// That goroutine may have to wait to send the answer.
const (
	pingInterval = 5 * time.Second
	extraPings   = 10
)

var errPings = errors.New("it sends too many pings")

// line is the connection beneath yamux. It watches what arrives for what yamux
// doesn't tell us or protect us from.
type line struct {
	io.ReadWriteCloser

	err     error // why reading failed
	goodbye bool  // the peer has said that it is about to leave

	header [frameHeader]byte
	have   int    // bytes of header
	skip   uint32 // bytes until the next header
	pings  int
	since  time.Time // of the first ping
}

func (l *line) Read(p []byte) (int, error) {
	n, err := l.ReadWriteCloser.Read(p)
	if floodErr := l.scan(p[:n]); floodErr != nil {
		n, err = 0, floodErr
	}
	if l.err == nil {
		l.err = err
	}
	return n, err
}

func (l *line) scan(p []byte) error {
	for len(p) > 0 {
		if l.skip > 0 {
			n := min(uint64(l.skip), uint64(len(p)))
			l.skip -= uint32(n)
			p = p[n:]
			continue
		}
		n := copy(l.header[l.have:], p)
		l.have += n
		p = p[n:]
		if l.have < frameHeader {
			return nil
		}
		l.have = 0
		switch l.header[1] {
		case frameData:
			l.skip = binary.BigEndian.Uint32(l.header[8:])
		case frameGoAway:
			l.goodbye = true
		case framePing:
			if l.pings == 0 {
				l.since = time.Now()
			}
			l.pings++
			if l.pings > extraPings+int(time.Since(l.since)/pingInterval) {
				return errPings
			}
		}
	}
	return nil
}
