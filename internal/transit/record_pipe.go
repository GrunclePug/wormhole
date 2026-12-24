package transit

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/nacl/secretbox"
)

const (
	keySize   = 32
	nonceSize = 24

	maxRecord = 64 << 20 // what we accept
	chunkSize = 64 << 10 // what Write sends at a time
)

var (
	ErrRecordTooLarge   = errors.New("transit: record is too large")
	ErrBadNonce         = errors.New("transit: record is out of order")
	ErrDecryptionFailed = errors.New("transit: record is corrupt or forged")
)

// RecordPipe is an encrypted connection to the peer. Each record is sealed with
// NaCl secretbox under a key for its direction and a nonce that counts up, so
// records can't be forged, reordered, replayed, dropped from the middle, or
// reflected. It implements net.Conn on top of that.
//
// It can't tell a peer that hung up from someone cutting the connection, so
// callers must know how much to expect or carry their own end marker.
type RecordPipe struct {
	conn net.Conn

	sendMu    sync.Mutex
	sendKey   [keySize]byte
	sendNonce uint64

	recvMu    sync.Mutex
	recvKey   [keySize]byte
	recvNonce uint64
	unread    []byte // rest of a record that Read has started on
}

func newRecordPipe(conn net.Conn, sendKey, recvKey []byte) *RecordPipe {
	return &RecordPipe{conn: conn, sendKey: [keySize]byte(sendKey), recvKey: [keySize]byte(recvKey)}
}

func (rp *RecordPipe) Close() error                       { return rp.conn.Close() }
func (rp *RecordPipe) LocalAddr() net.Addr                { return rp.conn.LocalAddr() }
func (rp *RecordPipe) RemoteAddr() net.Addr               { return rp.conn.RemoteAddr() }
func (rp *RecordPipe) SetDeadline(t time.Time) error      { return rp.conn.SetDeadline(t) }
func (rp *RecordPipe) SetReadDeadline(t time.Time) error  { return rp.conn.SetReadDeadline(t) }
func (rp *RecordPipe) SetWriteDeadline(t time.Time) error { return rp.conn.SetWriteDeadline(t) }

func formatNonce(n uint64) (nonce [nonceSize]byte) {
	binary.BigEndian.PutUint64(nonce[nonceSize-8:], n)
	return nonce
}

// SendRecord encrypts and sends one record.
func (rp *RecordPipe) SendRecord(plaintext []byte) error {
	rp.sendMu.Lock()
	defer rp.sendMu.Unlock()

	nonce := formatNonce(rp.sendNonce)
	rp.sendNonce++

	const header = 4 + nonceSize
	buf := make([]byte, header, header+len(plaintext)+secretbox.Overhead)
	copy(buf[4:], nonce[:])
	buf = secretbox.Seal(buf, plaintext, &nonce, &rp.sendKey)
	binary.BigEndian.PutUint32(buf, uint32(len(buf)-4))
	if _, err := rp.conn.Write(buf); err != nil {
		return fmt.Errorf("sending record: %w", err)
	}
	return nil
}

// ReceiveRecord reads and decrypts the next record. It returns io.EOF if the
// connection ended between records.
func (rp *RecordPipe) ReceiveRecord() ([]byte, error) {
	rp.recvMu.Lock()
	defer rp.recvMu.Unlock()
	return rp.receiveLocked()
}

func (rp *RecordPipe) receiveLocked() ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(rp.conn, lenBuf[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(lenBuf[:])
	if length > maxRecord {
		return nil, ErrRecordTooLarge
	}
	if length < nonceSize+secretbox.Overhead {
		return nil, ErrDecryptionFailed
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(rp.conn, buf); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, fmt.Errorf("receiving record: %w", err)
	}

	// The nonce travels with the record, but only the next one will do.
	nonce := formatNonce(rp.recvNonce)
	if [nonceSize]byte(buf) != nonce {
		return nil, ErrBadNonce
	}
	plaintext, ok := secretbox.Open(nil, buf[nonceSize:], &nonce, &rp.recvKey)
	if !ok {
		return nil, ErrDecryptionFailed
	}
	rp.recvNonce++
	return plaintext, nil
}

// Read implements net.Conn.
func (rp *RecordPipe) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	rp.recvMu.Lock()
	defer rp.recvMu.Unlock()
	for len(rp.unread) == 0 {
		rec, err := rp.receiveLocked()
		if err != nil {
			return 0, err
		}
		rp.unread = rec
	}
	n := copy(p, rp.unread)
	rp.unread = rp.unread[n:]
	return n, nil
}

// Write implements net.Conn.
func (rp *RecordPipe) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		n := min(len(p), chunkSize)
		if err := rp.SendRecord(p[:n]); err != nil {
			return total - len(p), err
		}
		p = p[n:]
	}
	return total, nil
}

// SendFrom sends exactly size bytes of r. It fails if r has fewer, and ignores
// whatever r has beyond that.
func (rp *RecordPipe) SendFrom(r io.Reader, size int64, progress func(n int64)) error {
	buf := make([]byte, chunkSize)
	for sent := int64(0); sent < size; {
		n, err := io.ReadFull(r, buf[:min(int64(len(buf)), size-sent)])
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return fmt.Errorf("the source ended after %d of %d bytes", sent+int64(n), size)
			}
			return fmt.Errorf("reading the source: %w", err)
		}
		if err := rp.SendRecord(buf[:n]); err != nil {
			return err
		}
		sent += int64(n)
		progress(sent)
	}
	return nil
}

// ReceiveTo writes the next size bytes the peer sends to w. The peer must not
// send more than that in the same record.
func (rp *RecordPipe) ReceiveTo(w io.Writer, size int64, progress func(n int64)) error {
	for got := int64(0); got < size; {
		rec, err := rp.ReceiveRecord()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return fmt.Errorf("connection lost after %d of %d bytes: %w", got, size, err)
		}
		if int64(len(rec)) > size-got {
			return errors.New("the other side sent more than it offered")
		}
		if _, err := w.Write(rec); err != nil {
			return err
		}
		got += int64(len(rec))
		progress(got)
	}
	return nil
}
