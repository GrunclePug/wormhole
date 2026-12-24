package relay_test

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/wormhole/internal/relay"
	"github.com/grunclepug/wormhole/internal/rendezvous"
)

func TestEmbeddedRelayE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := relay.NewServer()

	// Find random free ports
	wsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	wsAddr := wsLn.Addr().String()
	_ = wsLn.Close()

	transitLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	transitAddr := transitLn.Addr().String()
	_ = transitLn.Close()

	go func() {
		_ = srv.Run(ctx, wsAddr, transitAddr)
	}()

	time.Sleep(50 * time.Millisecond)

	relayURL := "ws://" + wsAddr + "/v1"
	appID := "test/embedded-relay"

	// Connect two clients and do a full session exchange
	s1, code, err := rendezvous.NewSenderSession(ctx, relayURL, appID, 2)
	if err != nil {
		t.Fatalf("NewSenderSession: %v", err)
	}
	defer s1.Close(context.Background(), "happy")

	s2, err := rendezvous.NewReceiverSession(ctx, relayURL, appID, code)
	if err != nil {
		t.Fatalf("NewReceiverSession: %v", err)
	}
	defer s2.Close(context.Background(), "happy")

	key1Ch := make(chan []byte, 1)
	key2Ch := make(chan []byte, 1)

	go func() {
		k, _, _ := s1.EstablishKey(ctx)
		key1Ch <- k
	}()

	go func() {
		k, _, _ := s2.EstablishKey(ctx)
		key2Ch <- k
	}()

	k1 := <-key1Ch
	k2 := <-key2Ch

	if string(k1) != string(k2) {
		t.Fatalf("keys do not match")
	}

	// Test transit relay pairing
	token := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	c1, err := net.Dial("tcp", transitAddr)
	if err != nil {
		t.Fatalf("dial transit c1: %v", err)
	}
	defer c1.Close()

	c2, err := net.Dial("tcp", transitAddr)
	if err != nil {
		t.Fatalf("dial transit c2: %v", err)
	}
	defer c2.Close()

	_, _ = c1.Write([]byte("please refer to me as " + token + "\n"))
	_, _ = c2.Write([]byte("please refer to me as " + token + "\n"))

	buf := make([]byte, 3)
	_, _ = io.ReadFull(c1, buf)
	if string(buf) != "ok\n" {
		t.Fatalf("c1 ack: %q", string(buf))
	}
	_, _ = io.ReadFull(c2, buf)
	if string(buf) != "ok\n" {
		t.Fatalf("c2 ack: %q", string(buf))
	}

	// Send data c1 -> c2
	msg := "hello transit relay"
	_, _ = c1.Write([]byte(msg))
	recvBuf := make([]byte, len(msg))
	_, err = io.ReadFull(c2, recvBuf)
	if err != nil {
		t.Fatalf("read transit: %v", err)
	}
	if string(recvBuf) != msg {
		t.Fatalf("got %q, want %q", string(recvBuf), msg)
	}
	_ = strings.Clone
}
