package spake2

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"

	"golang.org/x/crypto/hkdf"
	"golang.org/x/crypto/nacl/secretbox"
)

var (
	ErrCiphertextTooShort = errors.New("spake2: ciphertext too short for nonce and MAC")
	ErrDecryptionFailed   = errors.New("spake2: decryption failed (bad key or corrupt ciphertext)")
)

// DeriveKey implements HKDF-SHA256 derivation matching python-spake2 / magic-wormhole:
// HKDF(skm, outlen, salt=None, CTXinfo=purpose).
func DeriveKey(key []byte, purpose []byte, length int) ([]byte, error) {
	h := hkdf.New(sha256.New, key, nil, purpose)
	out := make([]byte, length)
	if _, err := io.ReadFull(h, out); err != nil {
		return nil, fmt.Errorf("hkdf derive key failed: %w", err)
	}
	return out, nil
}

// DerivePhaseKey derives the symmetric key for a specific (side, phase) pair:
// purpose = b"wormhole:phase:" + sha256(side) + sha256(phase)
func DerivePhaseKey(key []byte, side string, phase string) ([]byte, error) {
	sideHash := sha256.Sum256([]byte(side))
	phaseHash := sha256.Sum256([]byte(phase))
	purpose := make([]byte, 0, len("wormhole:phase:")+32+32)
	purpose = append(purpose, []byte("wormhole:phase:")...)
	purpose = append(purpose, sideHash[:]...)
	purpose = append(purpose, phaseHash[:]...)
	return DeriveKey(key, purpose, 32)
}

// DeriveVerifier derives the confirmation verifier string (32 bytes):
// purpose = b"wormhole:verifier"
func DeriveVerifier(key []byte) ([]byte, error) {
	return DeriveKey(key, []byte("wormhole:verifier"), 32)
}

// DeriveTransitKey derives the 32-byte transit key for bulk file transfers:
// purpose = to_bytes(appID + "/transit-key")
func DeriveTransitKey(key []byte, appID string) ([]byte, error) {
	purpose := []byte(appID + "/transit-key")
	return DeriveKey(key, purpose, 32)
}

// EncryptPhase encrypts plaintext using NaCl SecretBox with a random 24-byte nonce.
// The nonce is prepended to the returned ciphertext.
func EncryptPhase(phaseKey []byte, plaintext []byte) ([]byte, error) {
	if len(phaseKey) != 32 {
		return nil, fmt.Errorf("phase key must be 32 bytes, got %d", len(phaseKey))
	}
	var keyArr [32]byte
	copy(keyArr[:], phaseKey)

	var nonce [24]byte
	if _, err := io.ReadFull(rand.Reader, nonce[:]); err != nil {
		return nil, fmt.Errorf("generating random nonce: %w", err)
	}

	// secretbox.Seal appends ciphertext + MAC to the provided buffer
	encrypted := secretbox.Seal(nonce[:], plaintext, &nonce, &keyArr)
	return encrypted, nil
}

// DecryptPhase decrypts a ciphertext prepended with a 24-byte nonce using NaCl SecretBox.
func DecryptPhase(phaseKey []byte, encrypted []byte) ([]byte, error) {
	if len(phaseKey) != 32 {
		return nil, fmt.Errorf("phase key must be 32 bytes, got %d", len(phaseKey))
	}
	if len(encrypted) < 24+secretbox.Overhead {
		return nil, ErrCiphertextTooShort
	}

	var keyArr [32]byte
	copy(keyArr[:], phaseKey)

	var nonce [24]byte
	copy(nonce[:], encrypted[:24])
	box := encrypted[24:]

	decrypted, ok := secretbox.Open(nil, box, &nonce, &keyArr)
	if !ok {
		return nil, ErrDecryptionFailed
	}
	return decrypted, nil
}
