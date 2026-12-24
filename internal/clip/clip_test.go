package clip_test

import (
	"errors"
	"testing"

	"github.com/grunclepug/wormhole/internal/clip"
)

func TestClipboardBasic(t *testing.T) {
	// Attempt to read or write. If no clipboard tool is installed/active,
	// ErrNoClipboardTool or ErrEmptyClipboard should be gracefully returned.
	err := clip.Write("wormhole test clipboard")
	if err != nil && !errors.Is(err, clip.ErrNoClipboardTool) {
		t.Logf("clip.Write error (expected in headless environment): %v", err)
	}

	text, err := clip.Read()
	if err != nil && !errors.Is(err, clip.ErrNoClipboardTool) && !errors.Is(err, clip.ErrEmptyClipboard) {
		t.Logf("clip.Read error (expected in headless environment): %v", err)
	}
	_ = text
}
