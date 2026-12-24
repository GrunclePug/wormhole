package transfer

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/wormhole/internal/relay/relaytest"
	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transit"
)

var loopback = transit.Options{Relay: "tcp:127.0.0.1:1", Listen: "127.0.0.1:0"}

func testContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func newSessions(t *testing.T, ctx context.Context) (a, b *rendezvous.Session) {
	t.Helper()
	url, _ := relaytest.Start(t)
	a, err := rendezvous.NewSessionWithCode(ctx, url, "test", "1-a-b")
	if err != nil {
		t.Fatal(err)
	}
	b, err = rendezvous.NewSessionWithCode(ctx, url, "test", "1-a-b")
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { _, err := a.EstablishKey(ctx); errc <- err }()
	if _, err := b.EstablishKey(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close(ctx, ""); b.Close(ctx, "") })
	return a, b
}

// receiveOptions accepts everything and stores it in dir.
func receiveOptions(dir string) ReceiveOptions {
	return ReceiveOptions{Transit: loopback, Status: io.Discard, Output: dir, Accept: true}
}

// exchange runs both sides and returns their errors.
func exchange(t *testing.T, sender func(context.Context, *rendezvous.Session) error, opts ReceiveOptions) (sendErr, recvErr error) {
	t.Helper()
	ctx := testContext(t)
	a, b := newSessions(t, ctx)
	errc := make(chan error, 1)
	go func() { errc <- sender(ctx, a) }()
	recvErr = Receive(ctx, b, opts)
	if recvErr != nil {
		b.Close(ctx, "")
	}
	return <-errc, recvErr
}

func sendPath(t *testing.T, path string) func(context.Context, *rendezvous.Session) error {
	t.Helper()
	src, err := OpenPath(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(src.Close)
	return func(ctx context.Context, s *rendezvous.Session) error {
		return Send(ctx, s, src, SendOptions{Transit: loopback, Status: io.Discard})
	}
}

// sendOffer makes an offer that this package would never make.
func sendOffer(off offer, contents []byte) func(context.Context, *rendezvous.Session) error {
	return func(ctx context.Context, s *rendezvous.Session) error {
		f, err := tempFile()
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err := f.Write(contents); err != nil {
			return err
		}
		if _, err := rewind(f); err != nil {
			return err
		}
		return Send(ctx, s, &Source{file: f, size: int64(len(contents)), offer: off}, SendOptions{Transit: loopback, Status: io.Discard})
	}
}

func fileOf(name string, contents []byte) func(context.Context, *rendezvous.Session) error {
	return sendOffer(offer{File: &fileOffer{Filename: name, Filesize: int64(len(contents))}}, contents)
}

func write(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func check(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("%s: %d bytes %.40q, %v; want %d bytes %.40q", path, len(got), got, err, len(want), want)
	}
}

// list returns the names in dir, which shows leftovers too.
func list(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

func randomText(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return string(b)
}

func TestText(t *testing.T) {
	want := strings.Repeat("héllo\n", 20_000) // used to fail above 32 KiB
	var got string
	opts := receiveOptions("")
	opts.Text = func(s string) error { got = s; return nil }
	sendErr, recvErr := exchange(t, func(ctx context.Context, s *rendezvous.Session) error {
		return SendText(ctx, s, want)
	}, opts)
	if sendErr != nil || recvErr != nil || got != want {
		t.Fatalf("got %d bytes; %v, %v", len(got), sendErr, recvErr)
	}
}

func TestTextNotAcknowledgedUnlessStored(t *testing.T) {
	opts := receiveOptions("")
	opts.Text = func(string) error { return errors.New("no clipboard") }
	sendErr, recvErr := exchange(t, func(ctx context.Context, s *rendezvous.Session) error {
		return SendText(ctx, s, "x")
	}, opts)
	if sendErr == nil || recvErr == nil {
		t.Fatalf("errors: %v, %v", sendErr, recvErr)
	}
}

func TestFile(t *testing.T) {
	for _, size := range []int{0, 1, 1 << 20} {
		src, dst := t.TempDir(), t.TempDir()
		want := randomText(size)
		write(t, filepath.Join(src, "f.bin"), want)
		sendErr, recvErr := exchange(t, sendPath(t, filepath.Join(src, "f.bin")), receiveOptions(dst))
		if sendErr != nil || recvErr != nil {
			t.Fatalf("size %d: %v, %v", size, sendErr, recvErr)
		}
		check(t, filepath.Join(dst, "f.bin"), want)
		if got := list(t, dst); got != "f.bin" {
			t.Fatalf("left behind: %s", got)
		}
	}
}

func TestStdout(t *testing.T) {
	var got bytes.Buffer
	opts := receiveOptions("")
	opts.Stdout = &got
	src, err := Spool(strings.NewReader("from a pipe"), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	sendErr, recvErr := exchange(t, func(ctx context.Context, s *rendezvous.Session) error {
		return Send(ctx, s, src, SendOptions{Transit: loopback, Status: io.Discard})
	}, opts)
	if sendErr != nil || recvErr != nil || got.String() != "from a pipe" {
		t.Fatalf("got %q; %v, %v", got.String(), sendErr, recvErr)
	}
}

// TestPeerCannotChooseThePath: the peer's file name used to be the path to
// write to, "../" and all.
func TestPeerCannotChooseThePath(t *testing.T) {
	for _, tc := range []struct{ offered, stored string }{
		{"../escape", "escape"},
		{"/etc/escape", "escape"},
		{"a/b/../../../../escape", "escape"},
		{"..", ""},
		{"../..", ""},
		{".", ""},
		{"/", ""},
		{"", ""},
		{"new\nline", ""},
		{"nul\x00byte", ""},
		{strings.Repeat("x", 256), ""},
	} {
		parent := t.TempDir()
		dst := filepath.Join(parent, "dst")
		write(t, filepath.Join(dst, "keep"), "keep")
		sendErr, recvErr := exchange(t, fileOf(tc.offered, []byte("evil")), receiveOptions(dst))
		want := "keep"
		if tc.stored != "" {
			want = tc.stored + " keep"
		} else if sendErr == nil || !errors.Is(recvErr, ErrRejected) {
			t.Errorf("%q: %v, %v", tc.offered, sendErr, recvErr)
		}
		if got := list(t, dst); got != want {
			t.Errorf("%q: stored %q, want %q", tc.offered, got, want)
		}
		if got := list(t, parent); got != "dst" {
			t.Errorf("%q escaped: %q", tc.offered, got)
		}
	}
	t.Run("directory", func(t *testing.T) {
		parent := t.TempDir()
		dst := filepath.Join(parent, "dst")
		os.Mkdir(dst, 0o755)
		exchange(t, sendOffer(offer{Directory: &directoryOffer{Mode: zipMode, Dirname: "../../evil", Zipsize: int64(len(zipOf(t))), Numbytes: 0}}, zipOf(t)), receiveOptions(dst))
		if got := list(t, parent) + " / " + list(t, dst); got != "dst / evil" {
			t.Errorf("got %q", got)
		}
	})
}

func TestExistingFiles(t *testing.T) {
	yes := func(context.Context, string, bool) (bool, error) { return true, nil }
	no := func(context.Context, string, bool) (bool, error) { return false, nil }
	tests := []struct {
		name    string
		output  func(dir string) string
		accept  bool
		confirm func(context.Context, string, bool) (bool, error)
		want    string
	}{
		{"accepting doesn't replace what the peer names", func(d string) string { return d }, true, nil, "old"},
		{"naming the file does", func(d string) string { return filepath.Join(d, "f") }, true, nil, "new"},
		{"saying yes does", func(d string) string { return d }, false, yes, "new"},
		{"saying no doesn't", func(d string) string { return d }, false, no, "old"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, filepath.Join(dir, "f"), "old")
			opts := receiveOptions(tt.output(dir))
			opts.Accept, opts.Confirm = tt.accept, tt.confirm
			sendErr, recvErr := exchange(t, fileOf("f", []byte("new")), opts)
			if (tt.want == "new") != (sendErr == nil && recvErr == nil) {
				t.Errorf("errors: %v, %v", sendErr, recvErr)
			}
			check(t, filepath.Join(dir, "f"), tt.want)
			if got := list(t, dir); got != "f" {
				t.Errorf("left behind: %s", got)
			}
		})
	}
	t.Run("a link is not followed", func(t *testing.T) {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "target"), "old")
		if err := os.Symlink("target", filepath.Join(dir, "f")); err != nil {
			t.Fatal(err)
		}
		if _, err := exchange(t, fileOf("f", []byte("new")), receiveOptions(filepath.Join(dir, "f"))); err == nil {
			t.Error("replaced a link")
		}
		check(t, filepath.Join(dir, "target"), "old")
	})
	t.Run("temporary names don't clash", func(t *testing.T) {
		// "f.tmp" used to be overwritten and then renamed.
		dir := t.TempDir()
		write(t, filepath.Join(dir, "f.tmp"), "mine")
		if _, err := exchange(t, fileOf("f", []byte("new")), receiveOptions(dir)); err != nil {
			t.Error(err)
		}
		check(t, filepath.Join(dir, "f.tmp"), "mine")
	})
}

// TestAsksFirst: files that didn't exist yet used to be written unasked.
func TestAsksFirst(t *testing.T) {
	dir := t.TempDir()
	var asked string
	opts := receiveOptions(dir)
	opts.Accept = false
	opts.Confirm = func(_ context.Context, q string, _ bool) (bool, error) { asked = q; return false, nil }
	sendErr, recvErr := exchange(t, fileOf("\x1b[2Jf\u202egpj.exe", []byte("x")), opts)
	if !errors.Is(recvErr, ErrRejected) || list(t, dir) != "" {
		t.Fatalf("%v, stored %q", recvErr, list(t, dir))
	}
	// The sender hears about it. It used to wait forever.
	if sendErr == nil || !strings.Contains(sendErr.Error(), "transfer rejected") {
		t.Fatalf("sender: %v", sendErr)
	}
	opts.Confirm = func(_ context.Context, q string, _ bool) (bool, error) { asked = q; return false, nil }
	exchange(t, fileOf("f\u202egpj.exe", []byte("x")), opts)
	if !strings.Contains(asked, `f\u202egpj.exe`) {
		t.Fatalf("question = %q", asked)
	}
}

func TestBadOffers(t *testing.T) {
	for name, off := range map[string]offer{
		"nothing":        {},
		"negative size":  {File: &fileOffer{Filename: "f", Filesize: -1}},
		"unknown mode":   {Directory: &directoryOffer{Mode: "tarfile", Dirname: "d"}},
		"negative bytes": {Directory: &directoryOffer{Mode: zipMode, Dirname: "d", Numbytes: -1}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			sendErr, recvErr := exchange(t, sendOffer(off, nil), receiveOptions(dir))
			if sendErr == nil || recvErr == nil || list(t, dir) != "" {
				t.Fatalf("%v, %v, stored %q", sendErr, recvErr, list(t, dir))
			}
		})
	}
}

func TestSizeMismatch(t *testing.T) {
	for name, claimed := range map[string]int64{"sends less": 100, "sends more": 2} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			sender := sendOffer(offer{File: &fileOffer{Filename: "f", Filesize: claimed}}, []byte("contents"))
			sendErr, recvErr := exchange(t, func(ctx context.Context, s *rendezvous.Session) error {
				ctx, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				return sender(ctx, s)
			}, receiveOptions(dir))
			if sendErr == nil || recvErr == nil || list(t, dir) != "" {
				t.Fatalf("%v, %v, stored %q", sendErr, recvErr, list(t, dir))
			}
		})
	}
}

// TestCancelMidTransfer: Ctrl+C used to do nothing once the data was flowing.
func TestCancelMidTransfer(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(testContext(t))
	a, b := newSessions(t, ctx)
	go sendOffer(offer{File: &fileOffer{Filename: "f", Filesize: 1 << 30, Resumable: true}}, []byte("stalled"))(ctx, a)
	time.AfterFunc(300*time.Millisecond, cancel)
	if err := Receive(ctx, b, receiveOptions(dir)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Receive = %v", err)
	}
}
