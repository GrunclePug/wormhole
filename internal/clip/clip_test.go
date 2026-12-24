package clip

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/rig/teststub"
)

// stubs replaces PATH, so that no test can touch the clipboard of the session
// it runs in.
func stubs(t *testing.T, wayland, x11 string) *teststub.Env {
	t.Helper()
	env := teststub.New(t)
	env.PassThrough("cat")
	env.PassThrough("sleep")
	env.IsolatePATH()
	t.Setenv("WAYLAND_DISPLAY", wayland)
	t.Setenv("DISPLAY", x11)
	return env
}

func TestPicksTheToolForTheDesktop(t *testing.T) {
	tests := []struct {
		name, wayland, x11 string
		installed          []string
		want               string
		err                error
	}{
		{"wayland", "stub-0", "", []string{"wl-paste", "wl-copy", "xclip"}, "wl-paste", nil},
		{"x11", "", ":99", []string{"wl-paste", "wl-copy", "xclip", "xsel"}, "xclip", nil},
		{"x11 with xsel", "", ":99", []string{"xsel"}, "xsel", nil},
		{"xwayland without wl-clipboard", "stub-0", ":99", []string{"xclip"}, "xclip", nil},
		// This used to run wl-paste, which then finds wayland-0 by itself.
		{"no desktop", "", "", []string{"wl-paste", "wl-copy", "xclip"}, "", ErrNoDesktop},
		{"no tool", "stub-0", "", []string{"xclip"}, "", ErrNoTool},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := stubs(t, tt.wayland, tt.x11)
			for _, name := range tt.installed {
				env.WriteExit(name, 0, name, "")
			}
			if got, err := Read(t.Context()); got != tt.want || !errors.Is(err, tt.err) {
				t.Errorf("Read = %q, %v; want %q, %v", got, err, tt.want, tt.err)
			}
			if err := Write(t.Context(), "x"); !errors.Is(err, tt.err) {
				t.Errorf("Write = %v; want %v", err, tt.err)
			}
		})
	}
}

func TestReadFailures(t *testing.T) {
	for _, tt := range []struct {
		name, stub, want string
	}{
		{"empty", "exit 0", "is empty"},
		{"tool fails", "echo 'Nothing is copied' >&2; exit 1", "wl-paste: Nothing is copied"},
		{"fails silently", "exit 3", "wl-paste: exit status 3"},
		{"not text", `printf '\377\376'`, "isn't UTF-8"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := stubs(t, "stub-0", "")
			env.Write("wl-paste", tt.stub)
			env.Write("wl-copy", "exit 0")
			if _, err := Read(t.Context()); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want %q", err, tt.want)
			}
		})
	}
}

// TestWriteDoesNotWaitForTheServer: wl-copy and xclip fork a process that
// serves the clipboard and holds on to the pipes it inherited.
func TestWriteDoesNotWaitForTheServer(t *testing.T) {
	env := stubs(t, "stub-0", "")
	stored := filepath.Join(env.StateDir, "clipboard")
	env.Write("wl-paste", "exit 1")
	env.Write("wl-copy", "cat > '"+stored+"'\nsleep 3 &")
	start := time.Now()
	if err := Write(t.Context(), "text\nwith lines\n"); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("took %v", took)
	}
	if got, err := os.ReadFile(stored); err != nil || string(got) != "text\nwith lines\n" {
		t.Errorf("stored %q, %v", got, err)
	}
}
