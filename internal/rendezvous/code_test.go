package rendezvous

import (
	"slices"
	"strings"
	"testing"
)

func TestGenerateCode(t *testing.T) {
	for n := range 5 {
		code, err := GenerateCode("42", n)
		if n == 0 {
			if err == nil {
				t.Fatal("a code without words was accepted")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		parts := strings.Split(code, "-")
		if parts[0] != "42" || len(parts) != n+1 {
			t.Fatalf("code %q, want nameplate 42 and %d words", code, n)
		}
		for i, w := range parts[1:] {
			list := oddWords[:]
			if i%2 == 1 {
				list = evenWords[:]
			}
			if !slices.Contains(list, w) {
				t.Fatalf("word %d of %q is not from the expected list", i, code)
			}
		}
		if np, err := ParseCode(code); err != nil || np != "42" {
			t.Fatalf("ParseCode(%q) = %q, %v", code, np, err)
		}
	}
}

func TestWordlistHasNoDuplicates(t *testing.T) {
	for name, list := range map[string][256]string{"odd": oddWords, "even": evenWords} {
		seen := make(map[string]bool)
		for _, w := range list {
			if w == "" || seen[w] || strings.Contains(w, "-") {
				t.Errorf("%s list: bad word %q", name, w)
			}
			seen[w] = true
		}
	}
}

func TestParseCode(t *testing.T) {
	tests := []struct {
		code, nameplate string
		ok              bool
	}{
		{"4-purple-sausages", "4", true},
		{"99-custom-secret", "99", true},
		{"0-", "0", true},
		{"", "", false},
		{"   ", "", false},
		{"4 purple sausages", "", false},
		{" 4-purple-sausages", "", false},
		{"4-café", "4", true},
		{"4-cafe\u0301", "", false}, // the same to the eye, but not to the key exchange
		{"4-a\x1b[2J", "", false},
		// The relay would see the whole password.
		{"42", "", false},
		{"42-", "", false},
		// There is no nameplate to show the relay. One used to be computed
		// from the code, which gave away 13 bits of it.
		{"myservice", "", false},
		{"prod-deploy-2026", "", false},
	}
	for _, tt := range tests {
		np, err := ParseCode(tt.code)
		if (err == nil) != tt.ok || np != tt.nameplate {
			t.Errorf("ParseCode(%q) = %q, %v", tt.code, np, err)
		}
	}
}
