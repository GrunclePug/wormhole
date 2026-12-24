package safe

import (
	"strings"
	"testing"
)

func TestText(t *testing.T) {
	tests := []struct{ in, text, line string }{
		{"plain, héllo, 日本", "plain, héllo, 日本", "plain, héllo, 日本"},
		{"a\nb\tc", "a\nb\tc", `a\nb` + "\tc"},
		{"\x1b]0;title\a", `\u{1b}]0;title\u{7}`, `\u{1b}]0;title\u{7}`},
		{"new\rold", `new\rold`, `new\rold`},
		{"\u009b2J", `\u{9b}2J`, `\u{9b}2J`},                    // one-byte CSI
		{"txt.\u202eexe", `txt.\u{202e}exe`, `txt.\u{202e}exe`}, // right-to-left override
		{"👩\u200d💻", "👩\u200d💻", "👩\u200d💻"},
		{"نمی\u200cخواهم", "نمی\u200cخواهم", "نمی\u200cخواهم"},
		{"bad \xff utf8", "bad \ufffd utf8", "bad \ufffd utf8"},
	}
	for _, tt := range tests {
		if got := Text(tt.in); got != tt.text {
			t.Errorf("Text(%q) = %q, want %q", tt.in, got, tt.text)
		}
		if got := Line(tt.in); got != tt.line {
			t.Errorf("Line(%q) = %q, want %q", tt.in, got, tt.line)
		}
	}
}

// TestWriter cuts the text in every place, also within a character.
func TestWriter(t *testing.T) {
	const in, want = "日本 \x1b[2J é\r\n", `日本 \u{1b}[2J é\r` + "\n"
	for i := range len(in) + 1 {
		var out strings.Builder
		w := &Writer{W: &out}
		for _, part := range []string{in[:i], in[i:]} {
			if n, err := w.Write([]byte(part)); n != len(part) || err != nil {
				t.Fatalf("Write = %d, %v", n, err)
			}
		}
		if out.String() != want {
			t.Errorf("cut at %d: got %q", i, out.String())
		}
	}
}
