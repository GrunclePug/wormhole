package bridge

import (
	"io"
	"net"
	"testing"
	"time"
)

func tcpPair(t *testing.T) (a, b *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c2, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c1.Close(); c2.Close() })
	return c1.(*net.TCPConn), c2.(*net.TCPConn)
}

func joined(t *testing.T) (left, right *net.TCPConn, done chan struct{}) {
	t.Helper()
	left, a := tcpPair(t)
	b, right := tcpPair(t)
	done = make(chan struct{})
	go func() { Join(a, b); close(done) }()
	return left, right, done
}

func wait(t *testing.T, done chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Join is still running")
	}
}

// TestReplyAfterHalfClose: the reply used to be cut off as soon as the client
// had finished its request.
func TestReplyAfterHalfClose(t *testing.T) {
	left, right, done := joined(t)
	io.WriteString(left, "request")
	left.CloseWrite()
	if got, err := io.ReadAll(right); err != nil || string(got) != "request" {
		t.Fatalf("request = %q, %v", got, err)
	}
	io.WriteString(right, "reply")
	right.Close()
	if got, err := io.ReadAll(left); err != nil || string(got) != "reply" {
		t.Fatalf("reply = %q, %v", got, err)
	}
	wait(t, done)
}

func TestBrokenConnectionEndsBothWays(t *testing.T) {
	left, right, done := joined(t)
	left.SetLinger(0)
	left.Close() // sends a reset
	if _, err := io.ReadAll(right); err == nil {
		t.Error("the other side sees a normal end")
	}
	wait(t, done)
}
