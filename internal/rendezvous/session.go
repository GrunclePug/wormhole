package rendezvous

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/grunclepug/wormhole/internal/crypto/spake2"
)

// MaxMessage is the largest application message SendAppMessage accepts.
// Anything bigger belongs in a transit connection.
const MaxMessage = 4 << 20

var (
	ErrWrongCode = errors.New("the codes don't match: one side mistyped it, or someone else tried to guess it. Start again with a new code")
	ErrNoKeyYet  = errors.New("the key has not been established yet")
	ErrTooLarge  = fmt.Errorf("message is larger than %d MiB", MaxMessage>>20)
)

// The moods a session can close with. They are for the server's statistics.
const (
	MoodHappy  = "happy"
	MoodErrory = "errory"
	MoodScary  = "scary"
)

// releaseDelay is how long we keep the nameplate once the peer is there. The
// public server takes its time over every command, and does one after another,
// so an earlier release would hold up the first messages. A much later one
// would leave the code taken if we are killed before it.
var releaseDelay = 500 * time.Millisecond // a variable for the tests

// Session is one wormhole: a mailbox shared with a single peer, and, once
// EstablishKey has succeeded, the key shared with them.
type Session struct {
	client  *client
	spake   *spake2.SPAKE2
	mailbox string

	mu        sync.Mutex
	nameplate string // empty once released
	key       []byte

	sendMu   sync.Mutex // keeps phases in order on the wire
	outbound int
	inbound  int

	closeOnce sync.Once
}

// NewSession allocates a nameplate and starts a session with a new code of
// numWords words.
func NewSession(ctx context.Context, relayURL, appID string, numWords int) (*Session, string, error) {
	c := newClient(relayURL, appID)
	if err := c.connect(ctx); err != nil {
		return nil, "", err
	}
	nameplate, err := c.allocate(ctx)
	if err != nil {
		c.abort()
		return nil, "", fmt.Errorf("allocating a code: %w", err)
	}
	code, err := GenerateCode(nameplate, numWords)
	if err != nil {
		c.close(ctx, nameplate, "", MoodErrory)
		return nil, "", err
	}
	s, err := start(ctx, c, nameplate, code)
	if err != nil {
		return nil, "", err
	}
	return s, code, nil
}

// NewSessionWithCode starts a session with a code both sides already know.
func NewSessionWithCode(ctx context.Context, relayURL, appID, code string) (*Session, error) {
	nameplate, err := ParseCode(code)
	if err != nil {
		return nil, err
	}
	c := newClient(relayURL, appID)
	if err := c.connect(ctx); err != nil {
		return nil, err
	}
	return start(ctx, c, nameplate, code)
}

// start claims the nameplate, opens its mailbox and sends our half of the key
// exchange.
func start(ctx context.Context, c *client, nameplate, code string) (_ *Session, err error) {
	var mailbox string
	defer func() {
		if err != nil {
			c.close(ctx, nameplate, mailbox, MoodErrory)
		}
	}()

	// The whole code, nameplate included, is the password.
	spake, err := spake2.NewSPAKE2Symmetric([]byte(code), []byte(c.appID))
	if err != nil {
		return nil, err
	}
	pake, err := spake.Start()
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(pakePayload{PakeV1: hex.EncodeToString(pake)})
	if err != nil {
		return nil, err
	}

	mailbox, err = c.claim(ctx, nameplate)
	if err != nil {
		return nil, fmt.Errorf("claiming the code: %w", err)
	}
	if err := c.open(ctx, mailbox); err != nil {
		return nil, fmt.Errorf("opening the mailbox: %w", err)
	}
	if err := c.add(ctx, "pake", payload); err != nil {
		return nil, fmt.Errorf("sending the key exchange: %w", err)
	}
	return &Session{client: c, spake: spake, mailbox: mailbox, nameplate: nameplate}, nil
}

// EstablishKey waits for the peer, completes the key exchange, and checks that
// the peer derived the same key. It returns the verifier, which the two users
// can compare to rule out an attacker who guessed the code. On failure it
// closes the session.
func (s *Session) EstablishKey(ctx context.Context) (verifier []byte, err error) {
	mood := MoodErrory
	defer func() {
		if err != nil {
			s.Close(ctx, mood)
		}
	}()

	_, body, err := s.client.receive(ctx, "pake")
	if err != nil {
		return nil, fmt.Errorf("waiting for the other side: %w", err)
	}

	// Both sides hold the mailbox now, so the nameplate can be reused.
	time.AfterFunc(releaseDelay, func() {
		if nameplate := s.takeNameplate(); nameplate != "" {
			// It can only fail if the connection is lost, which others notice.
			_ = s.client.release(context.WithoutCancel(ctx), nameplate)
		}
	})

	mood = MoodScary
	var payload pakePayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("parsing the key exchange: %w", err)
	}
	peerPake, err := hex.DecodeString(payload.PakeV1)
	if err != nil {
		return nil, fmt.Errorf("parsing the key exchange: %w", err)
	}
	key, err := s.spake.Finish(peerPake)
	if err != nil {
		return nil, err
	}

	// Prove we know the key, and have the peer do the same. Nothing derived
	// from the key is used before this.
	version, err := json.Marshal(versionPayload{AppVersions: map[string]any{}})
	if err != nil {
		return nil, err
	}
	if err := s.sendPhase(ctx, key, "version", version); err != nil {
		return nil, fmt.Errorf("confirming the key: %w", err)
	}
	if _, err := s.receivePhase(ctx, key, "version"); err != nil {
		if errors.Is(err, spake2.ErrDecryptionFailed) || errors.Is(err, spake2.ErrCiphertextTooShort) {
			return nil, ErrWrongCode
		}
		mood = MoodErrory
		return nil, fmt.Errorf("waiting for the other side to confirm the key: %w", err)
	}

	verifier, err = spake2.DeriveVerifier(key)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.key = key
	s.mu.Unlock()
	return verifier, nil
}

// takeNameplate returns the nameplate for the caller to release, or nothing if
// someone else already has.
func (s *Session) takeNameplate() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	nameplate := s.nameplate
	s.nameplate = ""
	return nameplate
}

func (s *Session) sendPhase(ctx context.Context, key []byte, phase string, plaintext []byte) error {
	phaseKey, err := spake2.DerivePhaseKey(key, s.client.side, phase)
	if err != nil {
		return err
	}
	sealed, err := spake2.EncryptPhase(phaseKey, plaintext)
	if err != nil {
		return err
	}
	return s.client.add(ctx, phase, sealed)
}

func (s *Session) receivePhase(ctx context.Context, key []byte, phase string) ([]byte, error) {
	// The side comes from the server, but it is part of the key derivation, so
	// a message only opens under the side that sealed it. client.receive never
	// returns our own side, which rules out reflected messages.
	side, sealed, err := s.client.receive(ctx, phase)
	if err != nil {
		return nil, err
	}
	phaseKey, err := spake2.DerivePhaseKey(key, side, phase)
	if err != nil {
		return nil, err
	}
	return spake2.DecryptPhase(phaseKey, sealed)
}

// DeriveKey derives a sub-key of the session key for one purpose.
func (s *Session) DeriveKey(purpose string, length int) ([]byte, error) {
	key, err := s.sessionKey()
	if err != nil {
		return nil, err
	}
	return spake2.DeriveKey(key, purpose, length)
}

func (s *Session) sessionKey() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key == nil {
		return nil, ErrNoKeyYet
	}
	return s.key, nil
}

// SendAppMessage encrypts and sends the next message to the peer.
func (s *Session) SendAppMessage(ctx context.Context, plaintext []byte) error {
	if len(plaintext) > MaxMessage {
		return ErrTooLarge
	}
	key, err := s.sessionKey()
	if err != nil {
		return err
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	phase := strconv.Itoa(s.outbound)
	s.outbound++
	return s.sendPhase(ctx, key, phase, plaintext)
}

// Flush waits until the server has everything we sent. Until then, Close could
// cut it off. ReceiveAppMessage has to keep up with the peer in the meantime.
func (s *Session) Flush(ctx context.Context) error { return s.client.flush(ctx) }

// ReceiveAppMessage returns the peer's next message, in the order they sent
// them. It is not safe for concurrent use.
func (s *Session) ReceiveAppMessage(ctx context.Context) ([]byte, error) {
	key, err := s.sessionKey()
	if err != nil {
		return nil, err
	}
	plaintext, err := s.receivePhase(ctx, key, strconv.Itoa(s.inbound))
	if err != nil {
		return nil, err
	}
	s.inbound++
	return plaintext, nil
}

// Watch reads the peer's messages while the caller does something else. The
// context it returns ends with the error that check returns for one of them. If
// the connection to the server is lost, it just stops. The caller must call
// stop before using ReceiveAppMessage again.
func (s *Session) Watch(ctx context.Context, check func(data []byte) error) (watched context.Context, stop func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			data, err := s.ReceiveAppMessage(ctx)
			if err != nil {
				return
			}
			if err := check(data); err != nil {
				cancel(err)
				return
			}
		}
	}()
	return ctx, func() { cancel(nil); <-done }
}

// Close ends the session. It works after ctx is cancelled, returns within a
// few seconds even if the server is gone, and does nothing the second time.
func (s *Session) Close(ctx context.Context, mood string) {
	s.closeOnce.Do(func() {
		s.client.close(ctx, s.takeNameplate(), s.mailbox, mood)
	})
}
