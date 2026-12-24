package rendezvous

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/grunclepug/wormhole/internal/crypto/spake2"
)

var (
	ErrWrongPassword = errors.New("wormhole: bad password or key verification failed")
	ErrNoKeyYet      = errors.New("wormhole: key has not been established yet")
)

// Session represents an established or in-progress Wormhole session.
type Session struct {
	client    *Client
	sp        *spake2.SPAKE2
	mailbox   string
	nameplate string
	code      string
	peerSide  string

	key      []byte
	verifier []byte

	mu            sync.Mutex
	outboundPhase int
	inboundPhase  int
}

// NewSenderSession initiates a Wormhole session for a sender, allocating a nameplate and code.
func NewSenderSession(ctx context.Context, relayURL, appID string, numWords int) (*Session, string, error) {
	if numWords <= 0 {
		numWords = 2
	}
	client := NewClient(relayURL, appID, "")
	if err := client.Connect(ctx); err != nil {
		return nil, "", fmt.Errorf("connecting to relay: %w", err)
	}

	nameplate, err := client.Allocate(ctx)
	if err != nil {
		_ = client.Close(ctx, "", "errory")
		return nil, "", fmt.Errorf("allocating nameplate: %w", err)
	}

	code, err := GenerateCode(nameplate, numWords)
	if err != nil {
		_ = client.Close(ctx, "", "errory")
		return nil, "", fmt.Errorf("generating code: %w", err)
	}

	sp, err := spake2.NewSPAKE2Symmetric([]byte(code), []byte(client.AppID()))
	if err != nil {
		_ = client.Close(ctx, "", "errory")
		return nil, "", fmt.Errorf("initializing spake2: %w", err)
	}

	mailbox, err := client.Claim(ctx, nameplate)
	if err != nil {
		_ = client.Close(ctx, "", "errory")
		return nil, "", fmt.Errorf("claiming nameplate: %w", err)
	}

	if err := client.Open(ctx, mailbox); err != nil {
		_ = client.Close(ctx, mailbox, "errory")
		return nil, "", fmt.Errorf("opening mailbox: %w", err)
	}

	// Generate and send our PAKE message
	pakeMsg, err := sp.Start()
	if err != nil {
		_ = client.Close(ctx, mailbox, "errory")
		return nil, "", fmt.Errorf("spake2 start: %w", err)
	}

	pakePayload, err := json.Marshal(PakePayload{PakeV1: hex.EncodeToString(pakeMsg)})
	if err != nil {
		_ = client.Close(ctx, mailbox, "errory")
		return nil, "", err
	}

	if err := client.Add(ctx, "pake", pakePayload); err != nil {
		_ = client.Close(ctx, mailbox, "errory")
		return nil, "", fmt.Errorf("sending pake: %w", err)
	}

	sess := &Session{
		client:    client,
		sp:        sp,
		mailbox:   mailbox,
		nameplate: nameplate,
		code:      code,
	}

	return sess, code, nil
}

// NewSessionWithCode initiates a Wormhole session with a predetermined code (manual code or zero-mode).
func NewSessionWithCode(ctx context.Context, relayURL, appID, code string) (*Session, error) {
	nameplate, password, err := ParseCode(code)
	if err != nil {
		return nil, fmt.Errorf("parsing code: %w", err)
	}

	client := NewClient(relayURL, appID, "")
	if err := client.Connect(ctx); err != nil {
		return nil, fmt.Errorf("connecting to relay: %w", err)
	}

	sp, err := spake2.NewSPAKE2Symmetric([]byte(password), []byte(client.AppID()))
	if err != nil {
		_ = client.Close(ctx, "", "errory")
		return nil, fmt.Errorf("initializing spake2: %w", err)
	}

	mailbox, err := client.Claim(ctx, nameplate)
	if err != nil {
		_ = client.Close(ctx, "", "errory")
		return nil, fmt.Errorf("claiming nameplate: %w", err)
	}

	if err := client.Open(ctx, mailbox); err != nil {
		_ = client.Close(ctx, mailbox, "errory")
		return nil, fmt.Errorf("opening mailbox: %w", err)
	}

	pakeMsg, err := sp.Start()
	if err != nil {
		_ = client.Close(ctx, mailbox, "errory")
		return nil, fmt.Errorf("spake2 start: %w", err)
	}

	pakePayload, err := json.Marshal(PakePayload{PakeV1: hex.EncodeToString(pakeMsg)})
	if err != nil {
		_ = client.Close(ctx, mailbox, "errory")
		return nil, err
	}

	if err := client.Add(ctx, "pake", pakePayload); err != nil {
		_ = client.Close(ctx, mailbox, "errory")
		return nil, fmt.Errorf("sending pake: %w", err)
	}

	sess := &Session{
		client:    client,
		sp:        sp,
		mailbox:   mailbox,
		nameplate: nameplate,
		code:      code,
	}

	return sess, nil
}

// NewReceiverSession initiates a Wormhole session for a receiver using an existing code.
func NewReceiverSession(ctx context.Context, relayURL, appID, code string) (*Session, error) {
	return NewSessionWithCode(ctx, relayURL, appID, code)
}

// EstablishKey completes the SPAKE2 exchange and verifies the shared key via the "version" phase.
// It returns (sharedKey, verifier, error).
func (s *Session) EstablishKey(ctx context.Context) ([]byte, []byte, error) {
	// Wait for peer's PAKE message
	peerPakeMsg, err := s.client.WaitForPhase(ctx, "pake")
	if err != nil {
		_ = s.client.Close(ctx, s.mailbox, "errory")
		return nil, nil, fmt.Errorf("waiting for peer pake: %w", err)
	}

	// Peer has connected and claimed the mailbox; release nameplate for reuse.
	s.releaseNameplate(ctx)

	peerPakeBody, err := hex.DecodeString(peerPakeMsg.Body)
	if err != nil {
		_ = s.client.Close(ctx, s.mailbox, "scary")
		return nil, nil, fmt.Errorf("decoding peer pake body: %w", err)
	}

	var payload PakePayload
	if err := json.Unmarshal(peerPakeBody, &payload); err != nil {
		_ = s.client.Close(ctx, s.mailbox, "scary")
		return nil, nil, fmt.Errorf("parsing peer pake payload: %w", err)
	}

	peerPakeBytes, err := hex.DecodeString(payload.PakeV1)
	if err != nil {
		_ = s.client.Close(ctx, s.mailbox, "scary")
		return nil, nil, fmt.Errorf("decoding pake_v1 hex: %w", err)
	}

	key, err := s.sp.Finish(peerPakeBytes)
	if err != nil {
		_ = s.client.Close(ctx, s.mailbox, "scary")
		return nil, nil, fmt.Errorf("%w: %v", ErrWrongPassword, err)
	}
	s.key = key

	verifier, err := spake2.DeriveVerifier(key)
	if err != nil {
		return nil, nil, err
	}
	s.verifier = verifier

	// Send encrypted version message
	ourVersionPhaseKey, err := spake2.DerivePhaseKey(key, s.client.Side(), "version")
	if err != nil {
		return nil, nil, err
	}
	versionPlaintext, _ := json.Marshal(VersionPayload{
		AppVersions: map[string]any{},
	})
	encryptedVersion, err := spake2.EncryptPhase(ourVersionPhaseKey, versionPlaintext)
	if err != nil {
		return nil, nil, err
	}
	if err := s.client.Add(ctx, "version", encryptedVersion); err != nil {
		return nil, nil, fmt.Errorf("sending version: %w", err)
	}

	// Wait for peer's version message to confirm shared key
	peerVersionMsg, err := s.client.WaitForPhase(ctx, "version")
	if err != nil {
		_ = s.client.Close(ctx, s.mailbox, "errory")
		return nil, nil, fmt.Errorf("waiting for peer version: %w", err)
	}

	s.peerSide = peerVersionMsg.Side
	peerVersionPhaseKey, err := spake2.DerivePhaseKey(key, s.peerSide, "version")
	if err != nil {
		return nil, nil, err
	}

	peerVersionCiphertext, err := hex.DecodeString(peerVersionMsg.Body)
	if err != nil {
		_ = s.client.Close(ctx, s.mailbox, "scary")
		return nil, nil, fmt.Errorf("decoding peer version: %w", err)
	}

	_, err = spake2.DecryptPhase(peerVersionPhaseKey, peerVersionCiphertext)
	if err != nil {
		_ = s.client.Close(ctx, s.mailbox, "scary")
		return nil, nil, fmt.Errorf("%w (version decryption failed): %v", ErrWrongPassword, err)
	}

	return s.key, s.verifier, nil
}

// DeriveKey derives a sub-key from the session key.
func (s *Session) DeriveKey(purpose string, length int) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key == nil {
		return nil, ErrNoKeyYet
	}
	return spake2.DeriveKey(s.key, []byte(purpose), length)
}

// Verifier returns the derived verifier bytes.
func (s *Session) Verifier() []byte {
	return s.verifier
}

// Side returns our side.
func (s *Session) Side() string {
	return s.client.Side()
}

// PeerSide returns the peer's side once confirmed.
func (s *Session) PeerSide() string {
	return s.peerSide
}

// SendAppMessage sends an encrypted application message on the next numeric phase.
func (s *Session) SendAppMessage(ctx context.Context, plaintext []byte) error {
	s.mu.Lock()
	phase := fmt.Sprintf("%d", s.outboundPhase)
	s.outboundPhase++
	key := s.key
	s.mu.Unlock()

	if key == nil {
		return ErrNoKeyYet
	}

	phaseKey, err := spake2.DerivePhaseKey(key, s.client.Side(), phase)
	if err != nil {
		return err
	}

	encrypted, err := spake2.EncryptPhase(phaseKey, plaintext)
	if err != nil {
		return err
	}

	return s.client.Add(ctx, phase, encrypted)
}

// ReceiveAppMessage receives and decrypts the next numeric application message in order.
func (s *Session) ReceiveAppMessage(ctx context.Context) ([]byte, error) {
	s.mu.Lock()
	phase := fmt.Sprintf("%d", s.inboundPhase)
	s.inboundPhase++
	key := s.key
	peerSide := s.peerSide
	s.mu.Unlock()

	if key == nil {
		return nil, ErrNoKeyYet
	}

	msg, err := s.client.WaitForPhase(ctx, phase)
	if err != nil {
		return nil, err
	}

	bodyBytes, err := hex.DecodeString(msg.Body)
	if err != nil {
		return nil, fmt.Errorf("decoding app message body: %w", err)
	}

	phaseKey, err := spake2.DerivePhaseKey(key, peerSide, phase)
	if err != nil {
		return nil, err
	}

	plaintext, err := spake2.DecryptPhase(phaseKey, bodyBytes)
	if err != nil {
		return nil, fmt.Errorf("decrypting app message (phase %s): %w", phase, err)
	}

	return plaintext, nil
}

func (s *Session) releaseNameplate(ctx context.Context) {
	s.mu.Lock()
	np := s.nameplate
	s.nameplate = ""
	s.mu.Unlock()

	if np != "" {
		_ = s.client.Release(ctx, np)
	}
}

// Close closes the session mailbox and underlying connection.
func (s *Session) Close(ctx context.Context, mood string) error {
	s.releaseNameplate(ctx)
	return s.client.Close(ctx, s.mailbox, mood)
}
