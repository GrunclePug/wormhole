package tunnel

import (
	"encoding/binary"
	"io"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
)

const maxChunk = 32 << 10

// stream is one connection in the tunnel. To yamux, a connection that is
// finished and one that broke off look the same. So the data on a stream is cut
// into chunks, each after its length in two bytes, and an empty chunk marks the
// end. A stream that closes without one broke off.
//
// The sender of the end leaves the stream open, to receive the rest of the
// reply. If it closes the stream instead, it has lost interest in that. Once both
// ends are there and everything has been passed on, one more byte says so.
//
// One goroutine may read while another writes.
type stream struct {
	*yamux.Stream

	left    int // of the current chunk
	readErr error
	buf     []byte

	finished  atomic.Bool // we have sent our end
	broken    atomic.Bool
	abandoned func()        // called if the peer closes the stream before our end
	closed    chan struct{} // closed once the peer has closed the stream after its end
	delivered bool          // set before that: the peer has passed on everything
}

func newStream(s *yamux.Stream, abandoned func()) *stream {
	return &stream{Stream: s, abandoned: abandoned, closed: make(chan struct{})}
}

// Read returns io.EOF after the end, and errBrokeOff if there is none.
func (s *stream) Read(p []byte) (int, error) {
	if s.left == 0 && s.readErr == nil {
		s.readErr = s.nextChunk()
	}
	if s.readErr != nil {
		return 0, s.readErr
	}
	n, err := s.Stream.Read(p[:min(len(p), s.left)])
	s.left -= n
	if err != nil {
		s.readErr = errBrokeOff
	}
	return n, s.readErr
}

func (s *stream) nextChunk() error {
	var header [2]byte
	if _, err := io.ReadFull(s.Stream, header[:]); err != nil {
		return errBrokeOff
	}
	s.left = int(binary.BigEndian.Uint16(header[:]))
	if s.left > 0 {
		return nil
	}
	// The peer sends nothing more, but closes the stream when it has our reply
	// or doesn't want the rest of it. yamux wouldn't stop us from sending that.
	go func() {
		n, _ := s.Stream.Read(header[:1])
		s.delivered = n > 0
		_ = s.SetWriteDeadline(time.Unix(1, 0))
		if !s.finished.Load() {
			s.abandoned()
		}
		close(s.closed)
	}()
	return io.EOF
}

// Write returns errBrokeOff if the peer has closed the stream.
func (s *stream) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(len(p), maxChunk)
		s.buf = binary.BigEndian.AppendUint16(s.buf[:0], uint16(n))
		s.buf = append(s.buf, p[:n]...)
		if _, err := s.Stream.Write(s.buf); err != nil {
			return written, errBrokeOff
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

// CloseWrite marks the end of what we send.
func (s *stream) CloseWrite() error {
	s.finished.Store(true)
	if _, err := s.Stream.Write([]byte{0, 0}); err != nil {
		return errBrokeOff
	}
	return nil
}

// SetLinger is what bridge.Abort calls before Close if the connection broke.
func (s *stream) SetLinger(int) error {
	s.broken.Store(true)
	return nil
}

// Close closes the stream, and says first if both directions went well.
func (s *stream) Close() error {
	if !s.broken.Load() && s.finished.Load() && s.readErr == io.EOF {
		_, _ = s.Stream.Write([]byte{0})
	}
	return s.Stream.Close()
}
