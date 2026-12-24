package transit

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// DefaultTransitRelay is the standard magic-wormhole public transit relay.
const DefaultTransitRelay = "tcp:transit.magic-wormhole.io:4001"

// Ability represents a supported transit connection mode.
type Ability struct {
	Type string `json:"type"`
}

// DirectTCPHint represents an endpoint for direct TCP connections.
type DirectTCPHint struct {
	Type     string  `json:"type"`
	Hostname string  `json:"hostname"`
	Port     int     `json:"port"`
	Priority float64 `json:"priority,omitempty"`
}

// RelayV1Hint represents connection hints for a transit relay.
type RelayV1Hint struct {
	Type  string          `json:"type"`
	Hints []DirectTCPHint `json:"hints"`
}

// TransitMsg is exchanged over the Wormhole channel to negotiate transit.
type TransitMsg struct {
	Abilities []Ability `json:"abilities-v1"`
	Hints     []any     `json:"hints-v1"`
}

// StandardAbilities returns standard transit capabilities.
func StandardAbilities() []Ability {
	return []Ability{
		{Type: "direct-tcp-v1"},
		{Type: "relay-v1"},
	}
}

// ParseTransitRelay parses relay strings like "tcp:host:port" or "host:port".
func ParseTransitRelay(relay string) (string, int, error) {
	s := strings.TrimPrefix(relay, "tcp:")
	host, portStr, err := net.SplitHostPort(s)
	if err != nil {
		return "", 0, fmt.Errorf("parsing transit relay %q: %w", relay, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return "", 0, fmt.Errorf("invalid port %q: %w", portStr, err)
	}
	return host, port, nil
}

// GetLocalAddresses finds all local non-loopback IPv4/IPv6 addresses,
// falling back to 127.0.0.1 if none are found.
func GetLocalAddresses() []string {
	var addrs []string
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 {
				continue
			}
			ias, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, ia := range ias {
				var ip net.IP
				switch v := ia.(type) {
				case *net.IPNet:
					ip = v.IP
				case *net.IPAddr:
					ip = v.IP
				}
				if ip == nil || ip.IsLoopback() {
					continue
				}
				// Prefer IPv4
				if ip.To4() != nil {
					addrs = append(addrs, ip.String())
				}
			}
		}
	}

	hasLoopback := false
	for _, a := range addrs {
		if a == "127.0.0.1" {
			hasLoopback = true
			break
		}
	}
	if !hasLoopback {
		addrs = append(addrs, "127.0.0.1")
	}
	return addrs
}
