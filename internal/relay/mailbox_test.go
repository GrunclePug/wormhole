package relay_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
	"github.com/grunclepug/wormhole/internal/relay/relaytest"
)

type wsClient struct {
	t    *testing.T
	conn *websocket.Conn
}

type msg map[string]any

func connect(t *testing.T, url, app, side string) *wsClient {
	t.Helper()
	conn, _, err := websocket.Dial(t.Context(), url, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	conn.SetReadLimit(1 << 20)
	c := &wsClient{t, conn}
	c.recv("welcome")
	if side != "" {
		c.send(msg{"type": "bind", "appid": app, "side": side})
	}
	return c
}

func (c *wsClient) send(m msg) {
	c.t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		c.t.Fatal(err)
	}
	if err := c.conn.Write(c.t.Context(), websocket.MessageBinary, data); err != nil {
		c.t.Fatal(err)
	}
}

// recv returns the next message other than an ack, which must have this type.
func (c *wsClient) recv(want string) msg {
	c.t.Helper()
	for {
		_, data, err := c.conn.Read(c.t.Context())
		if err != nil {
			c.t.Fatalf("waiting for %q: %v", want, err)
		}
		var m msg
		if err := json.Unmarshal(data, &m); err != nil {
			c.t.Fatal(err)
		}
		if m["type"] == "ack" {
			continue
		}
		if m["type"] != want {
			c.t.Fatalf("got %v, want type %q", m, want)
		}
		return m
	}
}

func (c *wsClient) claimAndOpen(nameplate string) (mailbox string) {
	c.t.Helper()
	c.send(msg{"type": "claim", "nameplate": nameplate})
	mailbox = c.recv("claimed")["mailbox"].(string)
	c.send(msg{"type": "open", "mailbox": mailbox})
	return mailbox
}

func TestMailboxExchange(t *testing.T) {
	url, _ := relaytest.Start(t)
	a := connect(t, url, "app", "a")
	a.send(msg{"type": "allocate"})
	np := a.recv("allocated")["nameplate"].(string)
	mb := a.claimAndOpen(np)
	a.send(msg{"type": "add", "phase": "pake", "body": "aa", "id": "1"})
	if m := a.recv("message"); m["side"] != "a" || m["phase"] != "pake" {
		t.Fatalf("echo = %v", m)
	}

	// b connects later and still gets it, exactly once and in order.
	b := connect(t, url, "app", "b")
	if got := b.claimAndOpen(np); got != mb {
		t.Fatalf("mailbox %q, want %q", got, mb)
	}
	a.send(msg{"type": "add", "phase": "0", "body": "bb", "id": "2"})
	for _, want := range []string{"pake", "0"} {
		if m := b.recv("message"); m["phase"] != want || m["side"] != "a" {
			t.Fatalf("b got %v, want phase %q", m, want)
		}
	}
	b.send(msg{"type": "release"})
	b.recv("released")
	b.send(msg{"type": "close", "mood": "happy"})
	b.recv("closed")
}

func TestMailboxKeepsMessagesWhenTheSenderDisconnects(t *testing.T) {
	url, _ := relaytest.Start(t)
	a := connect(t, url, "app", "a")
	a.claimAndOpen("7")
	a.send(msg{"type": "add", "phase": "pake", "body": "aa"})
	a.recv("message")
	a.conn.CloseNow()

	b := connect(t, url, "app", "b")
	b.claimAndOpen("7")
	if m := b.recv("message"); m["body"] != "aa" {
		t.Fatalf("got %v", m)
	}
}

func TestMailboxTurnsAwayAThirdSide(t *testing.T) {
	url, _ := relaytest.Start(t)
	a := connect(t, url, "app", "a")
	mb := a.claimAndOpen("5")
	connect(t, url, "app", "b").claimAndOpen("5")

	c := connect(t, url, "app", "c")
	c.send(msg{"type": "claim", "nameplate": "5"})
	if m := c.recv("error"); m["error"] != "crowded" {
		t.Fatalf("claim: %v", m)
	}
	// Knowing the mailbox isn't enough either.
	c.send(msg{"type": "open", "mailbox": mb})
	if m := c.recv("error"); m["error"] != "crowded" {
		t.Fatalf("open: %v", m)
	}
	// Another application's nameplate 5 is a different one.
	if got := connect(t, url, "other", "c").claimAndOpen("5"); got == mb {
		t.Fatal("applications share a mailbox")
	}
}

func TestMailboxIDsAreNotPredictable(t *testing.T) {
	seen := map[string]bool{}
	for range 3 {
		url, _ := relaytest.Start(t)
		seen[connect(t, url, "app", "a").claimAndOpen("5")] = true
	}
	if len(seen) != 3 {
		t.Fatalf("the same nameplate always gets the same mailbox: %v", seen)
	}
}

func TestMailboxRejectsMisuse(t *testing.T) {
	url, _ := relaytest.Start(t)
	c := connect(t, url, "app", "")
	c.send(msg{"type": "claim", "nameplate": "1"})
	c.recv("error")
	c.send(msg{"type": "bind", "appid": "app", "side": "a"})
	c.send(msg{"type": "bind", "appid": "app", "side": "b"})
	c.recv("error")
	c.send(msg{"type": "add", "phase": "0", "body": ""})
	c.recv("error")
	c.send(msg{"type": "claim", "nameplate": "not-a-number"})
	c.recv("error")
	c.send(msg{"type": "close"})
	c.recv("error")
	c.send(msg{"type": "nonsense"})
	c.recv("error")
	c.send(msg{"type": "ping", "ping": 5})
	if m := c.recv("pong"); m["pong"] != 5.0 {
		t.Fatalf("pong = %v", m)
	}

	// None of these may come back, or anyone could have the relay hold them.
	long := strings.Repeat("1", 1000)
	for _, m := range []msg{
		{"type": long},
		{"type": "ping", "id": long},
		{"type": "ping", "ping": long},
		{"type": "claim", "nameplate": long},
		{"type": "open", "mailbox": long},
		{"type": "add", "phase": long},
		{"type": "bind", "appid": long, "side": "a"},
		{"type": "bind", "appid": "app", "side": long},
	} {
		c := connect(t, url, "app", "")
		c.send(m)
		if _, data, err := c.conn.Read(t.Context()); websocket.CloseStatus(err) != websocket.StatusUnsupportedData {
			t.Errorf("%.40v: got %.40q, %v", m, data, err)
		}
	}
}

// TestMailboxConcurrentClients is for the race detector: clients used to
// change the shared maps without the lock when they disconnected.
func TestMailboxConcurrentClients(t *testing.T) {
	url, _ := relaytest.Start(t)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			np := fmt.Sprint(100 + i)
			a, b := connect(t, url, "app", "a"), connect(t, url, "app", "b")
			a.claimAndOpen(np)
			b.claimAndOpen(np)
			for p := range 20 {
				a.send(msg{"type": "add", "phase": fmt.Sprint(p), "body": strings.Repeat("0", 100_000)})
			}
			for p := range 20 {
				if m := b.recv("message"); m["phase"] != fmt.Sprint(p) {
					t.Errorf("phase %v, want %d", m["phase"], p)
				}
			}
			a.conn.CloseNow()
			b.send(msg{"type": "close"})
			b.recv("closed")
		})
	}
	wg.Wait()
}
