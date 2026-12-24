package chat_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/grunclepug/wormhole/internal/chat"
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

func TestChatRun(t *testing.T) {
	mockRelay := newMockRelay()
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()

	relayURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	s1, code, err := rendezvous.NewSenderSession(ctx, relayURL, "test-chat", 2)
	if err != nil {
		t.Fatalf("sender session: %v", err)
	}
	s2, err := rendezvous.NewReceiverSession(ctx, relayURL, "test-chat", code)
	if err != nil {
		t.Fatalf("receiver session: %v", err)
	}

	var keyWg sync.WaitGroup
	keyWg.Add(2)
	go func() {
		defer keyWg.Done()
		_, _, _ = s1.EstablishKey(ctx)
	}()
	go func() {
		defer keyWg.Done()
		_, _, _ = s2.EstablishKey(ctx)
	}()
	keyWg.Wait()

	// Prepare inputs and outputs using pipes so messages can be sequenced
	s1Pr, s1Pw := io.Pipe()
	s2Pr, s2Pw := io.Pipe()

	var s1Out, s1Err bytes.Buffer
	var s2Out, s2Err bytes.Buffer

	var chatWg sync.WaitGroup
	chatWg.Add(2)
	var err1, err2 error

	go func() {
		defer chatWg.Done()
		err1 = chat.Run(ctx, s1, s1Pr, &s1Out, &s1Err, chat.Options{})
	}()

	go func() {
		defer chatWg.Done()
		err2 = chat.Run(ctx, s2, s2Pr, &s2Out, &s2Err, chat.Options{})
	}()

	// s1 sends first message
	_, _ = s1Pw.Write([]byte("hello from 1\n"))

	// Wait until s2 receives it
	for i := 0; i < 50; i++ {
		if strings.Contains(s2Out.String(), "[peer] hello from 1") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// s2 sends reply
	_, _ = s2Pw.Write([]byte("hello from 2\n"))

	// Wait until s1 receives it
	for i := 0; i < 50; i++ {
		if strings.Contains(s1Out.String(), "[peer] hello from 2") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// s1 quits
	_, _ = s1Pw.Write([]byte("/quit\n"))
	_ = s1Pw.Close()
	_ = s2Pw.Close()

	chatWg.Wait()

	if err1 != nil {
		t.Errorf("chat1 error: %v", err1)
	}
	if err2 != nil {
		t.Errorf("chat2 error: %v", err2)
	}

	if !strings.Contains(s2Out.String(), "[peer] hello from 1") {
		t.Errorf("s2 did not receive msg from s1, got: %s", s2Out.String())
	}
	if !strings.Contains(s1Out.String(), "[peer] hello from 2") {
		t.Errorf("s1 did not receive msg from s2, got: %s", s1Out.String())
	}
}

func TestChatSilentAndReceiveOnly(t *testing.T) {
	mockRelay := newMockRelay()
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()

	relayURL := "ws" + strings.TrimPrefix(ts.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	s1, code, err := rendezvous.NewSenderSession(ctx, relayURL, "test-chat-silent", 2)
	if err != nil {
		t.Fatalf("sender session: %v", err)
	}
	s2, err := rendezvous.NewReceiverSession(ctx, relayURL, "test-chat-silent", code)
	if err != nil {
		t.Fatalf("receiver session: %v", err)
	}

	var keyWg sync.WaitGroup
	keyWg.Add(2)
	go func() {
		defer keyWg.Done()
		_, _, _ = s1.EstablishKey(ctx)
	}()
	go func() {
		defer keyWg.Done()
		_, _, _ = s2.EstablishKey(ctx)
	}()
	keyWg.Wait()

	s1Pr, s1Pw := io.Pipe()

	var s1Out, s1Err bytes.Buffer
	var s2Out, s2Err bytes.Buffer

	var chatWg sync.WaitGroup
	chatWg.Add(2)
	var err1, err2 error

	// s1 is sender in silent mode
	go func() {
		defer chatWg.Done()
		err1 = chat.Run(ctx, s1, s1Pr, &s1Out, &s1Err, chat.Options{Silent: true})
	}()

	// s2 is listener in silent and receive-only mode
	go func() {
		defer chatWg.Done()
		err2 = chat.Run(ctx, s2, nil, &s2Out, &s2Err, chat.Options{Silent: true, ReceiveOnly: true})
	}()

	// s1 sends "raw log line 1" and "raw log line 2"
	_, _ = s1Pw.Write([]byte("raw log line 1\nraw log line 2\n"))

	for i := 0; i < 50; i++ {
		if strings.Contains(s2Out.String(), "raw log line 2") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// s1 quits
	_, _ = s1Pw.Write([]byte("/quit\n"))
	_ = s1Pw.Close()

	chatWg.Wait()

	if err1 != nil {
		t.Errorf("chat1 error: %v", err1)
	}
	if err2 != nil {
		t.Errorf("chat2 error: %v", err2)
	}

	// In silent receive-only mode, s2Err should be completely empty!
	if s2Err.Len() > 0 {
		t.Errorf("expected s2Err to be empty in silent mode, got: %s", s2Err.String())
	}

	// In silent mode, s2Out should contain only the raw lines, without [peer] tags
	expectedLines := "raw log line 1\nraw log line 2\n"
	if s2Out.String() != expectedLines {
		t.Errorf("expected s2Out to be exactly %q, got: %q", expectedLines, s2Out.String())
	}
}
