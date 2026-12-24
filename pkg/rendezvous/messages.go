package rendezvous

import (
	"encoding/json"
)

// DefaultRelayURL is the canonical public Mailbox relay server.
const DefaultRelayURL = "wss://relay.magic-wormhole.io/v1"

// DefaultAppID is the canonical application ID for the text-or-file transfer CLI.
const DefaultAppID = "lothar.com/wormhole/text-or-file-xfer"

// BaseMessage represents any message with a "type" field.
type BaseMessage struct {
	Type string `json:"type"`
}

// Client-to-Server messages:

type BindMsg struct {
	Type  string `json:"type"`
	AppID string `json:"appid"`
	Side  string `json:"side"`
}

func NewBindMsg(appID, side string) BindMsg {
	return BindMsg{
		Type:  "bind",
		AppID: appID,
		Side:  side,
	}
}

type AllocateMsg struct {
	Type string `json:"type"`
}

type ClaimMsg struct {
	Type      string `json:"type"`
	Nameplate string `json:"nameplate"`
}

type ReleaseMsg struct {
	Type      string `json:"type"`
	Nameplate string `json:"nameplate,omitempty"`
}

type OpenMsg struct {
	Type    string `json:"type"`
	Mailbox string `json:"mailbox"`
}

type AddMsg struct {
	Type  string `json:"type"`
	Phase string `json:"phase"`
	Body  string `json:"body"` // hex-encoded body
	ID    string `json:"id,omitempty"`
}

type CloseMsg struct {
	Type    string `json:"type"`
	Mailbox string `json:"mailbox,omitempty"`
	Mood    string `json:"mood,omitempty"`
}

type PingMsg struct {
	Type string `json:"type"`
	Ping int    `json:"ping"`
}

// Server-to-Client messages:

type WelcomeMsg struct {
	Type    string         `json:"type"`
	Welcome map[string]any `json:"welcome"`
}

type AllocatedMsg struct {
	Type      string `json:"type"`
	Nameplate string `json:"nameplate"`
}

type ClaimedMsg struct {
	Type    string `json:"type"`
	Mailbox string `json:"mailbox"`
}

type ReleasedMsg struct {
	Type string `json:"type"`
}

type MessageMsg struct {
	Type  string `json:"type"`
	Side  string `json:"side"`
	Phase string `json:"phase"`
	Body  string `json:"body"` // hex-encoded body
	ID    string `json:"id"`
}

type ClosedMsg struct {
	Type string `json:"type"`
}

type AckMsg struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type PongMsg struct {
	Type string `json:"type"`
	Pong int    `json:"pong"`
}

type ErrorMsg struct {
	Type  string          `json:"type"`
	Error string          `json:"error"`
	Orig  json.RawMessage `json:"orig,omitempty"`
}

// PakePayload is the body payload exchanged during phase "pake".
type PakePayload struct {
	PakeV1 string `json:"pake_v1"` // hex-encoded SPAKE2 message
}

// VersionPayload is the decrypted body payload exchanged during phase "version".
type VersionPayload struct {
	AppVersions map[string]any `json:"app_versions,omitempty"`
}
