package rendezvous_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/grunclepug/wormhole/internal/rendezvous"
)

type mockRelayServer struct {
	mu         sync.Mutex
	nameplates map[string]string // nameplate -> mailbox
	mailboxes  map[string][]*clientConn
	messages   map[string][]rendezvous.MessageMsg // mailbox -> history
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
	// Send welcome
	welcome := rendezvous.WelcomeMsg{
		Type: "welcome",
		Welcome: map[string]any{
			"motd": "test relay",
		},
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
			// Replay past messages in this mailbox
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

func TestRendezvousSessionE2E(t *testing.T) {
	mockRelay := newMockRelay()
	ts := httptest.NewServer(mockRelay)
	defer ts.Close()

	relayURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Sender initializes session
	senderSess, code, err := rendezvous.NewSenderSession(ctx, relayURL, rendezvous.DefaultAppID, 2)
	if err != nil {
		t.Fatalf("NewSenderSession failed: %v", err)
	}

	// 2. Receiver connects using the generated code
	receiverSess, err := rendezvous.NewReceiverSession(ctx, relayURL, rendezvous.DefaultAppID, code)
	if err != nil {
		t.Fatalf("NewReceiverSession failed: %v", err)
	}

	// 3. Both establish and confirm keys concurrently
	var senderKey, receiverKey []byte
	var senderVerifier, receiverVerifier []byte
	var senderErr, receiverErr error

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		senderKey, senderVerifier, senderErr = senderSess.EstablishKey(ctx)
	}()

	go func() {
		defer wg.Done()
		receiverKey, receiverVerifier, receiverErr = receiverSess.EstablishKey(ctx)
	}()

	wg.Wait()

	if senderErr != nil {
		t.Fatalf("sender EstablishKey failed: %v", senderErr)
	}
	if receiverErr != nil {
		t.Fatalf("receiver EstablishKey failed: %v", receiverErr)
	}

	if string(senderKey) != string(receiverKey) {
		t.Fatalf("keys differed between sender and receiver: %x != %x", senderKey, receiverKey)
	}
	if string(senderVerifier) != string(receiverVerifier) {
		t.Fatalf("verifiers differed: %x != %x", senderVerifier, receiverVerifier)
	}

	// 4. Test encrypted numeric application messages
	testMsg := []byte("Hello via pure Go Wormhole!")
	if err := senderSess.SendAppMessage(ctx, testMsg); err != nil {
		t.Fatalf("sender SendAppMessage failed: %v", err)
	}

	received, err := receiverSess.ReceiveAppMessage(ctx)
	if err != nil {
		t.Fatalf("receiver ReceiveAppMessage failed: %v", err)
	}
	if string(received) != string(testMsg) {
		t.Fatalf("received message mismatch: %s != %s", received, testMsg)
	}

	_ = senderSess.Close(ctx, "happy")
	_ = receiverSess.Close(ctx, "happy")
}
