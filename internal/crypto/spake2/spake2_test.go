package spake2_test

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"testing"

	"filippo.io/edwards25519"
	"github.com/grunclepug/wormhole/internal/crypto/spake2"
)

func scalarFromInt(val int64) *edwards25519.Scalar {
	bi := big.NewInt(val)
	b := bi.Bytes()
	var leBytes [32]byte
	for j := 0; j < len(b); j++ {
		leBytes[j] = b[len(b)-1-j]
	}
	s, err := new(edwards25519.Scalar).SetCanonicalBytes(leBytes[:])
	if err != nil {
		panic(err)
	}
	return s
}

// TestPythonGoldenVector verifies bit-for-bit compatibility with python-spake2 reference output.
func TestPythonGoldenVector(t *testing.T) {
	pw := []byte("4-purple-accordion")
	appID := []byte("lothar.com/wormhole/text-or-file-xfer")

	sA, err := spake2.NewSPAKE2Symmetric(pw, appID)
	if err != nil {
		t.Fatalf("failed to create SPAKE2 A: %v", err)
	}
	sB, err := spake2.NewSPAKE2Symmetric(pw, appID)
	if err != nil {
		t.Fatalf("failed to create SPAKE2 B: %v", err)
	}

	xA := scalarFromInt(123456789)
	yB := scalarFromInt(987654321)

	msgA, err := sA.StartWithScalar(xA)
	if err != nil {
		t.Fatalf("A.StartWithScalar failed: %v", err)
	}
	msgB, err := sB.StartWithScalar(yB)
	if err != nil {
		t.Fatalf("B.StartWithScalar failed: %v", err)
	}

	expectedMsgAHex := "535400c5145d2e886bf02571a129641fc780dab40ac131568c803f0b5cf6a0606c"
	expectedMsgBHex := "53379430460a4f5eb176aa897cf3ac342dfa21ab37e3e67410d0738c6a22a59988"

	if hex.EncodeToString(msgA) != expectedMsgAHex {
		t.Fatalf("msgA mismatch: got %x, want %s", msgA, expectedMsgAHex)
	}
	if hex.EncodeToString(msgB) != expectedMsgBHex {
		t.Fatalf("msgB mismatch: got %x, want %s", msgB, expectedMsgBHex)
	}

	keyA, err := sA.Finish(msgB)
	if err != nil {
		t.Fatalf("A.Finish failed: %v", err)
	}
	keyB, err := sB.Finish(msgA)
	if err != nil {
		t.Fatalf("B.Finish failed: %v", err)
	}

	if !bytes.Equal(keyA, keyB) {
		t.Fatalf("keys do not match: A=%x, B=%x", keyA, keyB)
	}

	expectedKeyHex := "7ec2ff0846cac989dbf60cd74c43e463a07070dab7e7f0c81f15a5b994414b91"
	if hex.EncodeToString(keyA) != expectedKeyHex {
		t.Fatalf("key mismatch: got %x, want %s", keyA, expectedKeyHex)
	}

	verifierA, err := spake2.DeriveVerifier(keyA)
	if err != nil {
		t.Fatalf("DeriveVerifier failed: %v", err)
	}
	expectedVerifierHex := "fde140488a33d766d35ea57bb3f0a12605f6d7b1217771e5fee9efed8a062702"
	if hex.EncodeToString(verifierA) != expectedVerifierHex {
		t.Fatalf("verifier mismatch: got %x, want %s", verifierA, expectedVerifierHex)
	}
}

// TestExchangeSuccess verifies a normal randomized exchange succeeds.
func TestExchangeSuccess(t *testing.T) {
	pw := []byte("7-guitar-banjo")
	appID := []byte("lothar.com/wormhole/text-or-file-xfer")

	alice, err := spake2.NewSPAKE2Symmetric(pw, appID)
	if err != nil {
		t.Fatalf("NewSPAKE2Symmetric alice: %v", err)
	}
	bob, err := spake2.NewSPAKE2Symmetric(pw, appID)
	if err != nil {
		t.Fatalf("NewSPAKE2Symmetric bob: %v", err)
	}

	msgAlice, err := alice.Start()
	if err != nil {
		t.Fatalf("alice start: %v", err)
	}
	msgBob, err := bob.Start()
	if err != nil {
		t.Fatalf("bob start: %v", err)
	}

	keyAlice, err := alice.Finish(msgBob)
	if err != nil {
		t.Fatalf("alice finish: %v", err)
	}
	keyBob, err := bob.Finish(msgAlice)
	if err != nil {
		t.Fatalf("bob finish: %v", err)
	}

	if !bytes.Equal(keyAlice, keyBob) {
		t.Fatalf("keys differed: %x != %x", keyAlice, keyBob)
	}

	verifierAlice, err := spake2.DeriveVerifier(keyAlice)
	if err != nil {
		t.Fatalf("derive verifier alice: %v", err)
	}
	verifierBob, err := spake2.DeriveVerifier(keyBob)
	if err != nil {
		t.Fatalf("derive verifier bob: %v", err)
	}
	if !bytes.Equal(verifierAlice, verifierBob) {
		t.Fatalf("verifiers differed: %x != %x", verifierAlice, verifierBob)
	}
}

// TestExchangeWrongPassword verifies that different passwords yield different keys.
func TestExchangeWrongPassword(t *testing.T) {
	appID := []byte("lothar.com/wormhole/text-or-file-xfer")

	alice, _ := spake2.NewSPAKE2Symmetric([]byte("password123"), appID)
	bob, _ := spake2.NewSPAKE2Symmetric([]byte("password999"), appID)

	msgA, _ := alice.Start()
	msgB, _ := bob.Start()

	keyA, err := alice.Finish(msgB)
	if err != nil {
		t.Fatalf("alice finish: %v", err)
	}
	keyB, err := bob.Finish(msgA)
	if err != nil {
		t.Fatalf("bob finish: %v", err)
	}

	if bytes.Equal(keyA, keyB) {
		t.Fatalf("keys should not match for different passwords")
	}
}

// TestReflectionThwarted verifies reflection attacks are rejected.
func TestReflectionThwarted(t *testing.T) {
	pw := []byte("secret")
	appID := []byte("lothar.com/wormhole/text-or-file-xfer")

	s, _ := spake2.NewSPAKE2Symmetric(pw, appID)
	msg, err := s.Start()
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	_, err = s.Finish(msg)
	if err != spake2.ErrReflectionThwarted {
		t.Fatalf("expected ErrReflectionThwarted, got %v", err)
	}
}

// TestPhaseEncryption verifies EncryptPhase and DecryptPhase.
func TestPhaseEncryption(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}

	side := "abcdef01"
	phase := "version"
	phaseKey, err := spake2.DerivePhaseKey(key, side, phase)
	if err != nil {
		t.Fatalf("DerivePhaseKey: %v", err)
	}

	plaintext := []byte(`{"app_versions": {"foo": "1.0"}}`)
	ciphertext, err := spake2.EncryptPhase(phaseKey, plaintext)
	if err != nil {
		t.Fatalf("EncryptPhase: %v", err)
	}

	decrypted, err := spake2.DecryptPhase(phaseKey, ciphertext)
	if err != nil {
		t.Fatalf("DecryptPhase: %v", err)
	}

	if !bytes.Equal(decrypted, plaintext) {
		t.Fatalf("plaintext mismatch: %s != %s", decrypted, plaintext)
	}

	// Decryption with wrong key must fail
	wrongKey := make([]byte, 32)
	_, err = spake2.DecryptPhase(wrongKey, ciphertext)
	if err != spake2.ErrDecryptionFailed {
		t.Fatalf("expected ErrDecryptionFailed, got %v", err)
	}
}
