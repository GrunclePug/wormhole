package relay_test

import (
	"bytes"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/wormhole/internal/relay/relaytest"
)

const (
	sideA = "aaaaaaaaaaaaaaaa"
	sideB = "bbbbbbbbbbbbbbbb"
)

var token = strings.Repeat("0123456789abcdef", 4)

func dial(t *testing.T, addr, hello string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(addr, "tcp:"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, hello); err != nil {
		t.Fatal(err)
	}
	return conn
}

func expect(t *testing.T, conn net.Conn, want string) {
	t.Helper()
	got := make([]byte, len(want))
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != want {
		t.Fatalf("read %q (%v), want %q", got, err, want)
	}
}

func expectSilence(t *testing.T, conn net.Conn) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	defer conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := conn.Read(make([]byte, 1)); n > 0 || err == io.EOF {
		t.Fatalf("read %d bytes (%v), want the relay to stay silent", n, err)
	}
}

func hello(side string) string {
	return "please relay " + token + " for side " + side + "\n"
}

// TestTransitPairsUpstreamHandshake uses the handshake that real clients send.
// The relay used to expect "please refer to me as", which no client does.
func TestTransitPairsUpstreamHandshake(t *testing.T) {
	_, addr := relaytest.Start(t)
	a := dial(t, addr, hello(sideA))
	expectSilence(t, a) // "ok" means the partner is there, so not yet
	// The first bytes for the peer ride along with the handshake's reply.
	b := dial(t, addr, hello(sideB))
	expect(t, a, "ok\n")
	expect(t, b, "ok\n")

	big := bytes.Repeat([]byte("x"), 1<<20)
	go func() {
		a.Write(big)
		a.(*net.TCPConn).CloseWrite()
	}()
	got, err := io.ReadAll(b)
	if err != nil || !bytes.Equal(got, big) {
		t.Fatalf("got %d bytes (%v), want %d", len(got), err, len(big))
	}
	// b can still answer after a finished sending.
	io.WriteString(b, "done")
	b.Close()
	expect(t, a, "done")
}

func TestTransitOldHandshakeHasNoSide(t *testing.T) {
	_, addr := relaytest.Start(t)
	a := dial(t, addr, "please relay "+token+"\n")
	b := dial(t, addr, "please relay "+token+"\n")
	expect(t, a, "ok\n")
	expect(t, b, "ok\n")
}

func TestTransitNeverPairsASideWithItself(t *testing.T) {
	_, addr := relaytest.Start(t)
	a1 := dial(t, addr, hello(sideA))
	a2 := dial(t, addr, hello(sideA))
	expectSilence(t, a1)
	expectSilence(t, a2)
	b := dial(t, addr, hello(sideB))
	expect(t, b, "ok\n")
}

func TestTransitForgetsClientsThatLeave(t *testing.T) {
	_, addr := relaytest.Start(t)
	gone := dial(t, addr, hello(sideA))
	expectSilence(t, gone)
	gone.Close()
	time.Sleep(50 * time.Millisecond)

	b := dial(t, addr, hello(sideB))
	expectSilence(t, b) // it would get "ok" if paired with the dead one
	a := dial(t, addr, hello(sideA))
	expect(t, a, "ok\n")
	expect(t, b, "ok\n")
}

func TestTransitRejectsBadClients(t *testing.T) {
	_, addr := relaytest.Start(t)
	for name, tc := range map[string]struct{ hello, want string }{
		"other protocol": {"GET / HTTP/1.1\n", "bad handshake\n"},
		"short token":    {"please relay abcd\n", "bad handshake\n"},
		"early data":     {hello(sideA) + "x", "impatient\n"},
		"endless line":   {strings.Repeat("a", 4096), ""},
	} {
		t.Run(name, func(t *testing.T) {
			conn := dial(t, addr, tc.hello)
			got, _ := io.ReadAll(conn) // a reset is fine too
			if string(got) != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
