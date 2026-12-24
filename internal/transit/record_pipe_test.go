package transit

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
)

// recorder is a connection that reads from in and keeps what is written.
type recorder struct {
	net.Conn
	in  io.Reader
	out bytes.Buffer
}

func (r *recorder) Read(p []byte) (int, error)  { return r.in.Read(p) }
func (r *recorder) Write(p []byte) (int, error) { return r.out.Write(p) }

var (
	keyA = bytes.Repeat([]byte{1}, keySize)
	keyB = bytes.Repeat([]byte{2}, keySize)
)

// sealed returns the wire form of each record, as sent under keyA.
func sealed(t *testing.T, records ...string) [][]byte {
	t.Helper()
	rec := &recorder{}
	p := newRecordPipe(rec, keyA, keyB)
	var out [][]byte
	for _, r := range records {
		rec.out.Reset()
		if err := p.SendRecord([]byte(r)); err != nil {
			t.Fatal(err)
		}
		out = append(out, bytes.Clone(rec.out.Bytes()))
	}
	return out
}

func reader(recvKey []byte, wire ...[]byte) *RecordPipe {
	return newRecordPipe(&recorder{in: bytes.NewReader(bytes.Join(wire, nil))}, keyB, recvKey)
}

func TestRecordsInOrder(t *testing.T) {
	want := []string{"first", "", "third"}
	p := reader(keyA, sealed(t, want...)...)
	for _, w := range want {
		if got, err := p.ReceiveRecord(); err != nil || string(got) != w {
			t.Fatalf("got %q, %v, want %q", got, err, w)
		}
	}
	if _, err := p.ReceiveRecord(); err != io.EOF {
		t.Fatalf("at the end: %v, want io.EOF", err)
	}
}

func TestRecordTampering(t *testing.T) {
	r := sealed(t, "one", "two", "three")
	flip := func(b []byte, i int) []byte {
		b = bytes.Clone(b)
		b[i] ^= 1
		return b
	}
	tests := []struct {
		name string
		p    *RecordPipe
		want error
	}{
		{"replayed", reader(keyA, r[0], r[0]), ErrBadNonce},
		{"reordered", reader(keyA, r[0], r[2]), ErrBadNonce},
		{"first dropped", reader(keyA, nil, r[1]), ErrBadNonce},
		// Only the low 8 bytes of the nonce used to be checked.
		{"high nonce byte changed", reader(keyA, r[0], flip(r[1], 4)), ErrBadNonce},
		{"ciphertext changed", reader(keyA, r[0], flip(r[1], len(r[1])-1)), ErrDecryptionFailed},
		{"reflected", reader(keyB, nil, r[0]), ErrDecryptionFailed},
		{"cut short", reader(keyA, r[0], r[1][:20]), io.ErrUnexpectedEOF},
		{"tiny length", reader(keyA, r[0], []byte{0, 0, 0, 1, 0}), ErrDecryptionFailed},
		{"huge length", reader(keyA, r[0], binary.BigEndian.AppendUint32(nil, 1<<31)), ErrRecordTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var err error
			for err == nil {
				_, err = tt.p.ReceiveRecord()
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func pipes() (a, b *RecordPipe) {
	ca, cb := net.Pipe()
	return newRecordPipe(ca, keyA, keyB), newRecordPipe(cb, keyB, keyA)
}

func TestReadWrite(t *testing.T) {
	a, b := pipes()
	want := bytes.Repeat([]byte("0123456789"), 50_000)
	go func() {
		a.SendRecord(nil) // an empty record is not the end of the stream
		a.Write(want)
		a.Close()
	}()
	if got, err := io.ReadAll(b); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("got %d bytes, %v", len(got), err)
	}
}

func ignore(int64) {}

func TestSendFromReceiveTo(t *testing.T) {
	data := strings.Repeat("x", 3*chunkSize+17)
	for _, size := range []int{0, 1, chunkSize, len(data)} {
		a, b := pipes()
		errc := make(chan error, 1)
		go func() { errc <- a.SendFrom(strings.NewReader(data), int64(size), ignore) }()
		var got bytes.Buffer
		if err := b.ReceiveTo(&got, int64(size), ignore); err != nil || got.String() != data[:size] {
			t.Fatalf("size %d: got %d bytes, %v", size, got.Len(), err)
		}
		if err := <-errc; err != nil {
			t.Fatalf("size %d: SendFrom: %v", size, err)
		}
	}
}

// TestSendFromShrunkSource: if the source turned out shorter than promised, the
// sender used to wait for a confirmation, and the receiver for the rest.
func TestSendFromShrunkSource(t *testing.T) {
	a, b := pipes()
	go io.Copy(io.Discard, b)
	if err := a.SendFrom(strings.NewReader("short"), 100, ignore); err == nil {
		t.Fatal("SendFrom succeeded")
	}
}

func TestReceiveToFailures(t *testing.T) {
	t.Run("more than offered", func(t *testing.T) {
		a, b := pipes()
		go a.SendRecord([]byte("too long"))
		var got bytes.Buffer
		if err := b.ReceiveTo(&got, 3, ignore); err == nil || got.Len() != 0 {
			t.Fatalf("wrote %q, %v", got.String(), err)
		}
	})
	t.Run("cut off between records", func(t *testing.T) {
		a, b := pipes()
		go func() { a.SendRecord([]byte("half")); a.Close() }()
		if err := b.ReceiveTo(io.Discard, 8, ignore); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("got %v", err)
		}
	})
}
