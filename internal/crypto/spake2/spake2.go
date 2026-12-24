// Package spake2 implements the symmetric SPAKE2 exchange and the key
// derivation that Magic Wormhole clients use, bit-compatible with
// python-spake2 (https://github.com/warner/python-spake2).
package spake2

import (
	"bytes"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"

	"filippo.io/edwards25519"
)

// orderL is the order of the Ed25519 prime-order subgroup:
// 2^252 + 27742317777372353535851937790883648493.
var orderL, _ = new(big.Int).SetString("7237005577332262213973186563042994240857116359379907606001950938285454250989", 10)

// pointSHex is the "S" blinding point of python-spake2's Ed25519 parameter set.
const pointSHex = "6f00dae87c1be1a73b5922ef431cd8f57879569c222d22b1cd71e8546ab8e6f1"

const (
	elementSize = 32
	sideByte    = 'S' // marks a message of the symmetric variant
)

var (
	ErrReflectionThwarted = errors.New("spake2: received our own message back")
	ErrBadMessageFormat   = errors.New("spake2: malformed message")
	ErrInvalidPoint       = errors.New("spake2: not a valid group element")
	ErrAlreadyStarted     = errors.New("spake2: exchange already started")
	ErrNotStarted         = errors.New("spake2: exchange not started")
	ErrAlreadyFinished    = errors.New("spake2: exchange already finished")
)

func pointS() *edwards25519.Point {
	b, err := hex.DecodeString(pointSHex)
	if err != nil {
		panic(err)
	}
	p, err := new(edwards25519.Point).SetBytes(b)
	if err != nil {
		panic(err)
	}
	return p
}

// passwordToScalar maps a password to a scalar the way python-spake2 does:
// 48 bytes of HKDF-SHA256 output, read as a big-endian integer mod L.
func passwordToScalar(password []byte) (*edwards25519.Scalar, error) {
	buf, err := hkdf.Key(sha256.New, password, nil, "SPAKE2 pw", elementSize+16)
	if err != nil {
		return nil, fmt.Errorf("deriving password scalar: %w", err)
	}
	i := new(big.Int).SetBytes(buf)
	i.Mod(i, orderL)

	var le [elementSize]byte
	i.FillBytes(le[:])
	for a, b := 0, len(le)-1; a < b; a, b = a+1, b-1 {
		le[a], le[b] = le[b], le[a]
	}
	return new(edwards25519.Scalar).SetCanonicalBytes(le[:])
}

// decodeElement parses a peer's group element. It accepts only the canonical
// encoding of a point in the prime-order subgroup other than the identity.
// SetBytes on its own also accepts small-order and mixed-order points, which
// python-spake2 rejects.
func decodeElement(b []byte) (*edwards25519.Point, error) {
	p, err := new(edwards25519.Point).SetBytes(b)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidPoint, err)
	}
	if !bytes.Equal(p.Bytes(), b) {
		return nil, fmt.Errorf("%w: non-canonical encoding", ErrInvalidPoint)
	}
	identity := edwards25519.NewIdentityPoint()
	if p.Equal(identity) == 1 {
		return nil, fmt.Errorf("%w: identity", ErrInvalidPoint)
	}

	// L*p must be the identity. L itself reduces to zero as a scalar, so
	// compute (L-1)*p + p instead.
	one, err := new(edwards25519.Scalar).SetCanonicalBytes(append([]byte{1}, make([]byte, elementSize-1)...))
	if err != nil {
		return nil, err
	}
	lp := new(edwards25519.Point).ScalarMult(new(edwards25519.Scalar).Negate(one), p)
	if lp.Add(lp, p).Equal(identity) != 1 {
		return nil, fmt.Errorf("%w: not in the prime-order subgroup", ErrInvalidPoint)
	}
	return p, nil
}

// SPAKE2 is one side of a symmetric exchange. It is good for a single run.
type SPAKE2 struct {
	password    []byte
	idSymmetric []byte
	pwScalar    *edwards25519.Scalar
	xyScalar    *edwards25519.Scalar
	outboundMsg []byte // without the side byte
	finished    bool
}

// NewSPAKE2Symmetric prepares an exchange over password, bound to idSymmetric.
func NewSPAKE2Symmetric(password, idSymmetric []byte) (*SPAKE2, error) {
	pwScalar, err := passwordToScalar(password)
	if err != nil {
		return nil, err
	}
	return &SPAKE2{
		password:    bytes.Clone(password),
		idSymmetric: bytes.Clone(idSymmetric),
		pwScalar:    pwScalar,
	}, nil
}

// Start picks a random secret and returns the message to send to the peer.
func (s *SPAKE2) Start() ([]byte, error) {
	var uniform [64]byte
	if _, err := rand.Read(uniform[:]); err != nil {
		return nil, fmt.Errorf("generating random scalar: %w", err)
	}
	x, err := new(edwards25519.Scalar).SetUniformBytes(uniform[:])
	if err != nil {
		return nil, fmt.Errorf("generating random scalar: %w", err)
	}
	return s.start(x)
}

func (s *SPAKE2) start(x *edwards25519.Scalar) ([]byte, error) {
	if s.xyScalar != nil {
		return nil, ErrAlreadyStarted
	}
	s.xyScalar = x

	// X* = x*B + pw*S
	msg := new(edwards25519.Point).ScalarBaseMult(x)
	msg.Add(msg, new(edwards25519.Point).ScalarMult(s.pwScalar, pointS()))
	s.outboundMsg = msg.Bytes()
	return append([]byte{sideByte}, s.outboundMsg...), nil
}

// Finish processes the peer's message and returns the 32-byte shared key. The
// key is only as good as the peer's knowledge of the password: callers must
// confirm it before trusting it.
func (s *SPAKE2) Finish(inbound []byte) ([]byte, error) {
	if s.xyScalar == nil {
		return nil, ErrNotStarted
	}
	if s.finished {
		return nil, ErrAlreadyFinished
	}
	s.finished = true

	if len(inbound) != 1+elementSize || inbound[0] != sideByte {
		return nil, ErrBadMessageFormat
	}
	inboundMsg := inbound[1:]
	if bytes.Equal(inboundMsg, s.outboundMsg) {
		return nil, ErrReflectionThwarted
	}
	peer, err := decodeElement(inboundMsg)
	if err != nil {
		return nil, err
	}

	// K = x * (Y* - pw*S)
	k := new(edwards25519.Point).ScalarMult(s.pwScalar, pointS())
	k.Subtract(peer, k)
	k.ScalarMult(s.xyScalar, k)

	// key = H(H(pw) || H(id) || min(X*, Y*) || max(X*, Y*) || K)
	first, second := s.outboundMsg, inboundMsg
	if bytes.Compare(first, second) > 0 {
		first, second = second, first
	}
	pwHash := sha256.Sum256(s.password)
	idHash := sha256.Sum256(s.idSymmetric)
	h := sha256.New()
	h.Write(pwHash[:])
	h.Write(idHash[:])
	h.Write(first)
	h.Write(second)
	h.Write(k.Bytes())
	return h.Sum(nil), nil
}
