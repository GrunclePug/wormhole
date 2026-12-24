package safe

import "testing"

func TestText(t *testing.T) {
	tests := []struct{ in, text, line string }{
		{"plain, héllo, 日本", "plain, héllo, 日本", "plain, héllo, 日本"},
		{"a\nb\tc", "a\nb\tc", `a\nb` + "\tc"},
		{"\x1b]0;title\a", `\u{1b}]0;title\u{7}`, `\u{1b}]0;title\u{7}`},
		{"new\rold", `new\rold`, `new\rold`},
		{"\u009b2J", `\u{9b}2J`, `\u{9b}2J`},                    // one-byte CSI
		{"txt.\u202eexe", `txt.\u{202e}exe`, `txt.\u{202e}exe`}, // right-to-left override
		{"👩\u200d💻", "👩\u200d💻", "👩\u200d💻"},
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
