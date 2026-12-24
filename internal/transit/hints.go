package transit

import (
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
)

// DefaultRelay is the public transit relay the reference client uses.
const DefaultRelay = "tcp:transit.magic-wormhole.io:4001"

const (
	typeDirect = "direct-tcp-v1"
	typeRelay  = "relay-v1"

	// maxHints bounds how many of the peer's hints we act on, and maxHint how
	// long one may be.
	maxHints = 64
	maxHint  = 8 << 10
)

type ability struct {
	Type string `json:"type"`
}

// address is where to reach a client or a relay.
type address struct {
	Type     string  `json:"type"`
	Hostname string  `json:"hostname,omitempty"`
	Port     int     `json:"port,omitempty"`
	Priority float64 `json:"priority,omitempty"`
}

// hint says where a client can be reached: either at a direct TCP address, or
// through a relay, which has addresses of its own in Hints.
type hint struct {
	address
	Hints []address `json:"hints,omitempty"`
}

func (a address) addr() string {
	return net.JoinHostPort(a.Hostname, strconv.Itoa(a.Port))
}

func (a address) usable() bool {
	return a.Type == typeDirect && a.Hostname != "" && a.Port > 0 && a.Port < 1<<16
}

// Hints is the message in which each side tells the other how to reach it.
// Clients may list kinds of hints we don't know, so they are parsed one by one.
type Hints struct {
	Abilities []ability         `json:"abilities-v1"`
	Hints     []json.RawMessage `json:"hints-v1"`
}

// Trim returns a copy of h to keep, with only those hints that we act on.
func (h Hints) Trim() (trimmed Hints) {
	for _, raw := range h.Hints {
		if len(raw) <= maxHint && len(trimmed.Hints) < maxHints {
			trimmed.Hints = append(trimmed.Hints, raw)
		}
	}
	return trimmed
}

// CheckRelay reports what is wrong with a relay address, if anything.
func CheckRelay(relay string) error {
	_, err := parseRelay(relay)
	return err
}

// parseRelay parses a relay address such as "tcp:host:port" or "host:port".
func parseRelay(relay string) (address, error) {
	host, portStr, err := net.SplitHostPort(strings.TrimPrefix(relay, "tcp:"))
	if err != nil {
		return address{}, fmt.Errorf("transit relay %q: %w", relay, err)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || port == 0 || host == "" {
		return address{}, fmt.Errorf("transit relay %q: want tcp:<host>:<port>", relay)
	}
	return address{Type: typeDirect, Hostname: host, Port: int(port)}, nil
}

// localAddresses returns this machine's IPv4 addresses. Loopback only counts
// when there is nothing else.
func localAddresses() []string {
	var addrs []string
	ifaceAddrs, err := net.InterfaceAddrs()
	if err == nil {
		for _, a := range ifaceAddrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
				addrs = append(addrs, n.IP.String())
			}
		}
	}
	if len(addrs) == 0 {
		addrs = append(addrs, "127.0.0.1")
	}
	return addrs
}
