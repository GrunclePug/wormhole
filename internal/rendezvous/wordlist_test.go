package rendezvous_test

import (
	"strings"
	"testing"

	"github.com/grunclepug/wormhole/internal/rendezvous"
)

func TestWordlistChooseWords(t *testing.T) {
	words, err := rendezvous.ChooseWords(2)
	if err != nil {
		t.Fatalf("ChooseWords(2) failed: %v", err)
	}
	parts := strings.Split(words, "-")
	if len(parts) != 2 {
		t.Fatalf("expected 2 words, got %d (%s)", len(parts), words)
	}

	// 1st word must be in OddWords, 2nd word must be in EvenWords
	foundOdd := false
	for _, w := range rendezvous.OddWords {
		if w == parts[0] {
			foundOdd = true
			break
		}
	}
	if !foundOdd {
		t.Fatalf("first word %q not found in OddWords", parts[0])
	}

	foundEven := false
	for _, w := range rendezvous.EvenWords {
		if w == parts[1] {
			foundEven = true
			break
		}
	}
	if !foundEven {
		t.Fatalf("second word %q not found in EvenWords", parts[1])
	}
}

func TestGenerateAndParseCode(t *testing.T) {
	code, err := rendezvous.GenerateCode("4", 2)
	if err != nil {
		t.Fatalf("GenerateCode failed: %v", err)
	}
	if !strings.HasPrefix(code, "4-") {
		t.Fatalf("expected code prefix 4-, got %s", code)
	}

	nameplate, password, err := rendezvous.ParseCode(code)
	if err != nil {
		t.Fatalf("ParseCode failed: %v", err)
	}
	if nameplate != "4" {
		t.Fatalf("expected nameplate 4, got %s", nameplate)
	}
	if password != code {
		t.Fatalf("expected password %s, got %s", code, password)
	}

	// Test zero-mode code
	np0, pass0, err := rendezvous.ParseCode("0-")
	if err != nil {
		t.Fatalf("ParseCode(0-) failed: %v", err)
	}
	if np0 != "0" || pass0 != "0-" {
		t.Fatalf("expected np=0 pass=0-, got np=%s pass=%s", np0, pass0)
	}

	// Test numeric code
	npNum, passNum, err := rendezvous.ParseCode("42")
	if err != nil {
		t.Fatalf("ParseCode(42) failed: %v", err)
	}
	if npNum != "42" || passNum != "42" {
		t.Fatalf("expected np=42 pass=42, got np=%s pass=%s", npNum, passNum)
	}

	// Test custom code with numeric prefix
	npPref, passPref, err := rendezvous.ParseCode("99-custom-secret")
	if err != nil {
		t.Fatalf("ParseCode(99-custom-secret) failed: %v", err)
	}
	if npPref != "99" || passPref != "99-custom-secret" {
		t.Fatalf("expected np=99 pass=99-custom-secret, got np=%s pass=%s", npPref, passPref)
	}

	// Test arbitrary string code (deterministic numeric hash)
	npStr, passStr, err := rendezvous.ParseCode("myservice")
	if err != nil {
		t.Fatalf("ParseCode(myservice) failed: %v", err)
	}
	if passStr != "myservice" {
		t.Fatalf("expected pass=myservice, got %s", passStr)
	}
	for _, r := range npStr {
		if r < '0' || r > '9' {
			t.Fatalf("expected numeric nameplate for myservice, got %s", npStr)
		}
	}
	// Verify determinism
	npStr2, _, _ := rendezvous.ParseCode("myservice")
	if npStr != npStr2 {
		t.Fatalf("expected deterministic nameplate %s, got %s", npStr, npStr2)
	}

	// Test empty code
	_, _, err = rendezvous.ParseCode("")
	if err == nil {
		t.Fatalf("expected error for empty code")
	}
	_, _, err = rendezvous.ParseCode("   ")
	if err == nil {
		t.Fatalf("expected error for whitespace code")
	}
}
