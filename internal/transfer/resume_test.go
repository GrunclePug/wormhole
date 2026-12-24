package transfer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transit"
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

// TestOnePartialFile checks what several transfers of the same name do to the
// partial file, which only one of them can have. The others used to replace it
// if they had more, whatever was in it.
func TestOnePartialFile(t *testing.T) {
	dir := t.TempDir()
	dest := destination{path: filepath.Join(dir, "f")}
	partial := dest.path + partialSuffix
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
	if _, err := resumePart(t.Context(), dest.path, 100); err == nil {
		t.Error("resumed from a file that is in use")
	}
	other := second.close(true)
	if other == "" || other == partial {
		t.Fatalf("the second one is in %q", other)
	}
	check(t, other, "second one")
	if kept := first.close(true); kept != partial {
		t.Errorf("the first one is in %q", kept)
	}
	check(t, partial, "first")
	for _, end := range []func(*partFile){
		func(p *partFile) { p.close(false) },
		func(p *partFile) { p.store(destination{path: filepath.Join(dir, "g")}); p.close(true) },
	} {
		end(start("third"))
		check(t, partial, "first")
	}
	if kept := start("").close(true); kept != "" {
		t.Errorf("kept an empty file, %q", kept)
	}

	// As the user is told to.
	if err := os.Rename(other, partial); err != nil {
		t.Fatal(err)
	}
	p, err := resumePart(t.Context(), dest.path, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.store(dest); err != nil {
		t.Fatal(err)
	}
	p.close(true)
	check(t, dest.path, "second one")
	if got := list(t, dir); got != "f g" {
		t.Errorf("left behind: %s", got)
	}
}

// TestManyTransfersOfOneName: one used to be able to take away the file of
// another that had just started, which then stored the wrong data.
func TestManyTransfersOfOneName(t *testing.T) {
	dir := t.TempDir()
	dest := destination{path: filepath.Join(dir, "f")}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 100 {
				p, err := createPart(dest)
				if err != nil {
					t.Error(err)
					return
				}
				want := strings.Repeat("x", j) + strconv.Itoa(i)
				io.WriteString(p, want)
				if got, err := os.ReadFile(p.path); string(got) != want {
					t.Errorf("%q instead of %q, %v", got, want, err)
				}
				kept := p.close(j%2 == 0)
				if kept == "" {
					continue
				}
				if got, err := os.ReadFile(kept); string(got) != want {
					t.Errorf("kept %q instead of %q, %v", got, want, err)
				}
				os.Remove(kept)
			}
		})
	}
	wg.Wait()
	if got := list(t, dir); got != "" {
		t.Errorf("left behind: %s", got)
	}
}

// TestUnsuitablePartialFiles: others can put files into a directory such as
// /tmp, and a link would have us write to its target.
func TestUnsuitablePartialFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p")
	write(t, filepath.Join(dir, "f"), "x")
	for name, create := range map[string]func() error{
		"link":        func() error { return os.Symlink("f", path) },
		"directory":   func() error { return os.Mkdir(path, 0o755) },
		"pipe":        func() error { return syscall.Mkfifo(path, 0o644) },
		"second name": func() error { return os.Link(filepath.Join(dir, "f"), path) },
		"nothing":     func() error { return nil },
	} {
		if err := create(); err != nil {
			t.Fatal(err)
		}
		if f, _, err := lockPartial(path); err == nil {
			f.Close()
			t.Errorf("opened a %s", name)
		}
		os.Remove(path)
	}
	// Nothing else in the test can belong to someone else.
	if os.Geteuid() != 0 {
		if _, _, err := lockPartial("/dev/null"); err == nil {
			t.Error("opened a file of another user")
		}
	}
}

func TestPartialPath(t *testing.T) {
	for in, want := range map[string]string{
		"f":                                      "f" + partialSuffix,
		"/a/f":                                   "/a/f" + partialSuffix,
		"/a/" + strings.Repeat("é", 127):         "/a/" + strings.Repeat("é", 120) + partialSuffix,
		strings.Repeat("a", 241) + partialSuffix: strings.Repeat("a", 240) + partialSuffix,
		"f" + partialSuffix:                      "f" + partialSuffix + partialSuffix,
		strings.Repeat("\x80", 250):              partialSuffix,
	} {
		got := partialPath(in)
		if got == in {
			t.Errorf("%q is its own partial file", in)
		}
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

// TestPartialFileIsTaken: what takes its place isn't what arrived.
func TestPartialFileIsTaken(t *testing.T) {
	dir := t.TempDir()
	dest := destination{path: filepath.Join(dir, "f")}
	p, err := createPart(dest)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(p, "what arrived")
	write(t, filepath.Join(dir, "other"), "something else")
	if err := os.Rename(filepath.Join(dir, "other"), p.path); err != nil {
		t.Fatal(err)
	}
	if err := p.store(dest); err == nil {
		t.Error("no error")
	}
	for _, resumable := range []bool{false, true} {
		if kept := p.close(resumable); kept != "" {
			t.Errorf("claims to have kept %q", kept)
		}
	}
	check(t, partialPath(dest.path), "something else")
	if got := list(t, dir); got != "f"+partialSuffix {
		t.Errorf("in the directory: %s", got)
	}
}

// TestSenderDoesNotDecide: the receiver used to believe a sender that said it
// has the same start of the file, and the sender learned its hash.
func TestSenderDoesNotDecide(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "f"+partialSuffix), "from someone else")
	sender := func(ctx context.Context, s *rendezvous.Session) error {
		key, err := transitKey(s)
		if err != nil {
			return err
		}
		tr, err := transit.New(transit.RoleSender, key, loopback)
		if err != nil {
			return err
		}
		defer tr.Close()
		hints := tr.Hints()
		if err := send(ctx, s, message{Transit: &hints, Offer: &offer{File: &fileOffer{Filename: "f", Filesize: 17, Resumable: true}}}); err != nil {
			return err
		}
		for {
			m, err := receive(ctx, s)
			if err != nil {
				return err
			}
			if m.Answer == nil {
				continue
			}
			if m.Answer.Resume == nil || m.Answer.Resume.Offset != 17 {
				t.Errorf("answer %+v", m.Answer)
			}
			break
		}
		pipe, err := tr.Connect(ctx)
		if err != nil {
			return err
		}
		defer pipe.Close()
		if err := sendRecord(pipe, map[string]any{"resume": true, "sha256": strings.Repeat("0", 64)}); err != nil {
			return err
		}
		var reply resumeReply
		if err := receiveRecord(pipe, &reply); err != nil || reply.Resume {
			t.Errorf("reply %+v, %v", reply, err)
		}
		return errors.New("caught")
	}
	opts := receiveOptions(dir)
	opts.Resume = true
	if _, err := exchange(t, sender, opts); err == nil {
		t.Error("no error")
	}
	check(t, filepath.Join(dir, "f"+partialSuffix), "from someone else")
	if exists(filepath.Join(dir, "f")) {
		t.Error("saved something that never arrived")
	}
}

// TestAnotherPartialFile: a transfer without --resume leaves it alone, and says
// what else the user could do. If it fails too, it must say where its own is.
func TestAnotherPartialFile(t *testing.T) {
	dir := t.TempDir()
	partial := filepath.Join(dir, "f"+partialSuffix)
	write(t, partial, "from another file")
	var status bytes.Buffer
	opts := receiveOptions(dir)
	opts.Status = &status
	if _, recvErr := exchange(t, brokenOff("contents"), opts); recvErr == nil {
		t.Fatal("no error")
	}
	check(t, partial, "from another file")
	says := regexp.MustCompile(`(?s)Another transfer left "(.*?)".*Kept what arrived in "(.*?)".* rename it to "(.*?)"`).FindStringSubmatch(status.String())
	if says == nil || says[1] != partial || says[3] != partial {
		t.Fatalf("status %q", &status)
	}
	check(t, says[2], "cont")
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

// brokenOff offers a file "f" with these contents, but sends only half of it.
func brokenOff(contents string) func(context.Context, *rendezvous.Session) error {
	return func(ctx context.Context, s *rendezvous.Session) error {
		half := len(contents) / 2
		key, err := transitKey(s)
		if err != nil {
			return err
		}
		tr, err := transit.New(transit.RoleSender, key, loopback)
		if err != nil {
			return err
		}
		defer tr.Close()
		hints := tr.Hints()
		if err := send(ctx, s, message{
			Transit: &hints,
			Offer:   &offer{File: &fileOffer{Filename: "f", Filesize: int64(len(contents)), Resumable: true}},
		}); err != nil {
			return err
		}
		pipe, err := tr.Connect(ctx)
		if err != nil {
			return err
		}
		defer pipe.Close()
		if err := pipe.SendFrom(strings.NewReader(contents), int64(half), func(int64) {}); err != nil {
			return err
		}
		return errors.New("broken off")
	}
}

// TestInterruptedTransferCanBeResumed goes through the whole cycle. The
// partial file used to be deleted on failure, so there was nothing to resume.
func TestInterruptedTransferCanBeResumed(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	want := randomText(1 << 20)
	write(t, filepath.Join(src, "f"), want)

	sendErr, recvErr := exchange(t, brokenOff(want), receiveOptions(dst))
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
