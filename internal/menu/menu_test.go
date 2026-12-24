package menu

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func testTree() *Item {
	return &Item{Title: "Menu", Summary: "Top", Items: []*Item{
		{Title: "Send", Summary: "Submenu", Help: "Help for sending", Items: []*Item{
			{Title: "File", Summary: "A file with a summary that is much too long for a narrow terminal", Help: strings.Repeat("A long line of help that needs to be wrapped somewhere.\n  indented\n", 20),
				Args: []string{"send"}, Fields: []Field{
					{Label: "Path", Required: true, Path: true},
					{Label: "Code", Hint: "optional", Flag: "--code"},
					{Label: "QR", YesNo: true, Flag: "--qr"},
				}},
			{Title: "Nothing to ask", Args: []string{"plain"}},
		}},
		{Title: "Relay", Args: []string{"relay"}, Fields: []Field{{Label: "Host", Default: "127.0.0.1", Flag: "--host"}}},
	}}
}

// session plays keys to the menu, one string per read, and records what it does.
type session struct {
	keys   []string
	screen strings.Builder
	raw    int
	ran    [][]string
	copied []string
}

func (s *session) Read(p []byte) (int, error) {
	if len(s.keys) == 0 {
		return 0, io.EOF
	}
	n := copy(p, s.keys[0])
	s.keys = s.keys[1:]
	return n, nil
}

func play(t *testing.T, runErr error, keys ...string) *session {
	t.Helper()
	t.Setenv("HOME", "/home/someone")
	s := &session{keys: keys}
	err := Run(testTree(), Terminal{
		In:   s,
		Out:  &s.screen,
		Size: func() (int, int) { return 80, 24 },
		Raw:  func() (func(), error) { s.raw++; return func() { s.raw-- }, nil },
	}, Actions{
		Program: "wormhole",
		Quote:   func(args []string) string { return strings.Join(args, "|") },
		Run: func(args []string) error {
			if s.raw != 0 {
				t.Error("the command got a raw terminal")
			}
			s.ran = append(s.ran, args)
			return runErr
		},
		Copy: func(text string) error { s.copied = append(s.copied, text); return nil },
	})
	if err != nil {
		t.Errorf("Run = %v", err)
	}
	if s.raw != 0 {
		t.Error("the terminal was left in raw mode")
	}
	return s
}

func TestChoosing(t *testing.T) {
	const down, enter = "\x1b[B", "\r"
	tests := []struct {
		name string
		keys []string
		want []string
	}{
		{"answers", []string{enter, enter, "~/link/../my file\r", "7-a-b\r", "y\r", enter, " ", "q", "q"}, []string{"send", "--code", "7-a-b", "--qr", "/home/someone/link/../my file"}},
		{"defaults", []string{down, enter, enter, enter, " ", "q"}, []string{"relay", "--host", "127.0.0.1"}},
		{"asks again", []string{enter, enter, "\r", "f\r", "\r", "what\r", "n\r", enter, " ", "q", "q"}, []string{"send", "f"}},
		{"dashes", []string{enter, enter, "-f\r", "-x\r", "\r", enter, " ", "q", "q"}, []string{"send", "--code=-x", "--", "-f"}},
		{"no questions", []string{"1", enter, "2", enter, enter, " ", "q", "q"}, []string{"plain"}},
		{"typed ahead", []string{"\r2\r", enter, " ", "\x03"}, []string{"plain"}},
		{"arrow keys at the end", []string{enter, "2", enter, down, "x", "\x1b[D", enter, enter, " ", "q", "q"}, []string{"plain"}},
		{"Ctrl+C in a question", []string{enter, enter, "f\r", "\x03", "q", "q"}, nil},
		{"Ctrl+C in the menu", []string{"\x03", enter}, nil},
		{"back out", []string{enter, down, enter, "q", "\x1b", "\x1b", enter}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := play(t, nil, tt.keys...)
			var want [][]string
			if tt.want != nil {
				want = [][]string{tt.want}
			}
			if !slices.EqualFunc(s.ran, want, slices.Equal) {
				t.Errorf("ran %q, want %q", s.ran, want)
			}
		})
	}
}

func TestCopyAndFailure(t *testing.T) {
	s := play(t, errors.New("exit status 1"), "\r", "2", "\r", "c", "\r", " ", "q", "q")
	if len(s.copied) != 1 || s.copied[0] != "wormhole plain" {
		t.Errorf("copied %q", s.copied)
	}
	if !strings.Contains(s.screen.String(), "exit status 1") {
		t.Error("the failure isn't shown")
	}
}

var escapes = regexp.MustCompile("\x1b\\[[0-9;?]*[a-zA-Z]")

func TestViewFits(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {50, 24}, {20, 8}, {1, 1}} {
		m := &menu{path: []level{{item: testTree()}}}
		m.path = append(m.path, level{item: m.path[0].item.Items[0]})
		for _, help := range []bool{false, true} {
			m.help = help
			view := m.view(size[0], size[1])
			if len(view) > size[1] {
				t.Errorf("%v, help %v: %d lines", size, help, len(view))
			}
			for _, l := range view {
				if w := utf8.RuneCountInString(escapes.ReplaceAllString(l, "")); w > size[0] && size[0] >= 10 {
					t.Errorf("%v, help %v: %d columns: %q", size, help, w, l)
				}
			}
		}
	}
	m := &menu{path: []level{{item: testTree()}}}
	text := escapes.ReplaceAllString(strings.Join(m.view(80, 24), "\n"), "")
	for _, want := range []string{"✦  WORMHOLE  ✦", "▸ [1] Send →", "[2] Relay", "Submenu"} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
}

// TestSelectionIsVisible: on a short terminal the list used to be cut off.
func TestSelectionIsVisible(t *testing.T) {
	root := &Item{Title: "Menu"}
	for i := range 9 {
		root.Items = append(root.Items, &Item{Title: fmt.Sprintf("Item %d", i)})
	}
	for _, height := range []int{24, 19, 18, 12, 8} {
		m := &menu{path: []level{{item: root}}}
		for i := range root.Items {
			view := m.view(80, height)
			if text := strings.Join(view, "\n"); len(view) > height || !strings.Contains(text, fmt.Sprintf("▸ [%d]", i+1)) || !strings.Contains(text, "Back") {
				t.Errorf("height %d, item %d:\n%s", height, i, text)
			}
			m.update(keyDown)
		}
	}
}

func TestHelpScrolls(t *testing.T) {
	m := &menu{path: []level{{item: testTree().Items[0]}}}
	m.update(keyHelp)
	first := strings.Join(m.view(50, 12), "\n")
	for range 1000 {
		m.update(keyDown)
		m.view(50, 12)
	}
	last := m.view(50, 12)
	if strings.Join(last, "\n") == first || len(last) > 12 {
		t.Errorf("last page:\n%s", strings.Join(last, "\n"))
	}
	m.update(keyUp)
	if m.scroll == 0 || strings.Join(m.view(50, 12), "\n") == strings.Join(last, "\n") {
		t.Error("can't scroll back")
	}
	if m.update(keyBack); m.help {
		t.Error("help is still open")
	}
}

func TestWrap(t *testing.T) {
	got := wrap("short\n  an indented line that is long\n\nunbreakable-text", 14)
	want := []string{"short", "  an indented", "  line that is", "  long", "", "unbreakable-te", "xt"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}
