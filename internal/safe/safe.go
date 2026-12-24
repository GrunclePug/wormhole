// Package safe makes text from the peer safe to show on a terminal. Raw, it
// could move the cursor, rewrite what is already on the screen, or make the
// terminal type commands.
package safe

import (
	"fmt"
	"strings"
	"unicode"
)

// Text escapes everything that isn't printable, except newlines and tabs.
func Text(s string) string {
	return escape(s, "\n\t")
}

// Line is like Text for text that must stay on one line.
func Line(s string) string {
	return escape(s, "\t")
}

func escape(s, keep string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsGraphic(r), strings.ContainsRune(keep, r), r == '\u200d': // the joiner in emoji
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
