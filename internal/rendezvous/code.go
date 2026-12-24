package rendezvous

import (
	"crypto/rand"
	"errors"
	"strings"
	"unicode"
)

// ZeroCode is the reference client's "zero mode" code. It is public, so it
// protects nothing: anyone on the same relay can take part.
const ZeroCode = "0-"

var errBadCode = errors.New(`a code is a number, a dash and a password, like "4-purple-sausages"`)

// GenerateCode returns a code for nameplate with numWords random words, eight
// bits each. Like the reference client, it alternates between the word lists.
func GenerateCode(nameplate string, numWords int) (string, error) {
	if numWords < 1 {
		return "", errors.New("a code needs at least one word")
	}
	picks := make([]byte, numWords)
	rand.Read(picks) // never fails: crypto/rand aborts the program instead

	var b strings.Builder
	b.WriteString(nameplate)
	for i, n := range picks {
		b.WriteByte('-')
		if i%2 == 0 {
			b.WriteString(oddWords[n])
		} else {
			b.WriteString(evenWords[n])
		}
	}
	return b.String(), nil
}

// ParseCode checks a code and returns its nameplate. The nameplate is the part
// the relay sees, so it must stand apart from the password: a code without a
// number has no nameplate, and deriving one from the password would tell the
// relay something about it.
func ParseCode(code string) (nameplate string, err error) {
	if code == ZeroCode {
		return "0", nil
	}
	nameplate, password, ok := strings.Cut(code, "-")
	if !ok || !isNameplate(nameplate) || password == "" {
		return "", errBadCode
	}
	for _, r := range password {
		switch {
		case !unicode.IsGraphic(r) || unicode.IsSpace(r):
			return "", errBadCode
		case unicode.IsMark(r):
			// The two sides could type the same text in different ways, which
			// would make it a different password.
			return "", errors.New("a code can't have combining characters")
		}
	}
	return nameplate, nil
}

func isNameplate(s string) bool {
	return s != "" && len(s) <= 40 && strings.Trim(s, "0123456789") == ""
}
