package rendezvous

import "encoding/json"

// DefaultRelayURL is the public mailbox server the reference client uses.
const DefaultRelayURL = "wss://relay.magic-wormhole.io/v1"

// DefaultAppID is the application ID of the reference file-transfer client.
const DefaultAppID = "lothar.com/wormhole/text-or-file-xfer"

// Client-to-server messages.

type bindMsg struct {
	Type  string `json:"type"`
	AppID string `json:"appid"`
	Side  string `json:"side"`
}

type allocateMsg struct {
	Type string `json:"type"`
}

type claimMsg struct {
	Type      string `json:"type"`
	Nameplate string `json:"nameplate"`
}

type releaseMsg struct {
	Type      string `json:"type"`
	Nameplate string `json:"nameplate"`
}

type openMsg struct {
	Type    string `json:"type"`
	Mailbox string `json:"mailbox"`
}

type addMsg struct {
	Type  string `json:"type"`
	Phase string `json:"phase"`
	Body  string `json:"body"` // hex
	ID    string `json:"id"`
}

type closeMsg struct {
	Type    string `json:"type"`
	Mailbox string `json:"mailbox,omitempty"`
	Mood    string `json:"mood"`
}

// serverMsg holds the fields this client uses from any server-to-client message.
type serverMsg struct {
	Type      string          `json:"type"`
	Welcome   json.RawMessage `json:"welcome"`
	Nameplate string          `json:"nameplate"`
	Mailbox   string          `json:"mailbox"`
	Side      string          `json:"side"`
	Phase     string          `json:"phase"`
	Body      string          `json:"body"` // hex
	Error     string          `json:"error"`
}

// peerMessage is one mailbox message from the other side.
type peerMessage struct {
	side string
	body string // hex
}

// cost estimates the memory that m takes up.
func (m peerMessage) cost() int { return 1024 + len(m.body) }

// pakePayload is the body of phase "pake".
type pakePayload struct {
	PakeV1 string `json:"pake_v1"` // hex
}

// versionPayload is the encrypted body of phase "version".
type versionPayload struct {
	AppVersions map[string]any `json:"app_versions"`
}
