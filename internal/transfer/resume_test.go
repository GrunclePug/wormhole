package transfer

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grunclepug/wormhole/internal/rendezvous"
)

func TestResume(t *testing.T) {
	const half = 300_000
	want := randomText(2 * half)
	tests := []struct {
		name    string
		partial string // "" for none
		resumes bool
	}{
		{"half", want[:half], true},
		{"all of it", want, true},
		{"none", "", false},
		// Both of these used to end up as a corrupt file, reported as saved.
		{"start of another file", randomText(half), false},
		{"longer than the file", want + "x", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			write(t, filepath.Join(src, "f"), want)
			if tt.partial != "" {
				write(t, filepath.Join(dst, "f"+partialSuffix), tt.partial)
			}
			var status bytes.Buffer
			opts := receiveOptions(dst)
			opts.Resume, opts.Status = true, &status
			sendErr, recvErr := exchange(t, sendPath(t, filepath.Join(src, "f")), opts)
			if sendErr != nil || recvErr != nil {
				t.Fatalf("%v, %v", sendErr, recvErr)
			}
			check(t, filepath.Join(dst, "f"), want)
			if tt.partial != "" && !tt.resumes {
				check(t, filepath.Join(dst, "f"+partialSuffix), tt.partial) // it isn't ours to delete
			} else if got := list(t, dst); got != "f" {
				t.Fatalf("left behind: %s", got)
			}
			if got := bytes.Contains(status.Bytes(), []byte("Resuming at")); got != tt.resumes {
				t.Fatalf("status %q", status.String())
			}
		})
	}
}

// TestOnePartialFile checks what two transfers of the same name do to the
// partial file, which only one of them can have.
func TestOnePartialFile(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "f")
	start := func(contents string) *partFile {
		t.Helper()
		p, err := createPart(dest)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(p, contents)
		return p
	}

	first, second := start("first"), start("second one")
	if _, err := resumePart(t.Context(), dest, 100); err == nil {
		t.Error("resumed from a file that is in use")
	}
	if kept := second.close(dest, true); kept != "" {
		t.Errorf("replaced a file in use: %s", kept)
	}
	first.close(dest, true)
	check(t, dest+partialSuffix, "first")

	if kept := start("tiny").close(dest, true); kept != "" {
		t.Error("replaced a larger partial file")
	}
	check(t, dest+partialSuffix, "first")
	if kept := start("larger").close(dest, true); kept != dest+partialSuffix {
		t.Errorf("kept in %q", kept)
	}
	check(t, dest+partialSuffix, "larger")

	p, err := resumePart(t.Context(), dest, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.store(destination{path: dest}); err != nil {
		t.Fatal(err)
	}
	p.close(dest, true)
	check(t, dest, "larger")
	if got := list(t, dir); got != "f" {
		t.Errorf("left behind: %s", got)
	}
}

func TestPartialPath(t *testing.T) {
	for in, want := range map[string]string{
		"f":                              "f" + partialSuffix,
		"/a/f":                           "/a/f" + partialSuffix,
		"/a/" + strings.Repeat("é", 127): "/a/" + strings.Repeat("é", 120) + partialSuffix,
	} {
		got := partialPath(in)
		if got != want || len(filepath.Base(got)) > maxName {
			t.Errorf("partialPath(%q) = %q", in, got)
		}
	}
}

// TestResumeIgnoresFinishedFiles: with --resume, a finished file that was
// shorter than the offered one used to be taken for a partial download, and
// the peer's data was added to it.
func TestResumeIgnoresFinishedFiles(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "notes"), "my notes")
	opts := receiveOptions(dir)
	opts.Resume = true
	_, recvErr := exchange(t, fileOf(t, "notes", []byte("something longer than that")), opts)
	if recvErr == nil {
		t.Fatal("accepted")
	}
	check(t, filepath.Join(dir, "notes"), "my notes")
}

// TestResumeFromOtherClients: a sender that doesn't know about resuming sends
// the whole file, which used to be added to the partial one.
func TestResumeFromOtherClients(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "f"+partialSuffix), "conte")
	opts := receiveOptions(dir)
	opts.Resume = true
	if sendErr, recvErr := exchange(t, fileOf(t, "f", []byte("contents")), opts); sendErr != nil || recvErr != nil {
		t.Fatalf("%v, %v", sendErr, recvErr)
	}
	check(t, filepath.Join(dir, "f"), "contents")
}

// TestInterruptedTransferCanBeResumed goes through the whole cycle. The
// partial file used to be deleted on failure, so there was nothing to resume.
func TestInterruptedTransferCanBeResumed(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	want := randomText(1 << 20)
	write(t, filepath.Join(src, "f"), want)

	// The sender dies part way: it promises the whole file but has a third.
	sendErr, recvErr := exchange(t, func(ctx context.Context, s *rendezvous.Session) error {
		tmp, err := tempFile(t.TempDir())
		if err != nil {
			return err
		}
		defer tmp.Close()
		io.WriteString(tmp, want[:len(want)/3])
		rewind(tmp)
		return Send(ctx, s, &Source{
			file:  tmp,
			size:  int64(len(want)),
			offer: offer{File: &fileOffer{Filename: "f", Filesize: int64(len(want)), Resumable: true}},
		}, SendOptions{Transit: loopback, Status: io.Discard})
	}, receiveOptions(dst))
	if sendErr == nil || recvErr == nil {
		t.Fatalf("%v, %v", sendErr, recvErr)
	}
	if got := list(t, dst); got != "f"+partialSuffix {
		t.Fatalf("after the interruption: %q", got)
	}

	opts := receiveOptions(dst)
	opts.Resume = true
	if sendErr, recvErr := exchange(t, sendPath(t, filepath.Join(src, "f")), opts); sendErr != nil || recvErr != nil {
		t.Fatalf("%v, %v", sendErr, recvErr)
	}
	check(t, filepath.Join(dst, "f"), want)
}
