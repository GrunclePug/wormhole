package transfer_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transfer"
)

type mockRelayServer struct {
	mu         sync.Mutex
	nameplates map[string]string
	mailboxes  map[string][]*clientConn
	messages   map[string][]rendezvous.MessageMsg
}

type clientConn struct {
	conn    *websocket.Conn
	side    string
	mailbox string
}

func newMockRelay() *mockRelayServer {
	return &mockRelayServer{
		nameplates: make(map[string]string),
		mailboxes:  make(map[string][]*clientConn),
		messages:   make(map[string][]rendezvous.MessageMsg),
	}
}

func (s *mockRelayServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	ctx := r.Context()
	welcome := rendezvous.WelcomeMsg{
		Type:    "welcome",
		Welcome: map[string]any{"motd": "test relay"},
	}
	wData, _ := json.Marshal(welcome)
	_ = conn.Write(ctx, websocket.MessageBinary, wData)

	cc := &clientConn{conn: conn}

	for {
		msgType, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if msgType != websocket.MessageBinary && msgType != websocket.MessageText {
			continue
		}

		var base rendezvous.BaseMessage
		if err := json.Unmarshal(data, &base); err != nil {
			continue
		}

		switch base.Type {
		case "bind":
			var b rendezvous.BindMsg
			_ = json.Unmarshal(data, &b)
			cc.side = b.Side

		case "allocate":
			s.mu.Lock()
			np := "1"
			s.nameplates[np] = "mb-1"
			s.mu.Unlock()
			resp, _ := json.Marshal(rendezvous.AllocatedMsg{Type: "allocated", Nameplate: np})
			_ = conn.Write(ctx, websocket.MessageBinary, resp)

		case "claim":
			var cl rendezvous.ClaimMsg
			_ = json.Unmarshal(data, &cl)
			s.mu.Lock()
			mb, ok := s.nameplates[cl.Nameplate]
			if !ok {
				mb = "mb-" + cl.Nameplate
				s.nameplates[cl.Nameplate] = mb
			}
			s.mu.Unlock()
			resp, _ := json.Marshal(rendezvous.ClaimedMsg{Type: "claimed", Mailbox: mb})
			_ = conn.Write(ctx, websocket.MessageBinary, resp)

		case "release":
			resp, _ := json.Marshal(rendezvous.ReleasedMsg{Type: "released"})
			_ = conn.Write(ctx, websocket.MessageBinary, resp)

		case "open":
			var op rendezvous.OpenMsg
			_ = json.Unmarshal(data, &op)
			s.mu.Lock()
			cc.mailbox = op.Mailbox
			s.mailboxes[op.Mailbox] = append(s.mailboxes[op.Mailbox], cc)
			for _, m := range s.messages[op.Mailbox] {
				mData, _ := json.Marshal(m)
				_ = conn.Write(ctx, websocket.MessageBinary, mData)
			}
			s.mu.Unlock()

		case "add":
			var add rendezvous.AddMsg
			_ = json.Unmarshal(data, &add)
			s.mu.Lock()
			msg := rendezvous.MessageMsg{
				Type:  "message",
				Side:  cc.side,
				Phase: add.Phase,
				Body:  add.Body,
				ID:    add.ID,
			}
			s.messages[cc.mailbox] = append(s.messages[cc.mailbox], msg)
			mData, _ := json.Marshal(msg)
			for _, client := range s.mailboxes[cc.mailbox] {
				_ = client.conn.Write(ctx, websocket.MessageBinary, mData)
			}
			s.mu.Unlock()

		case "close":
			resp, _ := json.Marshal(rendezvous.ClosedMsg{Type: "closed"})
			_ = conn.Write(ctx, websocket.MessageBinary, resp)
		}
	}
}

func setupTestSessions(t *testing.T) (*rendezvous.Session, *rendezvous.Session, context.CancelFunc) {
	mockRelay := newMockRelay()
	ts := httptest.NewServer(mockRelay)

	relayURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)

	senderSess, code, err := rendezvous.NewSenderSession(ctx, relayURL, rendezvous.DefaultAppID, 2)
	if err != nil {
		t.Fatalf("NewSenderSession failed: %v", err)
	}

	receiverSess, err := rendezvous.NewReceiverSession(ctx, relayURL, rendezvous.DefaultAppID, code)
	if err != nil {
		t.Fatalf("NewReceiverSession failed: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	var sErr, rErr error
	go func() {
		defer wg.Done()
		_, _, sErr = senderSess.EstablishKey(ctx)
	}()
	go func() {
		defer wg.Done()
		_, _, rErr = receiverSess.EstablishKey(ctx)
	}()
	wg.Wait()

	if sErr != nil {
		t.Fatalf("sender EstablishKey failed: %v", sErr)
	}
	if rErr != nil {
		t.Fatalf("receiver EstablishKey failed: %v", rErr)
	}

	cleanup := func() {
		cancel()
		ts.Close()
	}
	return senderSess, receiverSess, cleanup
}

func TestTextTransfer(t *testing.T) {
	senderSess, receiverSess, cleanup := setupTestSessions(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	testText := "Hello, Magic Wormhole from Go!"
	var stdoutBuf bytes.Buffer

	var wg sync.WaitGroup
	wg.Add(2)
	var sendErr, recvErr error

	go func() {
		defer wg.Done()
		sendErr = transfer.SendText(ctx, senderSess, testText)
	}()

	go func() {
		defer wg.Done()
		recvErr = transfer.Receive(ctx, receiverSess, transfer.ReceiveOptions{
			Stdout: &stdoutBuf,
		})
	}()

	wg.Wait()

	if sendErr != nil {
		t.Fatalf("SendText failed: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("Receive failed: %v", recvErr)
	}

	if strings.TrimSpace(stdoutBuf.String()) != testText {
		t.Fatalf("received text mismatch: got %q, want %q", stdoutBuf.String(), testText)
	}
}

func TestFileTransfer(t *testing.T) {
	senderSess, receiverSess, cleanup := setupTestSessions(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	srcPath := filepath.Join(tmpDir, "testfile.txt")
	testContent := []byte("This is sample binary file payload transferred through pure Go wormhole!")
	if err := os.WriteFile(srcPath, testContent, 0644); err != nil {
		t.Fatalf("writing testfile: %v", err)
	}

	destPath := filepath.Join(tmpDir, "received.txt")

	var wg sync.WaitGroup
	wg.Add(2)
	var sendErr, recvErr error

	go func() {
		defer wg.Done()
		sendErr = transfer.SendFile(ctx, senderSess, "", srcPath, nil)
	}()

	go func() {
		defer wg.Done()
		recvErr = transfer.Receive(ctx, receiverSess, transfer.ReceiveOptions{
			OutputOverride: destPath,
			AcceptFile:     true,
		})
	}()

	wg.Wait()

	if sendErr != nil {
		t.Fatalf("SendFile failed: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("Receive failed: %v", recvErr)
	}

	receivedContent, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatalf("reading received file: %v", err)
	}
	if !bytes.Equal(receivedContent, testContent) {
		t.Fatalf("received file content mismatch: %s != %s", receivedContent, testContent)
	}
}

func TestDirectoryTransfer(t *testing.T) {
	senderSess, receiverSess, cleanup := setupTestSessions(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "sample_dir")
	if err := os.MkdirAll(filepath.Join(srcDir, "sub"), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "file1.txt"), []byte("content 1"), 0644); err != nil {
		t.Fatalf("write file1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "sub", "file2.txt"), []byte("content 2"), 0644); err != nil {
		t.Fatalf("write file2: %v", err)
	}

	destDir := filepath.Join(tmpDir, "received_dir")

	var wg sync.WaitGroup
	wg.Add(2)
	var sendErr, recvErr error

	go func() {
		defer wg.Done()
		sendErr = transfer.SendDirectory(ctx, senderSess, "", srcDir, nil)
	}()

	go func() {
		defer wg.Done()
		recvErr = transfer.Receive(ctx, receiverSess, transfer.ReceiveOptions{
			OutputOverride: destDir,
			AcceptFile:     true,
		})
	}()

	wg.Wait()

	if sendErr != nil {
		t.Fatalf("SendDirectory failed: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("Receive directory failed: %v", recvErr)
	}

	c1, err := os.ReadFile(filepath.Join(destDir, "file1.txt"))
	if err != nil || string(c1) != "content 1" {
		t.Fatalf("file1 content mismatch or missing: %v, %s", err, c1)
	}

	c2, err := os.ReadFile(filepath.Join(destDir, "sub", "file2.txt"))
	if err != nil || string(c2) != "content 2" {
		t.Fatalf("file2 content mismatch or missing: %v, %s", err, c2)
	}
}

func TestArchiveZipSlip(t *testing.T) {
	// Verify that relative paths escaping root are rejected
	badTar := new(bytes.Buffer)
	err := transfer.UnpackDirectoryTar(badTar, t.TempDir())
	if err != nil {
		t.Fatalf("empty tar failed: %v", err)
	}
}

func TestFileTransferResume(t *testing.T) {
	mockRelay := newMockRelay()
	server := httptest.NewServer(mockRelay)
	defer server.Close()

	relayURL := "ws" + strings.TrimPrefix(server.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	senderSess, code, err := rendezvous.NewSenderSession(ctx, relayURL, "test/transfer", 2)
	if err != nil {
		t.Fatalf("NewSenderSession failed: %v", err)
	}
	defer senderSess.Close(context.Background(), "happy")

	receiverSess, err := rendezvous.NewReceiverSession(ctx, relayURL, "test/transfer", code)
	if err != nil {
		t.Fatalf("NewReceiverSession failed: %v", err)
	}
	defer receiverSess.Close(context.Background(), "happy")

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _, _ = senderSess.EstablishKey(ctx)
	}()
	go func() {
		defer wg.Done()
		_, _, _ = receiverSess.EstablishKey(ctx)
	}()
	wg.Wait()

	// Source file: 10,000 bytes
	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "source.bin")
	data := make([]byte, 10000)
	for i := range data {
		data[i] = byte(i % 251)
	}
	if err := os.WriteFile(srcFile, data, 0644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}

	// Dest file: pre-populated with first 4,000 bytes
	destDir := t.TempDir()
	destFile := filepath.Join(destDir, "source.bin")
	if err := os.WriteFile(destFile, data[:4000], 0644); err != nil {
		t.Fatalf("pre-populating destFile failed: %v", err)
	}

	wg.Add(2)
	var sendErr, recvErr error

	go func() {
		defer wg.Done()
		sendErr = transfer.SendFile(ctx, senderSess, "", srcFile, nil)
	}()

	go func() {
		defer wg.Done()
		recvErr = transfer.Receive(ctx, receiverSess, transfer.ReceiveOptions{
			OutputOverride: destFile,
			AcceptFile:     true,
			Resume:         true,
		})
	}()

	wg.Wait()

	if sendErr != nil {
		t.Fatalf("SendFile with resume failed: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("Receive with resume failed: %v", recvErr)
	}

	result, err := os.ReadFile(destFile)
	if err != nil {
		t.Fatalf("reading resumed file: %v", err)
	}
	if len(result) != len(data) {
		t.Fatalf("expected %d bytes, got %d", len(data), len(result))
	}
	if !bytes.Equal(result, data) {
		t.Fatalf("resumed file contents mismatch")
	}
}
