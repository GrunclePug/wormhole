package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"

	"github.com/coder/websocket"
)

type MailboxServer struct {
	mu         sync.Mutex
	nameplates map[string]*nameplateEntry // appID+":"+np -> entry
	mailboxes  map[string]*mailboxEntry   // appID+":"+mb -> entry
	nextNP     int
}

type nameplateEntry struct {
	mailboxID string
	claims    map[string]bool // side -> true
}

type mailboxEntry struct {
	sides    map[string]*clientConn
	messages []storedMessage
}

type storedMessage struct {
	side  string
	phase string
	body  string
}

type clientConn struct {
	conn    *websocket.Conn
	appID   string
	side    string
	mailbox string
}

func NewMailboxServer() *MailboxServer {
	return &MailboxServer{
		nameplates: make(map[string]*nameplateEntry),
		mailboxes:  make(map[string]*mailboxEntry),
		nextNP:     1,
	}
}

func (s *MailboxServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	ctx := r.Context()

	// Send welcome
	welcome := map[string]any{
		"type": "welcome",
		"welcome": map[string]any{
			"motd":                "Magic-Wormhole Pure-Go Relay",
			"current_cli_version": "1.0.0",
		},
	}
	wData, _ := json.Marshal(welcome)
	if err := conn.Write(ctx, websocket.MessageText, wData); err != nil {
		return
	}

	cc := &clientConn{conn: conn}

	defer func() {
		s.cleanupClient(ctx, cc)
	}()

	for {
		msgType, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if msgType != websocket.MessageText && msgType != websocket.MessageBinary {
			continue
		}

		var base struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(data, &base); err != nil {
			continue
		}

		s.handleMessage(ctx, cc, base.Type, data)
	}
}

func (s *MailboxServer) handleMessage(ctx context.Context, cc *clientConn, mtype string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch mtype {
	case "bind":
		var b struct {
			AppID string `json:"appid"`
			Side  string `json:"side"`
		}
		_ = json.Unmarshal(data, &b)
		cc.appID = b.AppID
		cc.side = b.Side

	case "allocate":
		np := strconv.Itoa(s.nextNP)
		s.nextNP++
		npKey := cc.appID + ":" + np
		mbID := "mb-" + np
		s.nameplates[npKey] = &nameplateEntry{
			mailboxID: mbID,
			claims:    map[string]bool{cc.side: true},
		}
		resp, _ := json.Marshal(map[string]any{"type": "allocated", "nameplate": np})
		_ = cc.conn.Write(ctx, websocket.MessageText, resp)

	case "claim":
		var c struct {
			Nameplate string `json:"nameplate"`
		}
		_ = json.Unmarshal(data, &c)
		npKey := cc.appID + ":" + c.Nameplate
		entry, ok := s.nameplates[npKey]
		if !ok {
			entry = &nameplateEntry{
				mailboxID: "mb-" + c.Nameplate,
				claims:    make(map[string]bool),
			}
			s.nameplates[npKey] = entry
		}

		if len(entry.claims) >= 2 && !entry.claims[cc.side] {
			errResp, _ := json.Marshal(map[string]any{
				"type":  "error",
				"error": "crowded",
			})
			_ = cc.conn.Write(ctx, websocket.MessageText, errResp)
			return
		}

		entry.claims[cc.side] = true
		resp, _ := json.Marshal(map[string]any{
			"type":    "claimed",
			"mailbox": entry.mailboxID,
		})
		_ = cc.conn.Write(ctx, websocket.MessageText, resp)

	case "open":
		var o struct {
			Mailbox string `json:"mailbox"`
		}
		_ = json.Unmarshal(data, &o)
		cc.mailbox = o.Mailbox
		mbKey := cc.appID + ":" + o.Mailbox
		entry, ok := s.mailboxes[mbKey]
		if !ok {
			entry = &mailboxEntry{
				sides:    make(map[string]*clientConn),
				messages: make([]storedMessage, 0),
			}
			s.mailboxes[mbKey] = entry
		}
		entry.sides[cc.side] = cc

		// Deliver all existing messages to this newly opened client
		for _, m := range entry.messages {
			if m.side != cc.side {
				deliver, _ := json.Marshal(map[string]any{
					"type":  "message",
					"side":  m.side,
					"phase": m.phase,
					"body":  m.body,
				})
				_ = cc.conn.Write(ctx, websocket.MessageText, deliver)
			}
		}

		resp, _ := json.Marshal(map[string]any{
			"type":    "opened",
			"mailbox": o.Mailbox,
		})
		_ = cc.conn.Write(ctx, websocket.MessageText, resp)

	case "add":
		var a struct {
			Phase string `json:"phase"`
			Body  string `json:"body"`
		}
		_ = json.Unmarshal(data, &a)
		if cc.mailbox == "" {
			return
		}
		mbKey := cc.appID + ":" + cc.mailbox
		entry, ok := s.mailboxes[mbKey]
		if !ok {
			entry = &mailboxEntry{
				sides:    make(map[string]*clientConn),
				messages: make([]storedMessage, 0),
			}
			s.mailboxes[mbKey] = entry
		}

		entry.messages = append(entry.messages, storedMessage{
			side:  cc.side,
			phase: a.Phase,
			body:  a.Body,
		})

		// Forward to other connected sides
		for side, client := range entry.sides {
			if side != cc.side {
				deliver, _ := json.Marshal(map[string]any{
					"type":  "message",
					"side":  cc.side,
					"phase": a.Phase,
					"body":  a.Body,
				})
				_ = client.conn.Write(ctx, websocket.MessageText, deliver)
			}
		}

		ack, _ := json.Marshal(map[string]any{"type": "ack"})
		_ = cc.conn.Write(ctx, websocket.MessageText, ack)

	case "release":
		var r struct {
			Nameplate string `json:"nameplate"`
		}
		_ = json.Unmarshal(data, &r)
		npKey := cc.appID + ":" + r.Nameplate
		if entry, ok := s.nameplates[npKey]; ok {
			delete(entry.claims, cc.side)
			if len(entry.claims) == 0 {
				delete(s.nameplates, npKey)
			}
		}
		resp, _ := json.Marshal(map[string]any{"type": "released"})
		_ = cc.conn.Write(ctx, websocket.MessageText, resp)

	case "close":
		s.cleanupClient(ctx, cc)
		resp, _ := json.Marshal(map[string]any{"type": "closed"})
		_ = cc.conn.Write(ctx, websocket.MessageText, resp)

	case "ping":
		var p struct {
			Ping any `json:"ping"`
		}
		_ = json.Unmarshal(data, &p)
		resp, _ := json.Marshal(map[string]any{
			"type": "pong",
			"pong": p.Ping,
		})
		_ = cc.conn.Write(ctx, websocket.MessageText, resp)
	}
}

func (s *MailboxServer) cleanupClient(ctx context.Context, cc *clientConn) {
	if cc.mailbox != "" && cc.appID != "" {
		mbKey := cc.appID + ":" + cc.mailbox
		if entry, ok := s.mailboxes[mbKey]; ok {
			delete(entry.sides, cc.side)
			if len(entry.sides) == 0 {
				delete(s.mailboxes, mbKey)
			}
		}
	}
}
