package spake2

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"testing"

	"filippo.io/edwards25519"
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

	sA, err := NewSPAKE2Symmetric(pw, appID)
	if err != nil {
		t.Fatalf("failed to create SPAKE2 A: %v", err)
	}
	sB, err := NewSPAKE2Symmetric(pw, appID)
	if err != nil {
		t.Fatalf("failed to create SPAKE2 B: %v", err)
	}

	xA := scalarFromInt(123456789)
	yB := scalarFromInt(987654321)

	msgA, err := sA.start(xA)
	if err != nil {
		t.Fatalf("A.start failed: %v", err)
	}
	msgB, err := sB.start(yB)
	if err != nil {
		t.Fatalf("B.start failed: %v", err)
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

	verifierA, err := DeriveVerifier(keyA)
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

	alice, err := NewSPAKE2Symmetric(pw, appID)
	if err != nil {
		t.Fatalf("NewSPAKE2Symmetric alice: %v", err)
	}
	bob, err := NewSPAKE2Symmetric(pw, appID)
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

	verifierAlice, err := DeriveVerifier(keyAlice)
	if err != nil {
		t.Fatalf("derive verifier alice: %v", err)
	}
	verifierBob, err := DeriveVerifier(keyBob)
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

	alice, _ := NewSPAKE2Symmetric([]byte("password123"), appID)
	bob, _ := NewSPAKE2Symmetric([]byte("password999"), appID)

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

	s, _ := NewSPAKE2Symmetric(pw, appID)
	msg, err := s.Start()
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	_, err = s.Finish(msg)
	if err != ErrReflectionThwarted {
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
	phaseKey, err := DerivePhaseKey(key, side, phase)
	if err != nil {
		t.Fatalf("DerivePhaseKey: %v", err)
	}

	plaintext := []byte(`{"app_versions": {"foo": "1.0"}}`)
	ciphertext, err := EncryptPhase(phaseKey, plaintext)
	if err != nil {
		t.Fatalf("EncryptPhase: %v", err)
	}

	decrypted, err := DecryptPhase(phaseKey, ciphertext)
	if err != nil {
		t.Fatalf("DecryptPhase: %v", err)
	}

	if !bytes.Equal(decrypted, plaintext) {
		t.Fatalf("plaintext mismatch: %s != %s", decrypted, plaintext)
	}

	// Decryption with wrong key must fail
	wrongKey := make([]byte, 32)
	_, err = DecryptPhase(wrongKey, ciphertext)
	if err != ErrDecryptionFailed {
		t.Fatalf("expected ErrDecryptionFailed, got %v", err)
	}
}

// TestFinishRejectsInvalidElements uses points that python-spake2 rejects too,
// except for the non-canonical one. Before the subgroup check, a peer could send small-order and mixed-order
// points and have them accepted.
func TestFinishRejectsInvalidElements(t *testing.T) {
	tests := map[string]string{
		"identity":      "0100000000000000000000000000000000000000000000000000000000000000",
		"order 2":       "ecffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
		"order 4":       "0000000000000000000000000000000000000000000000000000000000000000",
		"order 8":       "26e8958fc2b227b045c3f489f2ef98f0d5dfac05d3c63339b13802886d53fc05",
		"mixed order":   "9599999999999999999999999999999999999999999999999999999999999999",
		"non-canonical": "eeffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff7f",
		"off the curve": "0200000000000000000000000000000000000000000000000000000000000000",
	}
	for name, h := range tests {
		t.Run(name, func(t *testing.T) {
			s, err := NewSPAKE2Symmetric([]byte("4-foo-bar"), []byte("app"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Start(); err != nil {
				t.Fatal(err)
			}
			b, err := hex.DecodeString(h)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Finish(append([]byte{'S'}, b...)); !errors.Is(err, ErrInvalidPoint) {
				t.Fatalf("Finish = %v, want ErrInvalidPoint", err)
			}
		})
	}
}

func TestExchangeIsSingleUse(t *testing.T) {
	a, _ := NewSPAKE2Symmetric([]byte("pw"), []byte("app"))
	b, _ := NewSPAKE2Symmetric([]byte("pw"), []byte("app"))
	if _, err := a.Finish(make([]byte, 33)); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("Finish before Start = %v", err)
	}
	if _, err := a.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Start(); !errors.Is(err, ErrAlreadyStarted) {
		t.Fatalf("second Start = %v", err)
	}
	msg, _ := b.Start()
	if _, err := a.Finish(msg); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Finish(msg); !errors.Is(err, ErrAlreadyFinished) {
		t.Fatalf("second Finish = %v", err)
	}
}

func TestDecryptPhaseRejectsShortAndTampered(t *testing.T) {
	key := make([]byte, 32)
	if _, err := DecryptPhase(key, make([]byte, 39)); !errors.Is(err, ErrCiphertextTooShort) {
		t.Fatalf("short ciphertext = %v", err)
	}
	c, err := EncryptPhase(key, []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range c {
		bad := bytes.Clone(c)
		bad[i] ^= 1
		if _, err := DecryptPhase(key, bad); !errors.Is(err, ErrDecryptionFailed) {
			t.Fatalf("flipped bit in byte %d: %v", i, err)
		}
	}
}

// TestPythonDerivedKeys has what the reference client derives from the key
// 00 01 02 .. 1f. The side is part of a phase key, so that the relay can't pass
// off one side's message as the other's.
func TestPythonDerivedKeys(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	phaseKey := func(side, phase string) func() ([]byte, error) {
		return func() ([]byte, error) { return DerivePhaseKey(key, side, phase) }
	}
	for _, tt := range []struct {
		name   string
		derive func() ([]byte, error)
		want   string
	}{
		{"version", phaseKey("0123456789abcdef", "version"), "86eeb10906fe3c0acf6e399537e825557f3d4bdaba8ff955a28e47a3d3c0fd03"},
		{"phase 0", phaseKey("0123456789abcdef", "0"), "ce1d9b0c538d8bfa04069e5f98f773d9c9efbe797984cea809302fc456ec434e"},
		{"verifier", func() ([]byte, error) { return DeriveVerifier(key) }, "116c6e41d0faf2886a5b488079748585db2c4d6d151cca6c580055e1bd176459"},
	} {
		if got, err := tt.derive(); err != nil || hex.EncodeToString(got) != tt.want {
			t.Errorf("%s: got %x, %v; want %s", tt.name, got, err, tt.want)
		}
	}
}
