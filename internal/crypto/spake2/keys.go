package spake2

import (
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"

	"golang.org/x/crypto/nacl/secretbox"
)

const (
	keySize   = 32
	nonceSize = 24
)

var (
	ErrCiphertextTooShort = errors.New("spake2: ciphertext too short")
	ErrDecryptionFailed   = errors.New("spake2: decryption failed")
)

// DeriveKey derives a sub-key of the given length for one purpose, using
// HKDF-SHA256 without a salt.
func DeriveKey(key []byte, purpose string, length int) ([]byte, error) {
	out, err := hkdf.Key(sha256.New, key, nil, purpose, length)
	if err != nil {
		return nil, fmt.Errorf("deriving key: %w", err)
	}
	return out, nil
}

// DerivePhaseKey derives the key that one side uses for one mailbox phase.
func DerivePhaseKey(key []byte, side, phase string) ([]byte, error) {
	sideHash := sha256.Sum256([]byte(side))
	phaseHash := sha256.Sum256([]byte(phase))
	return DeriveKey(key, "wormhole:phase:"+string(sideHash[:])+string(phaseHash[:]), keySize)
}

// DeriveVerifier derives the value that both users can compare out of band.
func DeriveVerifier(key []byte) ([]byte, error) {
	return DeriveKey(key, "wormhole:verifier", keySize)
}

// EncryptPhase seals plaintext with NaCl secretbox under a random nonce, which
// it puts in front of the result.
func EncryptPhase(phaseKey, plaintext []byte) ([]byte, error) {
	if len(phaseKey) != keySize {
		return nil, fmt.Errorf("spake2: phase key must be %d bytes, got %d", keySize, len(phaseKey))
	}
	var nonce [nonceSize]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, fmt.Errorf("generating nonce: %w", err)
	}
	return secretbox.Seal(nonce[:], plaintext, &nonce, (*[keySize]byte)(phaseKey)), nil
}

// DecryptPhase opens a message sealed by EncryptPhase.
func DecryptPhase(phaseKey, encrypted []byte) ([]byte, error) {
	if len(phaseKey) != keySize {
		return nil, fmt.Errorf("spake2: phase key must be %d bytes, got %d", keySize, len(phaseKey))
	}
	if len(encrypted) < nonceSize+secretbox.Overhead {
		return nil, ErrCiphertextTooShort
	}
	plaintext, ok := secretbox.Open(nil, encrypted[nonceSize:], (*[nonceSize]byte)(encrypted), (*[keySize]byte)(phaseKey))
	if !ok {
		return nil, ErrDecryptionFailed
	}
	return plaintext, nil
}
