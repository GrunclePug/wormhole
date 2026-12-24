package spake2

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"

	"filippo.io/edwards25519"
	"golang.org/x/crypto/hkdf"
)

// Subgroup order L for Ed25519: 2^252 + 27742317777372353535851937790883648493
var orderL, _ = new(big.Int).SetString("7237005577332262213973186563042994240857116359379907606001950938285454250989", 10)

// Standard generator points used in python-spake2 Ed25519Group
const (
	SHex = "6f00dae87c1be1a73b5922ef431cd8f57879569c222d22b1cd71e8546ab8e6f1"
	MHex = "15cfd18e385952982b6a8f8c7854963b58e34388c8e6dae891db756481a02312"
	NHex = "f04f2e7eb734b2a8f8b472eaf9c3c632576ac64aea650b496a8a20ff00e583c3"
)

var (
	ErrReflectionThwarted = errors.New("spake2: reflection attack detected (received own message)")
	ErrBadMessageFormat   = errors.New("spake2: invalid message format or side prefix")
	ErrInvalidPoint       = errors.New("spake2: point is not on curve or in prime-order subgroup")
	ErrAlreadyStarted     = errors.New("spake2: start() already called")
	ErrNotStarted         = errors.New("spake2: start() not called yet")
	ErrAlreadyFinished    = errors.New("spake2: finish() already called")
)

// PointS returns the fixed arbitrary generator point S for symmetric SPAKE2.
func PointS() *edwards25519.Point {
	b, err := hex.DecodeString(SHex)
	if err != nil {
		panic(err)
	}
	p, err := new(edwards25519.Point).SetBytes(b)
	if err != nil {
		panic(err)
	}
	return p
}

// PasswordToScalar derives a scalar in [0, L) from a password byte slice
// using the oversized HKDF derivation matching python-spake2.
func PasswordToScalar(password []byte) (*edwards25519.Scalar, error) {
	// oversized = hkdf_sha256(pw, 32+16, salt="", info="SPAKE2 pw")
	h := hkdf.New(sha256.New, password, nil, []byte("SPAKE2 pw"))
	buf := make([]byte, 48)
	if _, err := io.ReadFull(h, buf); err != nil {
		return nil, fmt.Errorf("hkdf failed: %w", err)
	}

	// Python: i = int(hexlify(buf), 16) % L (big-endian 48 bytes mod L)
	i := new(big.Int).SetBytes(buf)
	i.Mod(i, orderL)

	// Convert big.Int to 32 bytes little-endian for edwards25519.Scalar
	var leBytes [32]byte
	b := i.Bytes()
	for j := 0; j < len(b); j++ {
		leBytes[j] = b[len(b)-1-j]
	}

	scalar, err := new(edwards25519.Scalar).SetCanonicalBytes(leBytes[:])
	if err != nil {
		return nil, fmt.Errorf("setting canonical scalar: %w", err)
	}
	return scalar, nil
}

// SPAKE2 represents one side of a SPAKE2 symmetric key exchange.
type SPAKE2 struct {
	password    []byte
	idSymmetric []byte
	pwScalar    *edwards25519.Scalar
	xyScalar    *edwards25519.Scalar
	outboundMsg []byte // 32 bytes (without 'S' prefix)
	started     bool
	finished    bool
}

// NewSPAKE2Symmetric creates a new SPAKE2 instance for symmetric exchange.
func NewSPAKE2Symmetric(password, idSymmetric []byte) (*SPAKE2, error) {
	pwScalar, err := PasswordToScalar(password)
	if err != nil {
		return nil, err
	}
	return &SPAKE2{
		password:    bytes.Clone(password),
		idSymmetric: bytes.Clone(idSymmetric),
		pwScalar:    pwScalar,
	}, nil
}

// Start initiates the exchange, generating a random private scalar x and returning
// the 33-byte outbound message ('S' + 32-byte point).
func (s *SPAKE2) Start() ([]byte, error) {
	if s.started {
		return nil, ErrAlreadyStarted
	}
	s.started = true

	// Generate random uniform scalar x in [0, L)
	var uniformBytes [64]byte
	if _, err := io.ReadFull(rand.Reader, uniformBytes[:]); err != nil {
		return nil, fmt.Errorf("generating random scalar: %w", err)
	}
	xyScalar, err := new(edwards25519.Scalar).SetUniformBytes(uniformBytes[:])
	if err != nil {
		return nil, fmt.Errorf("scalar set uniform bytes: %w", err)
	}
	s.xyScalar = xyScalar

	// Compute X* = x*Base + pwScalar*S
	X := new(edwards25519.Point).ScalarBaseMult(s.xyScalar)
	pwBlinding := new(edwards25519.Point).ScalarMult(s.pwScalar, PointS())
	xStar := new(edwards25519.Point).Add(X, pwBlinding)

	s.outboundMsg = xStar.Bytes()

	msg := make([]byte, 1+len(s.outboundMsg))
	msg[0] = 'S'
	copy(msg[1:], s.outboundMsg)
	return msg, nil
}

// StartWithScalar is a helper for deterministic testing with a specified scalar.
func (s *SPAKE2) StartWithScalar(x *edwards25519.Scalar) ([]byte, error) {
	if s.started {
		return nil, ErrAlreadyStarted
	}
	s.started = true
	s.xyScalar = x

	X := new(edwards25519.Point).ScalarBaseMult(s.xyScalar)
	pwBlinding := new(edwards25519.Point).ScalarMult(s.pwScalar, PointS())
	xStar := new(edwards25519.Point).Add(X, pwBlinding)

	s.outboundMsg = xStar.Bytes()

	msg := make([]byte, 1+len(s.outboundMsg))
	msg[0] = 'S'
	copy(msg[1:], s.outboundMsg)
	return msg, nil
}

// Finish processes the peer's 33-byte message and computes the 32-byte shared key.
func (s *SPAKE2) Finish(inbound []byte) ([]byte, error) {
	if !s.started {
		return nil, ErrNotStarted
	}
	if s.finished {
		return nil, ErrAlreadyFinished
	}
	s.finished = true

	if len(inbound) != 33 || inbound[0] != 'S' {
		return nil, ErrBadMessageFormat
	}
	inboundMsg := inbound[1:]

	if bytes.Equal(inboundMsg, s.outboundMsg) {
		return nil, ErrReflectionThwarted
	}

	inboundPoint, err := new(edwards25519.Point).SetBytes(inboundMsg)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidPoint, err)
	}

	// K = x * (inboundPoint - pwScalar*S)
	negPwScalar := new(edwards25519.Scalar).Negate(s.pwScalar)
	pwUnblinding := new(edwards25519.Point).ScalarMult(negPwScalar, PointS())

	kElem := new(edwards25519.Point).Add(inboundPoint, pwUnblinding)
	kElem.ScalarMult(s.xyScalar, kElem)
	kBytes := kElem.Bytes()

	// Finalize SPAKE2 Symmetric:
	// msgs = sorted([msg1, msg2])
	// transcript = sha256(pw) + sha256(idSymmetric) + first_msg + second_msg + K_bytes
	// key = sha256(transcript)
	msgs := [][]byte{s.outboundMsg, inboundMsg}
	if bytes.Compare(msgs[0], msgs[1]) > 0 {
		msgs[0], msgs[1] = msgs[1], msgs[0]
	}

	pwHash := sha256.Sum256(s.password)
	idHash := sha256.Sum256(s.idSymmetric)

	h := sha256.New()
	h.Write(pwHash[:])
	h.Write(idHash[:])
	h.Write(msgs[0])
	h.Write(msgs[1])
	h.Write(kBytes)
	key := h.Sum(nil)

	return key, nil
}
