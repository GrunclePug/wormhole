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

// maxPings is how many pings the peer may send in a minute. yamux sends two, but
// starts a goroutine for every one it gets, which may have to wait to answer.
const maxPings = 20

var errPings = errors.New("it sends too many pings")

// line is the connection beneath yamux. It watches what arrives for what yamux
// doesn't tell us or protect us from.
type line struct {
	io.ReadWriteCloser

	err     error // why reading failed
	goodbye bool  // the peer has said that it is leaving

	header [frameHeader]byte
	have   int    // bytes of header
	skip   uint32 // bytes until the next header
	pings  int
	since  time.Time // when we began to count pings
}

func (l *line) Read(p []byte) (int, error) {
	if l.goodbye {
		l.err = io.EOF // so that we close the connection, as the peer waits for
		return 0, io.EOF
	}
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
			if time.Since(l.since) > time.Minute {
				l.since, l.pings = time.Now(), 0
			}
			if l.pings++; l.pings > maxPings {
				return errPings
			}
		}
	}
	return nil
}
