package transfer

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"math"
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
		Refuse(ctx, b, recvErr.Error())
	}
	return <-errc, recvErr
}

func sendPath(t *testing.T, path string) func(context.Context, *rendezvous.Session) error {
	t.Helper()
	src, err := OpenPath(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(src.Close)
	return func(ctx context.Context, s *rendezvous.Session) error {
		return Send(ctx, s, src, SendOptions{Transit: loopback, Status: io.Discard})
	}
}

// sendOffer makes an offer that this package would never make.
func sendOffer(t *testing.T, off offer, contents []byte) func(context.Context, *rendezvous.Session) error {
	return func(ctx context.Context, s *rendezvous.Session) error {
		f, err := tempFile(t.TempDir())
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

func fileOf(t *testing.T, name string, contents []byte) func(context.Context, *rendezvous.Session) error {
	return sendOffer(t, offer{File: &fileOffer{Filename: name, Filesize: int64(len(contents))}}, contents)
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
		{"f\u202egpj.exe", ""}, // shows as fexe.jpg
		{strings.Repeat("x", 256), ""},
	} {
		parent := t.TempDir()
		dst := filepath.Join(parent, "dst")
		write(t, filepath.Join(dst, "keep"), "keep")
		sendErr, recvErr := exchange(t, fileOf(t, tc.offered, []byte("evil")), receiveOptions(dst))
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
		exchange(t, sendOffer(t, offer{Directory: &directoryOffer{Mode: zipMode, Dirname: "../../evil", Zipsize: int64(len(zipOf(t))), Numbytes: 0}}, zipOf(t)), receiveOptions(dst))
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
			sendErr, recvErr := exchange(t, fileOf(t, "f", []byte("new")), opts)
			if (tt.want == "new") != (sendErr == nil && recvErr == nil) {
				t.Errorf("errors: %v, %v", sendErr, recvErr)
			}
			check(t, filepath.Join(dir, "f"), tt.want)
			if got := list(t, dir); got != "f" {
				t.Errorf("left behind: %s", got)
			}
		})
	}
	t.Run("hidden names", func(t *testing.T) {
		dir := t.TempDir()
		sender := func() func(context.Context, *rendezvous.Session) error { return fileOf(t, ".profile", []byte("new")) }
		if _, err := exchange(t, sender(), receiveOptions(dir)); !errors.Is(err, ErrRejected) || list(t, dir) != "" {
			t.Errorf("accepted without asking: %v", err)
		}
		opts := receiveOptions(dir)
		opts.Accept, opts.Confirm = false, yes
		if _, err := exchange(t, sender(), opts); err != nil {
			t.Error(err)
		}
		if _, err := exchange(t, sender(), receiveOptions(filepath.Join(dir, ".own"))); err != nil {
			t.Error(err)
		}
		if got := list(t, dir); got != ".own .profile" {
			t.Error(got)
		}
	})
	t.Run("a path through a link", func(t *testing.T) {
		// link/../f is a/f, not f.
		dir := t.TempDir()
		write(t, filepath.Join(dir, "a/b/x"), "")
		write(t, filepath.Join(dir, "f"), "unrelated")
		write(t, filepath.Join(dir, "a/f"), "old")
		if err := os.Symlink("a/b", filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		for _, output := range []string{"/link/../f", "/link/.."} {
			opts := receiveOptions(dir + output)
			opts.Accept, opts.Confirm = false, yes
			if _, err := exchange(t, fileOf(t, "f", []byte("new"+output)), opts); err != nil {
				t.Error(err)
			}
			check(t, filepath.Join(dir, "a/f"), "new"+output)
			check(t, filepath.Join(dir, "f"), "unrelated")
		}
	})
	t.Run("a link is not followed", func(t *testing.T) {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "target"), "old")
		if err := os.Symlink("target", filepath.Join(dir, "f")); err != nil {
			t.Fatal(err)
		}
		if _, err := exchange(t, fileOf(t, "f", []byte("new")), receiveOptions(filepath.Join(dir, "f"))); err == nil {
			t.Error("replaced a link")
		}
		check(t, filepath.Join(dir, "target"), "old")
	})
	t.Run("temporary names don't clash", func(t *testing.T) {
		// "f.tmp" used to be overwritten and then renamed.
		dir := t.TempDir()
		write(t, filepath.Join(dir, "f.tmp"), "mine")
		if _, err := exchange(t, fileOf(t, "f", []byte("new")), receiveOptions(dir)); err != nil {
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
	sendErr, recvErr := exchange(t, fileOf(t, "f", []byte("x")), opts)
	if !errors.Is(recvErr, ErrRejected) || list(t, dir) != "" || !strings.Contains(asked, `file "f" (1 B)`) {
		t.Fatalf("asked %q; %v, stored %q", asked, recvErr, list(t, dir))
	}
	if sendErr == nil || !strings.Contains(sendErr.Error(), "transfer rejected") {
		t.Fatalf("sender: %v", sendErr)
	}
	// With -o, the peer's name for it can be anything.
	opts.Output = filepath.Join(dir, "mine")
	exchange(t, fileOf(t, "f\u202egpj.exe", []byte("x")), opts)
	if !strings.Contains(asked, `f\u202egpj.exe`) {
		t.Fatalf("question = %q", asked)
	}
	// Whoever writes to a pipe has no idea of the size otherwise.
	var out bytes.Buffer
	opts.Output, opts.Stdout = "", &out
	_, recvErr = exchange(t, fileOf(t, "f", []byte("x")), opts)
	if !errors.Is(recvErr, ErrRejected) || out.Len() > 0 || asked != `Receive file "f" (1 B)?` {
		t.Fatalf("to stdout: asked %q; %v, wrote %q", asked, recvErr, out.String())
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
			sendErr, recvErr := exchange(t, sendOffer(t, off, nil), receiveOptions(dir))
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
			sender := sendOffer(t, offer{File: &fileOffer{Filename: "f", Filesize: claimed}}, []byte("contents"))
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
	ctx := testContext(t)
	a, b := newSessions(t, ctx)
	sendCtx, stopSending := context.WithCancel(ctx)
	defer stopSending()
	go sendOffer(t, offer{File: &fileOffer{Filename: "f", Filesize: 1 << 30, Resumable: true}}, []byte("stalled"))(sendCtx, a)
	recvCtx, stopReceiving := context.WithCancel(ctx)
	time.AfterFunc(300*time.Millisecond, stopReceiving)
	if err := Receive(recvCtx, b, receiveOptions(dir)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Receive = %v", err)
	}
	check(t, filepath.Join(dir, "f"+partialSuffix), "stalled")
}

// TestRefuse: Ctrl+C at a question used to leave the sender waiting forever.
func TestRefuse(t *testing.T) {
	ctx := testContext(t)
	a, b := newSessions(t, ctx)
	recvCtx, cancel := context.WithCancel(ctx)
	opts := receiveOptions(t.TempDir())
	opts.Accept = false
	opts.Confirm = func(ctx context.Context, _ string, _ bool) (bool, error) { cancel(); return false, ctx.Err() }
	errc := make(chan error, 1)
	go func() { errc <- fileOf(t, "f", []byte("x"))(ctx, a) }()
	if err := Receive(recvCtx, b, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("Receive = %v", err)
	}
	Refuse(recvCtx, b, "cancelled")
	if err := <-errc; err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("Send = %v", err)
	}
}

func TestNotEnoughSpace(t *testing.T) {
	for name, off := range map[string]offer{
		"file":      {File: &fileOffer{Filename: "f", Filesize: math.MaxInt64}},
		"directory": {Directory: &directoryOffer{Mode: zipMode, Dirname: "d", Zipsize: math.MaxInt64, Numbytes: math.MaxInt64}},
	} {
		dir := t.TempDir()
		opts := receiveOptions(dir)
		opts.Accept = false
		opts.Confirm = func(context.Context, string, bool) (bool, error) { t.Error("asked anyway"); return false, nil }
		_, recvErr := exchange(t, sendOffer(t, off, nil), opts)
		if recvErr == nil || !strings.Contains(recvErr.Error(), "not enough space") || list(t, dir) != "" {
			t.Errorf("%s: %v, stored %q", name, recvErr, list(t, dir))
		}
	}
}

// TestTargetAppears: a file that shows up during a transfer belongs to someone.
func TestTargetAppears(t *testing.T) {
	src := filepath.Join(t.TempDir(), "d")
	write(t, filepath.Join(src, "f"), "new")
	for name, sender := range map[string]func(context.Context, *rendezvous.Session) error{
		"file":      fileOf(t, "f", []byte("new")),
		"directory": sendPath(t, src),
	} {
		dir := t.TempDir()
		opts := receiveOptions(dir)
		opts.Status = writerFunc(func(p []byte) (int, error) {
			if strings.HasPrefix(string(p), "Receiving from") {
				write(t, filepath.Join(dir, "f"), "mine")
				write(t, filepath.Join(dir, "d"), "mine")
			}
			return len(p), nil
		})
		sendErr, recvErr := exchange(t, sender, opts)
		if sendErr == nil || recvErr == nil {
			t.Errorf("%s: %v, %v", name, sendErr, recvErr)
			continue
		}
		check(t, filepath.Join(dir, "f"), "mine")
		check(t, filepath.Join(dir, "d"), "mine")
		_, where, _ := strings.Cut(recvErr.Error(), "what arrived is in \"")
		where, _, _ = strings.Cut(where, "\"")
		if name == "directory" {
			// Its permissions come last, so until then nobody may look inside.
			if st, err := os.Stat(filepath.Dir(where)); err != nil || st.Mode().Perm() != 0o700 {
				t.Errorf("unpacked in a directory with mode %v, %v", st.Mode(), err)
			}
			where = filepath.Join(where, "f")
		}
		check(t, where, "new")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// TestReplacingKeepsPermissions: others must not be able to read a private file,
// not even before it is complete.
func TestReplacingKeepsPermissions(t *testing.T) {
	mode := func(path string) os.FileMode {
		st, err := os.Stat(path)
		if err != nil {
			t.Error(err)
			return 0
		}
		return st.Mode().Perm()
	}
	for _, old := range []os.FileMode{0o600, 0o640, 0o755} {
		for _, resume := range []bool{false, true} {
			path := filepath.Join(t.TempDir(), "f")
			write(t, path, "old")
			os.Chmod(path, old)
			if resume {
				write(t, partialPath(path), "n")
			}
			opts := receiveOptions(path)
			opts.Resume = resume
			var during os.FileMode
			opts.Status = writerFunc(func(p []byte) (int, error) {
				if strings.HasPrefix(string(p), "Receiving from") || strings.HasPrefix(string(p), "Resuming at") {
					during = mode(partialPath(path))
				}
				return len(p), nil
			})
			off := offer{File: &fileOffer{Filename: "f", Filesize: 3, Resumable: true}}
			if _, err := exchange(t, sendOffer(t, off, []byte("new")), opts); err != nil {
				t.Fatal(err)
			}
			check(t, path, "new")
			if after := mode(path); during != 0o600 || after != old {
				t.Errorf("%v (resume: %v) becomes %v, and %v on the way", old, resume, after, during)
			}
		}
	}
}

// TestPeerGivesUpWhileConnecting: it used to take a minute to find out.
func TestPeerGivesUpWhileConnecting(t *testing.T) {
	hints := transit.Hints{}
	name, ok := "f", "ok"
	for side, run := range map[string]func(ctx context.Context, us, peer *rendezvous.Session) error{
		"receiver": func(ctx context.Context, us, peer *rendezvous.Session) error {
			go send(ctx, peer, message{Transit: &hints, Offer: &offer{File: &fileOffer{Filename: name}}})
			return Receive(ctx, us, receiveOptions(t.TempDir()))
		},
		"sender": func(ctx context.Context, us, peer *rendezvous.Session) error {
			go send(ctx, peer, message{Transit: &hints, Answer: &answer{FileAck: ok}})
			return fileOf(t, name, nil)(ctx, us)
		},
	} {
		ctx := testContext(t)
		us, peer := newSessions(t, ctx)
		time.AfterFunc(300*time.Millisecond, func() { Refuse(ctx, peer, "cancelled") })
		err := run(ctx, us, peer)
		if err == nil || !strings.Contains(err.Error(), `gave up: "cancelled"`) {
			t.Errorf("%s: %v", side, err)
		}
	}
}

// TestConnectWithoutMailbox: once the hints are there, it isn't needed.
func TestConnectWithoutMailbox(t *testing.T) {
	ctx := testContext(t)
	us, _ := newSessions(t, ctx)
	key := make([]byte, 32)
	a, err := transit.New(transit.RoleSender, key, loopback)
	if err != nil {
		t.Fatal(err)
	}
	b, err := transit.New(transit.RoleReceiver, key, loopback)
	if err != nil {
		t.Fatal(err)
	}
	a.AddPeerHints(b.Hints())
	us.Close(ctx, "")
	time.AfterFunc(100*time.Millisecond, func() { b.Connect(ctx) })
	pipe, err := connect(ctx, us, a)
	if err != nil {
		t.Fatal(err)
	}
	pipe.Close()
}

// TestSenderChecksTheConfirmation: the receiver says what it stored.
func TestSenderChecksTheConfirmation(t *testing.T) {
	for reply, ok := range map[ack]bool{
		{Ack: "ok"}:                  true, // from older clients
		{Ack: "ok", SHA256: "wrong"}: false,
		{Ack: "disk full"}:           false,
	} {
		ctx := testContext(t)
		us, peer := newSessions(t, ctx)
		done := make(chan error, 1)
		go func() { done <- fileOf(t, "f", []byte("x"))(ctx, us) }()
		_, hints, err := awaitOffer(ctx, peer)
		if err != nil {
			t.Fatal(err)
		}
		r := &receiver{sess: peer, hints: hints, opts: receiveOptions("")}
		pipe, err := r.connect(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pipe.ReceiveRecord(); err != nil {
			t.Fatal(err)
		}
		if err := sendRecord(pipe, reply); err != nil {
			t.Fatal(err)
		}
		if err := <-done; (err == nil) != ok {
			t.Errorf("%+v: %v", reply, err)
		}
		pipe.Close()
	}
}

func TestCheckText(t *testing.T) {
	for text, ok := range map[string]bool{
		"":             true,
		"héllo":        true,
		"latin-1 \xe9": false,
		strings.Repeat("x", rendezvous.MaxMessage):              false,
		strings.Repeat("\x01", rendezvous.MaxMessage/5):         false, // six bytes each in JSON
		strings.Repeat("x", rendezvous.MaxMessage-len("{}")*50): true,
	} {
		if err := CheckText(text); (err == nil) != ok {
			t.Errorf("%.10q (%d bytes): %v", text, len(text), err)
		}
	}
}
