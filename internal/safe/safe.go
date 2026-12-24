// Package safe makes text from the peer safe to show on a terminal. Raw, it
// could move the cursor, rewrite what is already on the screen, or make the
// terminal type commands.
package safe

import (
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Text escapes everything that isn't printable, except newlines and tabs.
func Text(s string) string {
	return escape(s, "\n\t")
}

// Line is like Text for text that must stay on one line.
func Line(s string) string {
	return escape(s, "\t")
}

// Writer applies Text to everything on its way to W.
type Writer struct {
	W    io.Writer
	rest []byte // the start of a character that has not arrived in full
}

func (w *Writer) Write(p []byte) (int, error) {
	data := append(w.rest, p...)
	end := len(data)
	for i := max(0, end-utf8.UTFMax+1); i < end; i++ {
		if utf8.RuneStart(data[i]) && !utf8.FullRune(data[i:]) {
			end = i
		}
	}
	if _, err := io.WriteString(w.W, Text(string(data[:end]))); err != nil {
		return 0, err
	}
	w.rest = data[end:]
	return len(p), nil
}

func escape(s, keep string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsGraphic(r), strings.ContainsRune(keep, r), r == '\u200c', r == '\u200d':
			// The last two shape emoji, and words in some languages.
			b.WriteRune(r)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\n':
			b.WriteString(`\n`)
		default:
			fmt.Fprintf(&b, `\u{%x}`, r)
		}
	}
	return b.String()
}
