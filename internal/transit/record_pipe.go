package transit

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/nacl/secretbox"
)

var (
	ErrRecordTooLarge   = errors.New("transit: record exceeds maximum allowed size")
	ErrBadNonce         = errors.New("transit: received out-of-order record nonce")
	ErrDecryptionFailed = errors.New("transit: record authentication or decryption failed")
)

// RecordPipe wraps a connected TCP net.Conn with encrypted record framing.
// It implements net.Conn, allowing it to be used as a full-duplex encrypted transport.
type RecordPipe struct {
	conn net.Conn

	sendKey    [32]byte
	receiveKey [32]byte

	sendNonce    uint64
	receiveNonce uint64

	sendMu sync.Mutex
	recvMu sync.Mutex

	readBuf []byte
}

// NewRecordPipe creates a RecordPipe with designated send and receive keys.
func NewRecordPipe(conn net.Conn, sendKey, receiveKey []byte) (*RecordPipe, error) {
	if len(sendKey) != 32 || len(receiveKey) != 32 {
		return nil, errors.New("transit: keys must be 32 bytes")
	}
	var sk, rk [32]byte
	copy(sk[:], sendKey)
	copy(rk[:], receiveKey)

	return &RecordPipe{
		conn:       conn,
		sendKey:    sk,
		receiveKey: rk,
	}, nil
}

// Close closes the underlying connection.
func (rp *RecordPipe) Close() error {
	return rp.conn.Close()
}

// LocalAddr returns the local network address.
func (rp *RecordPipe) LocalAddr() net.Addr {
	if rp.conn == nil {
		return nil
	}
	return rp.conn.LocalAddr()
}

// RemoteAddr returns the remote network address.
func (rp *RecordPipe) RemoteAddr() net.Addr {
	if rp.conn == nil {
		return nil
	}
	return rp.conn.RemoteAddr()
}

// SetDeadline sets read and write deadlines.
func (rp *RecordPipe) SetDeadline(t time.Time) error {
	return rp.conn.SetDeadline(t)
}

// SetReadDeadline sets read deadline.
func (rp *RecordPipe) SetReadDeadline(t time.Time) error {
	return rp.conn.SetReadDeadline(t)
}

// SetWriteDeadline sets write deadline.
func (rp *RecordPipe) SetWriteDeadline(t time.Time) error {
	return rp.conn.SetWriteDeadline(t)
}

// Describe returns a description of the connection endpoint.
func (rp *RecordPipe) Describe() string {
	if rp.conn == nil {
		return "unconnected"
	}
	return rp.conn.RemoteAddr().String()
}

func formatNonce(n uint64) [24]byte {
	var nonce [24]byte
	// 24-byte big endian integer: last 8 bytes store uint64
	binary.BigEndian.PutUint64(nonce[16:], n)
	return nonce
}

func parseNonce(b []byte) uint64 {
	return binary.BigEndian.Uint64(b[16:24])
}

// SendRecord encrypts and transmits a single record over the wire.
func (rp *RecordPipe) SendRecord(plaintext []byte) error {
	rp.sendMu.Lock()
	defer rp.sendMu.Unlock()

	nonce := formatNonce(rp.sendNonce)
	rp.sendNonce++

	// Encrypt using NaCl secretbox: nonce (24 bytes) + box
	box := secretbox.Seal(nil, plaintext, &nonce, &rp.sendKey)
	encrypted := append(nonce[:], box...)

	// Prefix 4-byte big-endian length
	length := uint32(len(encrypted))
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], length)

	if _, err := rp.conn.Write(lenBuf[:]); err != nil {
		return fmt.Errorf("writing record length: %w", err)
	}
	if _, err := rp.conn.Write(encrypted); err != nil {
		return fmt.Errorf("writing record body: %w", err)
	}

	return nil
}

// ReceiveRecord reads and decrypts the next sequential record.
func (rp *RecordPipe) ReceiveRecord() ([]byte, error) {
	rp.recvMu.Lock()
	defer rp.recvMu.Unlock()

	return rp.receiveRecordLocked()
}

func (rp *RecordPipe) receiveRecordLocked() ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(rp.conn, lenBuf[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(lenBuf[:])

	// Max record size 4GiB, but practically cap memory allocation per record to 64MB
	if length > 64*1024*1024 {
		return nil, ErrRecordTooLarge
	}
	if length < 24+secretbox.Overhead {
		return nil, ErrDecryptionFailed
	}

	buf := make([]byte, length)
	if _, err := io.ReadFull(rp.conn, buf); err != nil {
		return nil, fmt.Errorf("reading record body: %w", err)
	}

	nonceBytes := buf[:24]
	nonceVal := parseNonce(nonceBytes)
	if nonceVal != rp.receiveNonce {
		return nil, fmt.Errorf("%w: got %d, expected %d", ErrBadNonce, nonceVal, rp.receiveNonce)
	}
	rp.receiveNonce++

	var nonce [24]byte
	copy(nonce[:], nonceBytes)

	box := buf[24:]
	plaintext, ok := secretbox.Open(nil, box, &nonce, &rp.receiveKey)
	if !ok {
		return nil, ErrDecryptionFailed
	}

	return plaintext, nil
}

// Read implements io.Reader / net.Conn reading from sequential decrypted records.
func (rp *RecordPipe) Read(p []byte) (int, error) {
	rp.recvMu.Lock()
	defer rp.recvMu.Unlock()

	if len(rp.readBuf) > 0 {
		n := copy(p, rp.readBuf)
		rp.readBuf = rp.readBuf[n:]
		return n, nil
	}

	rec, err := rp.receiveRecordLocked()
	if err != nil {
		return 0, err
	}

	n := copy(p, rec)
	if n < len(rec) {
		rp.readBuf = rec[n:]
	}
	return n, nil
}

// Write implements io.Writer / net.Conn writing plaintext chunks as encrypted records.
func (rp *RecordPipe) Write(p []byte) (int, error) {
	total := len(p)
	const chunkSize = 64 * 1024
	for len(p) > 0 {
		chunk := p
		if len(chunk) > chunkSize {
			chunk = chunk[:chunkSize]
		}
		if err := rp.SendRecord(chunk); err != nil {
			return total - len(p), err
		}
		p = p[len(chunk):]
	}
	return total, nil
}

// StreamFrom streams data from an io.Reader into sequential records,
// computing and returning the SHA-256 digest of the transmitted plaintext.
func (rp *RecordPipe) StreamFrom(r io.Reader, chunkSize int, onProgress func(sent int64)) ([]byte, error) {
	if chunkSize <= 0 {
		chunkSize = 64 * 1024 // 64 KiB default chunk size
	}
	buf := make([]byte, chunkSize)
	hasher := sha256.New()
	var totalSent int64

	for {
		n, err := r.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			hasher.Write(chunk)
			if err := rp.SendRecord(chunk); err != nil {
				return nil, fmt.Errorf("sending record: %w", err)
			}
			totalSent += int64(n)
			if onProgress != nil {
				onProgress(totalSent)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("reading source stream: %w", err)
		}
	}

	return hasher.Sum(nil), nil
}

// StreamTo reads sequential records until expectedBytes have been written to w,
// computing and returning the SHA-256 digest of the received data.
func (rp *RecordPipe) StreamTo(w io.Writer, expectedBytes int64, onProgress func(received int64)) ([]byte, error) {
	hasher := sha256.New()
	var totalReceived int64

	if expectedBytes == 0 {
		return hasher.Sum(nil), nil
	}

	for totalReceived < expectedBytes {
		rec, err := rp.ReceiveRecord()
		if err != nil {
			return nil, fmt.Errorf("receiving record at byte %d/%d: %w", totalReceived, expectedBytes, err)
		}
		if int64(len(rec))+totalReceived > expectedBytes {
			// Trim to expected length if peer sent oversized final record
			rec = rec[:expectedBytes-totalReceived]
		}
		if _, err := w.Write(rec); err != nil {
			return nil, fmt.Errorf("writing received chunk: %w", err)
		}
		hasher.Write(rec)
		totalReceived += int64(len(rec))
		if onProgress != nil {
			onProgress(totalReceived)
		}
	}

	return hasher.Sum(nil), nil
}
