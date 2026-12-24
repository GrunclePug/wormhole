package transit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/hkdf"
)

type Role string

const (
	RoleSender   Role = "sender"
	RoleReceiver Role = "receiver"
)

// Transit coordinates direct and relay connection negotiation.
type Transit struct {
	role       Role
	transitKey []byte
	side       string
	relayAddr  string

	listener     net.Listener
	listenerPort int

	senderToken   []byte
	receiverToken []byte
	relayToken    []byte

	senderRecordKey   []byte
	receiverRecordKey []byte

	ourDirectHints []DirectTCPHint
	peerHints      []any

	mu          sync.Mutex
	hasWinner   bool
	winningConn net.Conn
}

// NewTransit creates a new Transit instance.
func NewTransit(role Role, transitKey []byte, side string, relayAddr string) (*Transit, error) {
	if len(transitKey) != 32 {
		return nil, errors.New("transit: key must be 32 bytes")
	}
	if relayAddr == "" {
		relayAddr = DefaultTransitRelay
	}

	t := &Transit{
		role:       role,
		transitKey: bytes.Clone(transitKey),
		side:       side,
		relayAddr:  relayAddr,
	}

	// Derive secondary keys
	t.senderToken = hkdfDerive(t.transitKey, []byte("transit_sender"), 32)
	t.receiverToken = hkdfDerive(t.transitKey, []byte("transit_receiver"), 32)
	t.relayToken = hkdfDerive(t.transitKey, []byte("transit_relay_token"), 32)

	t.senderRecordKey = hkdfDerive(t.transitKey, []byte("transit_record_sender_key"), 32)
	t.receiverRecordKey = hkdfDerive(t.transitKey, []byte("transit_record_receiver_key"), 32)

	return t, nil
}

func hkdfDerive(secret, info []byte, length int) []byte {
	h := hkdf.New(sha256.New, secret, nil, info)
	out := make([]byte, length)
	_, _ = io.ReadFull(h, out)
	return out
}

// StartListener starts listening for inbound direct connections on an ephemeral port.
func (t *Transit) StartListener() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	l, err := net.Listen("tcp", ":0")
	if err != nil {
		return fmt.Errorf("starting transit direct listener: %w", err)
	}
	t.listener = l
	t.listenerPort = l.Addr().(*net.TCPAddr).Port

	addrs := GetLocalAddresses()
	for _, ip := range addrs {
		t.ourDirectHints = append(t.ourDirectHints, DirectTCPHint{
			Type:     "direct-tcp-v1",
			Hostname: ip,
			Port:     t.listenerPort,
			Priority: 0.0,
		})
	}
	return nil
}

// CloseListener stops the local TCP listener if active.
func (t *Transit) CloseListener() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.listener != nil {
		_ = t.listener.Close()
		t.listener = nil
	}
}

// GetConnectionHints returns our abilities and hints dictionary to send across the Wormhole.
func (t *Transit) GetConnectionHints() TransitMsg {
	t.mu.Lock()
	defer t.mu.Unlock()

	var hints []any
	for _, dh := range t.ourDirectHints {
		hints = append(hints, dh)
	}

	// Add relay hint
	host, port, err := ParseTransitRelay(t.relayAddr)
	if err == nil {
		hints = append(hints, RelayV1Hint{
			Type: "relay-v1",
			Hints: []DirectTCPHint{
				{
					Type:     "direct-tcp-v1",
					Hostname: host,
					Port:     port,
					Priority: 0.0,
				},
			},
		})
	}

	return TransitMsg{
		Abilities: StandardAbilities(),
		Hints:     hints,
	}
}

// AddPeerHints saves the peer's hints received over the Wormhole channel.
func (t *Transit) AddPeerHints(hints []any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.peerHints = append(t.peerHints, hints...)
}

// Connect attempts direct and relay connections concurrently, returning the winning RecordPipe.
func (t *Transit) Connect(ctx context.Context) (*RecordPipe, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	defer t.CloseListener()

	winnerChan := make(chan net.Conn, 1)
	errChan := make(chan error, 16)
	var activeRoutines sync.WaitGroup

	// 1. Inbound listener acceptor
	t.mu.Lock()
	l := t.listener
	t.mu.Unlock()

	if l != nil {
		activeRoutines.Add(1)
		go func() {
			defer activeRoutines.Done()
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				activeRoutines.Add(1)
				go func(c net.Conn) {
					defer activeRoutines.Done()
					t.negotiateCandidate(ctx, c, false, winnerChan, errChan)
				}(conn)
			}
		}()
	}

	// 2. Parse peer direct hints and relay hints
	var directEndpoints []string
	var relayEndpoints []string

	t.mu.Lock()
	for _, h := range t.peerHints {
		switch v := h.(type) {
		case DirectTCPHint:
			if v.Hostname != "" && v.Port > 0 {
				directEndpoints = append(directEndpoints, net.JoinHostPort(v.Hostname, fmt.Sprintf("%d", v.Port)))
			}
		case RelayV1Hint:
			for _, sh := range v.Hints {
				if sh.Hostname != "" && sh.Port > 0 {
					relayEndpoints = append(relayEndpoints, net.JoinHostPort(sh.Hostname, fmt.Sprintf("%d", sh.Port)))
				}
			}
		case map[string]any:
			hType, _ := v["type"].(string)
			if hType == "direct-tcp-v1" {
				host, _ := v["hostname"].(string)
				var port int
				if p, ok := v["port"].(float64); ok {
					port = int(p)
				} else if p, ok := v["port"].(int); ok {
					port = p
				}
				if host != "" && port > 0 {
					directEndpoints = append(directEndpoints, net.JoinHostPort(host, fmt.Sprintf("%d", port)))
				}
			} else if hType == "relay-v1" {
				if subHints, ok := v["hints"].([]any); ok {
					for _, sh := range subHints {
						if sm, ok := sh.(map[string]any); ok {
							host, _ := sm["hostname"].(string)
							var port int
							if p, ok := sm["port"].(float64); ok {
								port = int(p)
							} else if p, ok := sm["port"].(int); ok {
								port = p
							}
							if host != "" && port > 0 {
								relayEndpoints = append(relayEndpoints, net.JoinHostPort(host, fmt.Sprintf("%d", port)))
							}
						}
					}
				}
			}
		}
	}
	// Fallback: also try locally configured relay
	if len(relayEndpoints) == 0 && t.relayAddr != "" {
		host, port, err := ParseTransitRelay(t.relayAddr)
		if err == nil {
			relayEndpoints = append(relayEndpoints, net.JoinHostPort(host, fmt.Sprintf("%d", port)))
		}
	}
	t.mu.Unlock()

	// 3. Launch direct outbound contenders
	for _, endpoint := range directEndpoints {
		activeRoutines.Add(1)
		go func(target string) {
			defer activeRoutines.Done()
			var d net.Dialer
			conn, err := d.DialContext(ctx, "tcp", target)
			if err != nil {
				return
			}
			t.negotiateCandidate(ctx, conn, false, winnerChan, errChan)
		}(endpoint)
	}

	// 4. Launch relay outbound contenders (delayed if direct hints exist)
	relayDelay := time.Duration(0)
	if len(directEndpoints) > 0 {
		relayDelay = 2 * time.Second
	}

	for _, endpoint := range relayEndpoints {
		activeRoutines.Add(1)
		go func(target string) {
			defer activeRoutines.Done()
			select {
			case <-time.After(relayDelay):
			case <-ctx.Done():
				return
			}
			var d net.Dialer
			conn, err := d.DialContext(ctx, "tcp", target)
			if err != nil {
				return
			}
			t.negotiateCandidate(ctx, conn, true, winnerChan, errChan)
		}(endpoint)
	}

	select {
	case winningConn := <-winnerChan:
		cancel() // cancel contenders
		var sendKey, receiveKey []byte
		if t.role == RoleSender {
			sendKey = t.senderRecordKey
			receiveKey = t.receiverRecordKey
		} else {
			sendKey = t.receiverRecordKey
			receiveKey = t.senderRecordKey
		}
		return NewRecordPipe(winningConn, sendKey, receiveKey)

	case <-time.After(30 * time.Second):
		return nil, errors.New("transit: connection timed out (no direct or relay connection succeeded)")

	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *Transit) negotiateCandidate(ctx context.Context, conn net.Conn, isRelay bool, winnerChan chan net.Conn, errChan chan error) {
	defer func() {
		t.mu.Lock()
		isWinner := (t.winningConn == conn)
		t.mu.Unlock()
		if !isWinner {
			_ = conn.Close()
		}
	}()

	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))

	// Step 1: Relay handshake if relay
	if isRelay {
		relayHandshake := fmt.Sprintf("please relay %x for side %s\n", t.relayToken, t.side)
		if _, err := io.WriteString(conn, relayHandshake); err != nil {
			return
		}
		var okBuf [3]byte
		if _, err := io.ReadFull(conn, okBuf[:]); err != nil || string(okBuf[:]) != "ok\n" {
			return
		}
	}

	// Step 2: Sender / Receiver handshake
	senderHandshake := fmt.Sprintf("transit sender %x ready\n\n", t.senderToken)
	receiverHandshake := fmt.Sprintf("transit receiver %x ready\n\n", t.receiverToken)

	if t.role == RoleSender {
		// Sender sends senderHandshake
		if _, err := io.WriteString(conn, senderHandshake); err != nil {
			return
		}
		// Expect receiverHandshake
		expected := []byte(receiverHandshake)
		received := make([]byte, len(expected))
		if _, err := io.ReadFull(conn, received); err != nil || !bytes.Equal(received, expected) {
			return
		}

		// First to reach here wins!
		t.mu.Lock()
		if !t.hasWinner {
			t.hasWinner = true
			t.winningConn = conn
			t.mu.Unlock()

			// Send "go\n"
			if _, err := io.WriteString(conn, "go\n"); err != nil {
				return
			}
			_ = conn.SetDeadline(time.Time{}) // Clear deadline for payload transfer
			select {
			case winnerChan <- conn:
			default:
			}
		} else {
			t.mu.Unlock()
			_, _ = io.WriteString(conn, "nevermind\n")
		}

	} else {
		// Receiver sends receiverHandshake
		if _, err := io.WriteString(conn, receiverHandshake); err != nil {
			return
		}
		// Expect senderHandshake
		expected := []byte(senderHandshake)
		received := make([]byte, len(expected))
		if _, err := io.ReadFull(conn, received); err != nil || !bytes.Equal(received, expected) {
			return
		}

		// Read decision from sender: "go\n"
		var goBuf [3]byte
		if _, err := io.ReadFull(conn, goBuf[:]); err != nil || string(goBuf[:]) != "go\n" {
			return
		}

		t.mu.Lock()
		if !t.hasWinner {
			t.hasWinner = true
			t.winningConn = conn
			t.mu.Unlock()

			_ = conn.SetDeadline(time.Time{}) // Clear deadline for payload transfer
			select {
			case winnerChan <- conn:
			default:
			}
		}
	}
}
