package transit_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grunclepug/wormhole/internal/transit"
)

func TestRecordPipeFraming(t *testing.T) {
	sendKey := make([]byte, 32)
	receiveKey := make([]byte, 32)
	_, _ = io.ReadFull(rand.Reader, sendKey)
	_, _ = io.ReadFull(rand.Reader, receiveKey)

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	senderPipe, err := transit.NewRecordPipe(c1, sendKey, receiveKey)
	if err != nil {
		t.Fatalf("sender NewRecordPipe failed: %v", err)
	}

	receiverPipe, err := transit.NewRecordPipe(c2, receiveKey, sendKey)
	if err != nil {
		t.Fatalf("receiver NewRecordPipe failed: %v", err)
	}

	testPayload := []byte("Testing transit record framing and encryption!")

	go func() {
		if err := senderPipe.SendRecord(testPayload); err != nil {
			t.Errorf("SendRecord failed: %v", err)
		}
	}()

	received, err := receiverPipe.ReceiveRecord()
	if err != nil {
		t.Fatalf("ReceiveRecord failed: %v", err)
	}

	if !bytes.Equal(received, testPayload) {
		t.Fatalf("received record mismatch: %s != %s", received, testPayload)
	}

	// Test sequential second record
	secondPayload := []byte("Second sequential record with incremented nonce")
	go func() {
		if err := senderPipe.SendRecord(secondPayload); err != nil {
			t.Errorf("SendRecord (2) failed: %v", err)
		}
	}()

	received2, err := receiverPipe.ReceiveRecord()
	if err != nil {
		t.Fatalf("ReceiveRecord (2) failed: %v", err)
	}
	if !bytes.Equal(received2, secondPayload) {
		t.Fatalf("received record (2) mismatch: %s != %s", received2, secondPayload)
	}
}

func TestRecordPipeStreaming(t *testing.T) {
	sendKey := make([]byte, 32)
	receiveKey := make([]byte, 32)
	_, _ = io.ReadFull(rand.Reader, sendKey)
	_, _ = io.ReadFull(rand.Reader, receiveKey)

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	senderPipe, _ := transit.NewRecordPipe(c1, sendKey, receiveKey)
	receiverPipe, _ := transit.NewRecordPipe(c2, receiveKey, sendKey)

	// Stream 256 KiB of test data
	testData := make([]byte, 256*1024)
	_, _ = io.ReadFull(rand.Reader, testData)

	var senderHash, receiverHash []byte
	var sendErr, recvErr error

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		senderHash, sendErr = senderPipe.StreamFrom(bytes.NewReader(testData), 16*1024, nil)
	}()

	var receivedBuf bytes.Buffer
	go func() {
		defer wg.Done()
		receiverHash, recvErr = receiverPipe.StreamTo(&receivedBuf, int64(len(testData)), nil)
	}()

	wg.Wait()

	if sendErr != nil {
		t.Fatalf("StreamFrom failed: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("StreamTo failed: %v", recvErr)
	}

	if !bytes.Equal(senderHash, receiverHash) {
		t.Fatalf("stream hashes differed: %x != %x", senderHash, receiverHash)
	}

	if !bytes.Equal(receivedBuf.Bytes(), testData) {
		t.Fatalf("streamed data does not match original data")
	}
}

func TestDirectTransitNegotiation(t *testing.T) {
	transitKey := make([]byte, 32)
	_, _ = io.ReadFull(rand.Reader, transitKey)

	sender, err := transit.NewTransit(transit.RoleSender, transitKey, "side-sender", "")
	if err != nil {
		t.Fatalf("NewTransit sender failed: %v", err)
	}
	receiver, err := transit.NewTransit(transit.RoleReceiver, transitKey, "side-receiver", "")
	if err != nil {
		t.Fatalf("NewTransit receiver failed: %v", err)
	}

	if err := sender.StartListener(); err != nil {
		t.Fatalf("sender StartListener failed: %v", err)
	}
	if err := receiver.StartListener(); err != nil {
		t.Fatalf("receiver StartListener failed: %v", err)
	}

	senderHints := sender.GetConnectionHints()
	receiverHints := receiver.GetConnectionHints()

	sender.AddPeerHints(receiverHints.Hints)
	receiver.AddPeerHints(senderHints.Hints)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var senderPipe, receiverPipe *transit.RecordPipe
	var senderErr, receiverErr error
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		senderPipe, senderErr = sender.Connect(ctx)
	}()

	go func() {
		defer wg.Done()
		receiverPipe, receiverErr = receiver.Connect(ctx)
	}()

	wg.Wait()

	if senderErr != nil {
		t.Fatalf("sender Connect failed: %v", senderErr)
	}
	if receiverErr != nil {
		t.Fatalf("receiver Connect failed: %v", receiverErr)
	}
	defer senderPipe.Close()
	defer receiverPipe.Close()

	// Verify data can flow through the negotiated direct connection
	testMsg := []byte("Direct TCP Transit succeeded!")
	go func() {
		_ = senderPipe.SendRecord(testMsg)
	}()

	rec, err := receiverPipe.ReceiveRecord()
	if err != nil {
		t.Fatalf("receiver ReceiveRecord failed: %v", err)
	}
	if !bytes.Equal(rec, testMsg) {
		t.Fatalf("received message mismatch: %s != %s", rec, testMsg)
	}
}

// TestRelayTransitNegotiation tests negotiation fallback when direct connections are disabled or fail.
func TestRelayTransitNegotiation(t *testing.T) {
	// 1. Mock TCP Transit Relay Server
	relayListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("mock relay listen: %v", err)
	}
	defer relayListener.Close()

	type relayPeer struct {
		conn net.Conn
		side string
	}
	var relayMu sync.Mutex
	relayWaiters := make(map[string]relayPeer) // token -> peer

	go func() {
		for {
			conn, err := relayListener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				buf := make([]byte, 1024)
				n, err := c.Read(buf)
				if err != nil {
					c.Close()
					return
				}
				line := string(buf[:n])
				// Format: please relay <token> for side <side>\n
				if !strings.HasPrefix(line, "please relay ") {
					c.Close()
					return
				}
				parts := strings.Fields(line)
				if len(parts) < 5 {
					c.Close()
					return
				}
				token := parts[2]
				side := parts[4]

				relayMu.Lock()
				peer, exists := relayWaiters[token]
				if !exists {
					relayWaiters[token] = relayPeer{conn: c, side: side}
					relayMu.Unlock()
					return
				}
				delete(relayWaiters, token)
				relayMu.Unlock()

				// Wire both peers together after sending "ok\n"
				_, _ = c.Write([]byte("ok\n"))
				_, _ = peer.conn.Write([]byte("ok\n"))

				go func() {
					defer c.Close()
					defer peer.conn.Close()
					_, _ = io.Copy(c, peer.conn)
				}()
				go func() {
					defer c.Close()
					defer peer.conn.Close()
					_, _ = io.Copy(peer.conn, c)
				}()
			}(conn)
		}
	}()

	transitKey := make([]byte, 32)
	_, _ = io.ReadFull(rand.Reader, transitKey)

	relayAddr := "tcp:" + relayListener.Addr().String()

	sender, _ := transit.NewTransit(transit.RoleSender, transitKey, "sender-12345678", relayAddr)
	receiver, _ := transit.NewTransit(transit.RoleReceiver, transitKey, "receiver-12345678", relayAddr)

	// Neither side starts local listener (forcing relay connection)
	senderHints := sender.GetConnectionHints()
	receiverHints := receiver.GetConnectionHints()

	sender.AddPeerHints(receiverHints.Hints)
	receiver.AddPeerHints(senderHints.Hints)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var senderPipe, receiverPipe *transit.RecordPipe
	var senderErr, receiverErr error
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		senderPipe, senderErr = sender.Connect(ctx)
	}()

	go func() {
		defer wg.Done()
		receiverPipe, receiverErr = receiver.Connect(ctx)
	}()

	wg.Wait()

	if senderErr != nil {
		t.Fatalf("sender Connect via relay failed: %v", senderErr)
	}
	if receiverErr != nil {
		t.Fatalf("receiver Connect via relay failed: %v", receiverErr)
	}
	defer senderPipe.Close()
	defer receiverPipe.Close()

	// Verify data flows cleanly through the relay
	testMsg := []byte("Relay Transit connection succeeded!")
	go func() {
		_ = senderPipe.SendRecord(testMsg)
	}()

	rec, err := receiverPipe.ReceiveRecord()
	if err != nil {
		t.Fatalf("ReceiveRecord via relay failed: %v", err)
	}
	if !bytes.Equal(rec, testMsg) {
		t.Fatalf("received message mismatch: %s != %s", rec, testMsg)
	}
}
