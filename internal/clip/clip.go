package clip

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

var (
	ErrNoClipboardTool = errors.New("clip: no clipboard utility found (install wl-clipboard, xclip, or xsel)")
	ErrEmptyClipboard  = errors.New("clip: clipboard is empty")
)

// Read retrieves text from the system clipboard.
func Read() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	switch runtime.GOOS {
	case "darwin":
		cmd := exec.CommandContext(ctx, "pbpaste")
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("pbpaste: %w", err)
		}
		if len(out) == 0 {
			return "", ErrEmptyClipboard
		}
		return string(out), nil

	case "windows":
		cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-Command", "Get-Clipboard")
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("powershell Get-Clipboard: %w", err)
		}
		str := strings.TrimRight(string(out), "\r\n")
		if str == "" {
			return "", ErrEmptyClipboard
		}
		return str, nil

	default: // linux, freebsd, openbsd, etc.
		if os.Getenv("WAYLAND_DISPLAY") != "" || hasCommand("wl-paste") {
			cmd := exec.CommandContext(ctx, "wl-paste", "--no-newline")
			out, err := cmd.Output()
			if err == nil {
				if len(out) == 0 {
					return "", ErrEmptyClipboard
				}
				return string(out), nil
			}
		}

		if hasCommand("xclip") {
			cmd := exec.CommandContext(ctx, "xclip", "-selection", "clipboard", "-o")
			out, err := cmd.Output()
			if err == nil {
				if len(out) == 0 {
					return "", ErrEmptyClipboard
				}
				return string(out), nil
			}
		}

		if hasCommand("xsel") {
			cmd := exec.CommandContext(ctx, "xsel", "--clipboard", "--output")
			out, err := cmd.Output()
			if err == nil {
				if len(out) == 0 {
					return "", ErrEmptyClipboard
				}
				return string(out), nil
			}
		}

		return "", ErrNoClipboardTool
	}
}

// Write writes the given text to the system clipboard.
func Write(text string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	switch runtime.GOOS {
	case "darwin":
		cmd := exec.CommandContext(ctx, "pbcopy")
		cmd.Stdin = strings.NewReader(text)
		return cmd.Run()

	case "windows":
		cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-Command", "Set-Clipboard -Value [Console]::In.ReadToEnd()")
		cmd.Stdin = strings.NewReader(text)
		return cmd.Run()

	default: // linux, freebsd, openbsd, etc.
		if os.Getenv("WAYLAND_DISPLAY") != "" || hasCommand("wl-copy") {
			cmd := exec.CommandContext(ctx, "wl-copy")
			cmd.Stdin = strings.NewReader(text)
			if err := cmd.Run(); err == nil {
				return nil
			}
		}

		if hasCommand("xclip") {
			cmd := exec.CommandContext(ctx, "xclip", "-selection", "clipboard")
			cmd.Stdin = strings.NewReader(text)
			if err := cmd.Run(); err == nil {
				return nil
			}
		}

		if hasCommand("xsel") {
			cmd := exec.CommandContext(ctx, "xsel", "--clipboard", "--input")
			cmd.Stdin = strings.NewReader(text)
			if err := cmd.Run(); err == nil {
				return nil
			}
		}

		return ErrNoClipboardTool
	}
}

func hasCommand(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}
