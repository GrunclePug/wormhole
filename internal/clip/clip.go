// Package clip reads and writes the text on the desktop's clipboard, using
// wl-clipboard on Wayland, and xclip or xsel on X11.
package clip

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	toolTimeout = 5 * time.Second
	// The tools that write leave a process behind that serves the clipboard
	// and keeps our pipes open. This is how long to wait for more output.
	pipeDelay = 100 * time.Millisecond
)

var (
	ErrNoDesktop = errors.New("no clipboard here: neither WAYLAND_DISPLAY nor DISPLAY is set")
	ErrNoTool    = errors.New("no clipboard program found: install wl-clipboard for Wayland, or xclip or xsel for X11")
	ErrEmpty     = errors.New("the clipboard is empty")
)

type tool struct {
	display string // the environment variable that says it can work
	read    []string
	write   []string
}

var tools = []tool{
	{"WAYLAND_DISPLAY", []string{"wl-paste", "--no-newline", "--type", "text"}, []string{"wl-copy", "--type", "text/plain;charset=utf-8"}},
	{"DISPLAY", []string{"xclip", "-selection", "clipboard", "-out"}, []string{"xclip", "-selection", "clipboard", "-in"}},
	{"DISPLAY", []string{"xsel", "--clipboard", "--output"}, []string{"xsel", "--clipboard", "--input"}},
}

// find picks the first tool that is installed for the desktop we are in. The
// tools must not guess: wl-clipboard would try a session that isn't ours.
func find() (tool, error) {
	desktop := false
	for _, t := range tools {
		if os.Getenv(t.display) == "" {
			continue
		}
		desktop = true
		if _, err := exec.LookPath(t.read[0]); err != nil {
			continue
		}
		if _, err := exec.LookPath(t.write[0]); err != nil {
			continue
		}
		return t, nil
	}
	if !desktop {
		return tool{}, ErrNoDesktop
	}
	return tool{}, ErrNoTool
}

// Check reports why the clipboard can't be used here, if it can't.
func Check() error {
	_, err := find()
	return err
}

// Read returns the text on the clipboard.
func Read(ctx context.Context) (string, error) {
	t, err := find()
	if err != nil {
		return "", err
	}
	out, err := run(ctx, t.read, "")
	if err != nil {
		return "", err
	}
	if out == "" {
		return "", ErrEmpty
	}
	if !utf8.ValidString(out) {
		return "", errors.New("what is on the clipboard isn't UTF-8 text")
	}
	return out, nil
}

// Write puts text on the clipboard.
func Write(ctx context.Context, text string) error {
	t, err := find()
	if err != nil {
		return err
	}
	_, err = run(ctx, t.write, text)
	return err
}

func run(ctx context.Context, args []string, input string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin = strings.NewReader(input)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = pipeDelay
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // it succeeded, but left a process behind
	}
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("%s: %s", args[0], msg)
		}
		return "", fmt.Errorf("%s: %w", args[0], err)
	}
	return stdout.String(), nil
}
