package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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

func TestCLISendReceiveText(t *testing.T) {
	mockRelay := newMockRelay()
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()

	relayURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(2)

	var sendErr, recvErr error

	go func() {
		defer wg.Done()
		sendErr = runSend(ctx, []string{
			"--relay-url", relayURL,
			"--code", "1-test-phrase",
			"--text", "CLI text transfer test message",
			"-q",
		})
	}()

	go func() {
		defer wg.Done()
		recvErr = runReceive(ctx, []string{
			"--relay-url", relayURL,
			"-q",
			"1-test-phrase",
		})
	}()

	wg.Wait()

	if sendErr != nil {
		t.Fatalf("runSend failed: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("runReceive failed: %v", recvErr)
	}
}

func TestCLISendReceiveFile(t *testing.T) {
	mockRelay := newMockRelay()
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()

	relayURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "source.txt")
	destFile := filepath.Join(tmpDir, "dest.txt")
	testData := []byte("Hello from CLI file transfer!")
	if err := os.WriteFile(srcFile, testData, 0644); err != nil {
		t.Fatalf("writing srcFile: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	var sendErr, recvErr error

	go func() {
		defer wg.Done()
		sendErr = runSend(ctx, []string{
			"--relay-url", relayURL,
			"--code", "1-file-test",
			"-q",
			srcFile,
		})
	}()

	go func() {
		defer wg.Done()
		recvErr = runReceive(ctx, []string{
			"--relay-url", relayURL,
			"-o", destFile,
			"-y",
			"-q",
			"1-file-test",
		})
	}()

	wg.Wait()

	if sendErr != nil {
		t.Fatalf("runSend failed: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("runReceive failed: %v", recvErr)
	}

	receivedData, err := os.ReadFile(destFile)
	if err != nil {
		t.Fatalf("reading destFile: %v", err)
	}
	if !bytes.Equal(receivedData, testData) {
		t.Fatalf("received file mismatch: %s != %s", receivedData, testData)
	}
}

func TestCLISendReceiveStdin(t *testing.T) {
	mockRelay := newMockRelay()
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()

	relayURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	testInput := []byte("streaming stdin through wormhole!\n")

	// Set up pipe for os.Stdin
	rIn, wIn, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	oldStdin := os.Stdin
	os.Stdin = rIn
	defer func() { os.Stdin = oldStdin }()

	// Set up pipe for os.Stdout
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe out: %v", err)
	}
	oldStdout := os.Stdout
	os.Stdout = wOut
	defer func() { os.Stdout = oldStdout }()

	// Feed test input to stdin and close write end so it hits EOF
	go func() {
		_, _ = wIn.Write(testInput)
		_ = wIn.Close()
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	var sendErr, recvErr error

	go func() {
		defer wg.Done()
		sendErr = runSend(ctx, []string{
			"--relay-url", relayURL,
			"--code", "1-stdin-test",
			"-q",
			"-",
		})
	}()

	go func() {
		defer wg.Done()
		recvErr = runReceive(ctx, []string{
			"--relay-url", relayURL,
			"-q",
			"-",
			"1-stdin-test",
		})
		_ = wOut.Close()
	}()

	wg.Wait()

	if sendErr != nil {
		t.Fatalf("runSend stdin failed: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("runReceive stdout failed: %v", recvErr)
	}

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, rOut)
	if !bytes.Equal(buf.Bytes(), testInput) {
		t.Fatalf("received stdout mismatch: got %q, want %q", buf.Bytes(), testInput)
	}
}

func TestCLIChatSilentAndListen(t *testing.T) {
	mockRelay := newMockRelay()
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()

	relayURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Sender stdin
	rIn, wIn, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	oldStdin := os.Stdin
	os.Stdin = rIn
	defer func() { os.Stdin = oldStdin }()

	// Receiver stdout
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe out: %v", err)
	}
	oldStdout := os.Stdout
	os.Stdout = wOut
	defer func() { os.Stdout = oldStdout }()

	go func() {
		_, _ = wIn.Write([]byte("message 1\nmessage 2\n/quit\n"))
		_ = wIn.Close()
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	var sendErr, recvErr error

	go func() {
		defer wg.Done()
		sendErr = runChat(ctx, []string{
			"--relay-url", relayURL,
			"--code", "1-chat-silent",
			"--silent",
		})
	}()

	go func() {
		defer wg.Done()
		recvErr = runChat(ctx, []string{
			"--relay-url", relayURL,
			"--listen",
			"--silent",
			"1-chat-silent",
		})
		_ = wOut.Close()
	}()

	wg.Wait()

	if sendErr != nil {
		t.Fatalf("sendErr: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("recvErr: %v", recvErr)
	}

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, rOut)

	expected := "message 1\nmessage 2\n"
	if buf.String() != expected {
		t.Fatalf("stdout mismatch: got %q, want %q", buf.String(), expected)
	}
}

func TestCLICustomCodeText(t *testing.T) {
	mockRelay := newMockRelay()
	server := httptest.NewServer(mockRelay)
	defer server.Close()

	relayURL := "ws" + strings.TrimPrefix(server.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(2)

	var sendErr, recvErr error
	customCode := "myservice"

	// Capture stdout
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	oldStdout := os.Stdout
	os.Stdout = wOut
	defer func() { os.Stdout = oldStdout }()

	go func() {
		defer wg.Done()
		sendErr = runSend(ctx, []string{
			"--relay-url", relayURL,
			"--code", customCode,
			"--text", "predefined secret msg",
			"--silent",
		})
	}()

	go func() {
		defer wg.Done()
		recvErr = runReceive(ctx, []string{
			"--relay-url", relayURL,
			"--silent",
			customCode,
		})
		_ = wOut.Close()
	}()

	wg.Wait()

	if sendErr != nil {
		t.Fatalf("send failed: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("receive failed: %v", recvErr)
	}

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, rOut)
	if strings.TrimSpace(buf.String()) != "predefined secret msg" {
		t.Fatalf("received text mismatch: got %q, want 'predefined secret msg'", buf.String())
	}
}

func TestCLIZeroMode(t *testing.T) {
	mockRelay := newMockRelay()
	server := httptest.NewServer(mockRelay)
	defer server.Close()

	relayURL := "ws" + strings.TrimPrefix(server.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(2)

	var sendErr, recvErr error

	// Capture stdout
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	oldStdout := os.Stdout
	os.Stdout = wOut
	defer func() { os.Stdout = oldStdout }()

	go func() {
		defer wg.Done()
		sendErr = runSend(ctx, []string{
			"--relay-url", relayURL,
			"-0",
			"--text", "zero mode transfer",
			"--silent",
		})
	}()

	go func() {
		defer wg.Done()
		recvErr = runReceive(ctx, []string{
			"--relay-url", relayURL,
			"-0",
			"--silent",
		})
		_ = wOut.Close()
	}()

	wg.Wait()

	if sendErr != nil {
		t.Fatalf("send failed: %v", sendErr)
	}
	if recvErr != nil {
		t.Fatalf("receive failed: %v", recvErr)
	}

	var buf bytes.Buffer
	_, _ = io.Copy(&buf, rOut)
	if strings.TrimSpace(buf.String()) != "zero mode transfer" {
		t.Fatalf("received text mismatch: got %q, want 'zero mode transfer'", buf.String())
	}
}
