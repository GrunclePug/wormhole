//go:build interop

// Package interop checks wormhole against the reference Python client and
// servers. It runs with `make interop WORMHOLE_PY=<dir>`, where <dir> holds the
// wormhole and twist programs of an installation of magic-wormhole,
// magic-wormhole-mailbox-server and magic-wormhole-transit-relay. Everything
// stays on this machine.
package interop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/grunclepug/wormhole/internal/relay/relaytest"
	"github.com/grunclepug/wormhole/internal/transit"
)

var (
	goClient string
	pyDir    = os.Getenv("WORMHOLE_PY")
)

func TestMain(m *testing.M) {
	if pyDir == "" {
		println("WORMHOLE_PY must name the directory with the reference client; see the README")
		os.Exit(1)
	}
	dir, err := os.MkdirTemp("", "wormhole-interop-")
	if err != nil {
		panic(err)
	}
	goClient = filepath.Join(dir, "wormhole")
	build := exec.Command("go", "build", "-o", goClient, "../../cmd/wormhole")
	build.Stderr = os.Stderr
	code := 1
	if err := build.Run(); err == nil {
		code = m.Run()
	}
	os.RemoveAll(dir)
	os.Exit(code)
}

// servers are a mailbox server and a transit relay.
type servers struct{ mailbox, transit string }

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

func pythonServers(t *testing.T) servers {
	t.Helper()
	mailbox, transit := freePort(t), freePort(t)
	run := func(port string, args ...string) {
		cmd := exec.Command(filepath.Join(pyDir, "twist"), args...)
		cmd.Dir = t.TempDir() // it writes its database there
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		for range 200 {
			if c, err := net.Dial("tcp", "127.0.0.1:"+port); err == nil {
				c.Close()
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%v didn't start", args)
	}
	run(mailbox, "wormhole-mailbox", "--port", "tcp:"+mailbox+":interface=127.0.0.1")
	run(transit, "transitrelay", "--port", "tcp:"+transit+":interface=127.0.0.1")
	return servers{"ws://127.0.0.1:" + mailbox + "/v1", "tcp:127.0.0.1:" + transit}
}

type client struct {
	name    string
	command func(ctx context.Context, s servers, verb string, args ...string) *exec.Cmd
}

var (
	golang = client{"go", func(ctx context.Context, s servers, verb string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, goClient, append([]string{verb, "--relay-url", s.mailbox, "--transit-helper", s.transit}, args...)...)
	}}
	python = client{"python", func(ctx context.Context, s servers, verb string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, filepath.Join(pyDir, "wormhole"),
			append([]string{"--relay-url", s.mailbox, "--transit-helper", s.transit, verb, "--hide-progress"}, args...)...)
	}}
)

type outcome struct {
	stdout, stderr string
	err            error
}

// transfer runs both clients to their end.
func transfer(t *testing.T, s servers, sender, receiver client, dir, stdin string, sendArgs, recvArgs []string) (sent, received outcome) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	const code = "4-purple-sausages"
	start := func(cmd *exec.Cmd, stdin string) func() outcome {
		var stdout, stderr bytes.Buffer
		cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, strings.NewReader(stdin), &stdout, &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return func() outcome {
			err := cmd.Wait()
			return outcome{stdout.String(), stderr.String(), errors.Join(err, ctx.Err())}
		}
	}
	a := start(sender.command(ctx, s, "send", append([]string{"--code", code}, sendArgs...)...), "")
	b := start(receiver.command(ctx, s, "receive", append(recvArgs, code)...), stdin)
	return a(), b()
}

func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		info, err := d.Info()
		if err != nil || d.IsDir() {
			files[rel] = "directory"
			return err
		}
		data, err := os.ReadFile(path)
		files[rel] = info.Mode().String() + string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func equal(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// makeSource creates a few things to send.
func makeSource(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	put := func(name, contents string, mode fs.FileMode) {
		path := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(contents), mode); err != nil {
			t.Fatal(err)
		}
	}
	put("small file.txt", "höllo\n", 0o644)
	put("empty", "", 0o644)
	put("big", strings.Repeat("0123456789abcdef\x00\xff", 300_000), 0o644)
	put("tree/a.txt", "a", 0o644)
	put("tree/sub/run.sh", "#!/bin/sh\n", 0o755)
	put("tree/sub/ünïcode", strings.Repeat("x", 100_000), 0o644)
	// Without write permission, the contents have to be unpacked first.
	sub := filepath.Join(dir, "tree/sub")
	os.Chmod(sub, 0o555)
	t.Cleanup(func() { os.Chmod(sub, 0o755) })
	return dir
}

func testTransfers(t *testing.T, s servers) {
	src := makeSource(t)
	for _, pair := range [][2]client{{golang, python}, {python, golang}, {golang, golang}} {
		sender, receiver := pair[0], pair[1]
		t.Run(sender.name+" to "+receiver.name, func(t *testing.T) {
			for _, name := range []string{"small file.txt", "empty", "big", "tree"} {
				t.Run(name, func(t *testing.T) {
					dst := t.TempDir()
					t.Cleanup(func() { os.Chmod(filepath.Join(dst, "tree/sub"), 0o755) })
					sent, received := transfer(t, s, sender, receiver, dst, "", []string{filepath.Join(src, name)}, []string{"--accept-file"})
					if sent.err != nil || received.err != nil {
						t.Fatalf("sender: %v\n%s\nreceiver: %v\n%s", sent.err, sent.stderr, received.err, received.stderr)
					}
					if !equal(snapshot(t, filepath.Join(src, name)), snapshot(t, filepath.Join(dst, name))) {
						t.Error("something different arrived")
					}
				})
			}
			for name, text := range map[string]string{"text": "höllo wörld", "long text": strings.Repeat("0123456789", 10_000)} {
				t.Run(name, func(t *testing.T) {
					sent, received := transfer(t, s, sender, receiver, t.TempDir(), "", []string{"--text", text}, nil)
					if sent.err != nil || received.err != nil {
						t.Fatalf("sender: %v\n%s\nreceiver: %v\n%s", sent.err, sent.stderr, received.err, received.stderr)
					}
					if received.stdout != text+"\n" {
						t.Errorf("received %.60q", received.stdout)
					}
				})
			}
			t.Run("refused", func(t *testing.T) {
				dst := t.TempDir()
				sent, received := transfer(t, s, sender, receiver, dst, "n\n", []string{filepath.Join(src, "big")}, nil)
				if sent.err == nil || received.err == nil || errors.Is(sent.err, context.DeadlineExceeded) || errors.Is(received.err, context.DeadlineExceeded) {
					t.Errorf("sender: %v\n%s\nreceiver: %v\n%s", sent.err, sent.stderr, received.err, received.stderr)
				}
				if got := snapshot(t, dst); len(got) != 1 {
					t.Errorf("stored %d entries", len(got)-1)
				}
			})
		})
	}
}

func TestThroughPythonServers(t *testing.T) { testTransfers(t, pythonServers(t)) }

func TestThroughOwnRelay(t *testing.T) {
	mailbox, transit := relaytest.Start(t)
	testTransfers(t, servers{mailbox, transit})
}

// TestTransitRelayOnly keeps the clients from connecting directly.
func TestTransitRelayOnly(t *testing.T) {
	own := servers{}
	own.mailbox, own.transit = relaytest.Start(t)
	src := makeSource(t)
	noListen := client{"python", func(ctx context.Context, s servers, verb string, args ...string) *exec.Cmd {
		cmd := python.command(ctx, s, verb, append([]string{"--no-listen"}, args...)...)
		return cmd
	}}
	for name, s := range map[string]servers{"python relay": pythonServers(t), "own relay": own} {
		t.Run(name, func(t *testing.T) {
			dst := t.TempDir()
			sent, received := transfer(t, s, noListen, noListen, dst, "", []string{filepath.Join(src, "big")}, []string{"--accept-file"})
			if sent.err != nil || received.err != nil {
				t.Fatalf("sender: %v\n%s\nreceiver: %v\n%s", sent.err, sent.stderr, received.err, received.stderr)
			}
			if !strings.Contains(sent.stderr+received.stderr, "relay") {
				t.Errorf("not through the relay?\n%s\n%s", sent.stderr, received.stderr)
			}
			if !equal(snapshot(t, filepath.Join(src, "big")), snapshot(t, filepath.Join(dst, "big"))) {
				t.Error("something different arrived")
			}
		})
	}
}

// TestOwnTransitThroughPythonRelay is the same for our side of the relay's
// protocol, which the program itself only uses if nothing better works.
func TestOwnTransitThroughPythonRelay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	opts := transit.Options{Relay: pythonServers(t).transit, Listen: "127.0.0.1:0"}
	key := bytes.Repeat([]byte{7}, 32)
	open := func(role transit.Role) *transit.Transit {
		tr, err := transit.New(role, key, opts)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tr.Close)
		return tr
	}
	relayOnly := func(h transit.Hints) transit.Hints {
		h.Hints = slices.DeleteFunc(h.Hints, func(raw json.RawMessage) bool { return !bytes.Contains(raw, []byte("relay-v1")) })
		return h
	}
	a, b := open(transit.RoleSender), open(transit.RoleReceiver)
	a.AddPeerHints(relayOnly(b.Hints()))
	b.AddPeerHints(relayOnly(a.Hints()))
	errc := make(chan error, 1)
	go func() {
		pipe, err := a.Connect(ctx)
		if err == nil {
			defer pipe.Close()
			err = pipe.SendRecord([]byte("hello"))
		}
		errc <- err
	}()
	pipe, err := b.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()
	if "tcp:"+pipe.RemoteAddr().String() != opts.Relay {
		t.Errorf("connected to %s, not to the relay", pipe.RemoteAddr())
	}
	if got, err := pipe.ReceiveRecord(); err != nil || string(got) != "hello" {
		t.Errorf("got %q, %v", got, err)
	}
	if err := <-errc; err != nil {
		t.Error(err)
	}
}
