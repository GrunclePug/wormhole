package transit

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/wormhole/internal/relay/relaytest"
)

const (
	senderSide   = "aaaaaaaaaaaaaaaa"
	receiverSide = "bbbbbbbbbbbbbbbb"
	loopback     = "127.0.0.1:0"
	deadRelay    = "tcp:127.0.0.1:1"
)

func newPair(t *testing.T, senderOpts, receiverOpts Options) (s, r *Transit) {
	t.Helper()
	s, err := New(RoleSender, keyA, senderSide, senderOpts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	r, err = New(RoleReceiver, keyA, receiverSide, receiverOpts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return s, r
}

func connect(ctx context.Context, tr *Transit) <-chan *RecordPipe {
	ch := make(chan *RecordPipe, 1)
	go func() {
		p, _ := tr.Connect(ctx)
		ch <- p
	}()
	return ch
}

func checkConnects(t *testing.T, s, r *Transit) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cs, cr := connect(ctx, s), connect(ctx, r)
	ps, pr := <-cs, <-cr
	if ps == nil || pr == nil {
		t.Fatalf("not connected: sender %v, receiver %v", ps != nil, pr != nil)
	}
	defer ps.Close()
	defer pr.Close()
	for _, d := range []struct{ from, to *RecordPipe }{{ps, pr}, {pr, ps}} {
		go d.from.SendRecord([]byte("hello"))
		if got, err := d.to.ReceiveRecord(); err != nil || string(got) != "hello" {
			t.Fatalf("got %q, %v", got, err)
		}
	}
}

// overTheWire sends hints through JSON, as they would travel.
func overTheWire(t *testing.T, h Hints) (out Hints) {
	t.Helper()
	data, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestConnectDirect(t *testing.T) {
	opts := Options{Relay: deadRelay, Listen: loopback}
	s, r := newPair(t, opts, opts)
	s.AddPeerHints(overTheWire(t, r.Hints()))
	r.AddPeerHints(overTheWire(t, s.Hints()))
	checkConnects(t, s, r)
}

func TestConnectDirectOneWay(t *testing.T) {
	opts := Options{Relay: deadRelay, Listen: loopback}
	s, r := newPair(t, opts, opts)
	r.AddPeerHints(overTheWire(t, s.Hints())) // only the receiver can dial
	checkConnects(t, s, r)
}

func TestConnectThroughRelay(t *testing.T) {
	_, relay := relaytest.Start(t)
	opts := Options{Relay: relay, Listen: loopback}
	s, r := newPair(t, opts, opts)
	checkConnects(t, s, r)
}

// TestConnectThroughDifferentRelays: a side used to try only the peer's relay,
// so two sides with different ones waited in different places.
func TestConnectThroughDifferentRelays(t *testing.T) {
	_, relay := relaytest.Start(t)
	s, r := newPair(t, Options{Relay: relay, Listen: loopback}, Options{Relay: deadRelay, Listen: loopback})
	s.listener.Close()
	r.listener.Close()
	s.direct, r.direct = nil, nil
	s.AddPeerHints(overTheWire(t, r.Hints()))
	r.AddPeerHints(overTheWire(t, s.Hints()))
	checkConnects(t, s, r)
}

// TestStrangersDontGetIn: the listener is open to the network, so others can
// connect to it. They must neither win nor block the real peer.
func TestStrangersDontGetIn(t *testing.T) {
	opts := Options{Relay: deadRelay, Listen: loopback}
	s, r := newPair(t, opts, opts)
	for _, say := range []string{"", "GET / HTTP/1.0\r\n\r\n" + strings.Repeat("x", 100),
		"transit receiver " + strings.Repeat("0", 64) + " ready\n\n"} {
		conn, err := net.Dial("tcp", s.listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		io.WriteString(conn, say)
	}
	r.AddPeerHints(overTheWire(t, s.Hints()))
	checkConnects(t, s, r)
}

// TestFailedWinnerDoesNotBlock: once the sender had settled on a connection,
// it used to ignore all others, even if that one broke before the peer heard.
func TestFailedWinnerDoesNotBlock(t *testing.T) {
	s, _ := newPair(t, Options{Relay: deadRelay, Listen: loopback}, Options{Relay: deadRelay, Listen: loopback})
	broken, other := net.Pipe()
	other.Close()
	if err := s.choose(broken); err == nil {
		t.Fatal("chose a broken connection")
	}
	a, b := net.Pipe()
	go s.choose(a)
	if err := expect(b, "go\n"); err != nil {
		t.Fatal(err)
	}
	c, d := net.Pipe()
	go s.choose(c)
	if err := expect(d, "nevermind\n"); err != nil {
		t.Fatal(err)
	}
}

func TestConnectHonoursCancel(t *testing.T) {
	s, _ := newPair(t, Options{Relay: deadRelay, Listen: loopback}, Options{Relay: deadRelay, Listen: loopback})
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err := s.Connect(ctx); err != context.Canceled {
		t.Fatalf("Connect = %v", err)
	}
}

func TestHintsWeDontUnderstand(t *testing.T) {
	var h Hints
	if err := json.Unmarshal([]byte(`{"abilities-v1":[{"type":"new"}],"hints-v1":[
		{"type":"new","port":"a string"}, 5, null,
		{"type":"direct-tcp-v1","hostname":"","port":1},
		{"type":"direct-tcp-v1","hostname":"h","port":70000},
		{"type":"direct-tcp-v1","hostname":"good","port":1,"priority":1.5},
		{"type":"relay-v1","hints":[{"type":"direct-tcp-v1","hostname":"relay","port":2},{"type":"tor","hostname":"x","port":3}]}
	]}`), &h); err != nil {
		t.Fatal(err)
	}
	s, _ := newPair(t, Options{Relay: "tcp:own:9", Listen: loopback}, Options{Listen: loopback})
	s.AddPeerHints(h)
	direct, relays := s.routes()
	if strings.Join(direct, " ") != "good:1" || strings.Join(relays, " ") != "own:9 relay:2" {
		t.Fatalf("routes = %v, %v", direct, relays)
	}
}

func TestParseRelay(t *testing.T) {
	for in, want := range map[string]string{
		"tcp:example.com:4001": "example.com:4001",
		"example.com:4001":     "example.com:4001",
		"tcp:[::1]:4001":       "[::1]:4001",
		"example.com":          "",
		"tcp::4001":            "",
		"tcp:h:0":              "",
		"tcp:h:99999":          "",
		"tcp:h:-1":             "",
	} {
		h, err := parseRelay(in)
		if (err == nil) != (want != "") || (err == nil && h.addr() != want) {
			t.Errorf("parseRelay(%q) = %v, %v", in, h, err)
		}
	}
}

func TestKeysDependOnRoleAndPurpose(t *testing.T) {
	s, r := newPair(t, Options{Listen: loopback}, Options{Listen: loopback})
	if !bytes.Equal(s.derive("transit_sender"), r.derive("transit_sender")) {
		t.Fatal("the sides disagree")
	}
	if bytes.Equal(s.derive("transit_record_sender_key"), s.derive("transit_record_receiver_key")) {
		t.Fatal("both directions use the same key")
	}
}
