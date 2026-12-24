package cli

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grunclepug/rig/teststub"
	"github.com/grunclepug/wormhole/internal/relay/relaytest"
	"github.com/grunclepug/wormhole/internal/rendezvous"
)

// TestMain lets the test binary stand in for wormhole, for the commands that
// run it as another process.
func TestMain(m *testing.M) {
	if os.Getenv("WORMHOLE_TEST_AS_PROGRAM") != "" {
		a := &app{version: "test", in: os.Stdin, out: os.Stdout, err: os.Stderr, listen: "127.0.0.1:0", openTerminal: openTerminal}
		os.Exit(a.main(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// buffer is a bytes.Buffer that can be read while a command writes to it.
type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type running struct {
	out, err buffer
	stop     context.CancelFunc
	exit     chan int
}

// start runs a command line in this process.
func start(t *testing.T, in io.Reader, terminal string, args ...string) *running {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	r := &running{stop: cancel, exit: make(chan int, 1)}
	a := &app{version: "test", in: in, out: &r.out, err: &r.err, listen: "127.0.0.1:0", openTerminal: func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(terminal)), nil
	}}
	go func() { r.exit <- a.run(ctx, args) }()
	return r
}

func (r *running) wait(t *testing.T) int {
	t.Helper()
	select {
	case code := <-r.exit:
		return code
	case <-time.After(15 * time.Second):
		t.Fatalf("still running; stderr:\n%s", r.err.String())
		return 0
	}
}

func (r *running) await(t *testing.T, pattern string) []string {
	t.Helper()
	re := regexp.MustCompile(pattern)
	for range 1000 {
		if m := re.FindStringSubmatch(r.err.String()); m != nil {
			return m
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no %q in stderr:\n%s", pattern, r.err.String())
	return nil
}

var noInput = strings.NewReader("")

// on returns the arguments for a command that uses the given relay.
func on(url string, command string, args ...string) []string {
	return append([]string{command, "--relay-url", url}, args...)
}

func TestText(t *testing.T) {
	url, _ := relaytest.Start(t)
	send := start(t, noInput, "", on(url, "send", "--text", "hello\x1b[2J")...)
	code := send.await(t, `Wormhole code is: (\S+)`)[1]
	recv := start(t, noInput, "", on(url, "receive", code)...)
	if s, r := send.wait(t), recv.wait(t); s != 0 || r != 0 {
		t.Fatalf("exit %d, %d\n%s\n%s", s, r, &send.err, &recv.err)
	}
	// Not a terminal, so the text arrives as it is.
	if got := recv.out.String(); got != "hello\x1b[2J\n" {
		t.Fatalf("got %q", got)
	}
}

func TestFileWithPrompts(t *testing.T) {
	url, _ := relaytest.Start(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "notes.txt")
	os.WriteFile(path, []byte("contents"), 0o644)
	os.Mkdir(filepath.Join(dir, "in"), 0o755)

	// Options work on either side of the file name.
	send := start(t, noInput, "", on(url, "send", path, "-c", "7-a-b", "--qr")...)
	recv := start(t, strings.NewReader("7-a-b\nmaybe\ny\n"), "", on(url, "receive", "-o", filepath.Join(dir, "in"))...)
	if s, r := send.wait(t), recv.wait(t); s != 0 || r != 0 {
		t.Fatalf("exit %d, %d\n%s\n%s", s, r, &send.err, &recv.err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "in", "notes.txt")); err != nil || string(got) != "contents" {
		t.Fatalf("got %q, %v", got, err)
	}
	if !strings.Contains(send.err.String(), "▀") {
		t.Error("no QR code")
	}
	if strings.Contains(recv.err.String(), "[====") {
		t.Error("progress bar, though standard error isn't a terminal")
	}
}

func TestNoAnswerMeansNo(t *testing.T) {
	url, _ := relaytest.Start(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "notes.txt")
	os.WriteFile(path, []byte("contents"), 0o644)
	send := start(t, noInput, "", on(url, "send", "-c", "7-a-b", path)...)
	recv := start(t, noInput, "", on(url, "receive", "-o", filepath.Join(dir, "new"), "7-a-b")...)
	if s, r := send.wait(t), recv.wait(t); s != exitFailure || r != exitFailure {
		t.Fatalf("exit %d, %d\n%s\n%s", s, r, &send.err, &recv.err)
	}
}

func TestPipeline(t *testing.T) {
	url, _ := relaytest.Start(t)
	data := strings.Repeat("binary \x00\xff data\n", 50_000)
	send := start(t, strings.NewReader(data), "", on(url, "send", "-s", "-c", "7-a-b", "-")...)
	recv := start(t, noInput, "", on(url, "receive", "-s", "-", "7-a-b")...)
	if s, r := send.wait(t), recv.wait(t); s != 0 || r != 0 {
		t.Fatalf("exit %d, %d\n%s\n%s", s, r, &send.err, &recv.err)
	}
	if recv.out.String() != data {
		t.Error("different data came out")
	}
	if got := send.err.String() + recv.err.String(); got != "" {
		t.Errorf("--silent printed %q", got)
	}
}

func TestVerify(t *testing.T) {
	for _, tt := range []struct {
		answer string
		exit   int
	}{{"y\n", 0}, {"n\n", exitFailure}, {"\n", exitFailure}, {"", exitFailure}} {
		url, _ := relaytest.Start(t)
		// --silent must not hide it, and the answer must not come from the input.
		send := start(t, strings.NewReader("y\ny\n"), tt.answer, on(url, "send", "-s", "--verify", "-c", "7-a-b", "-")...)
		recv := start(t, noInput, "y\n", on(url, "receive", "--verify", "-", "7-a-b")...)
		s, r := send.wait(t), recv.wait(t)
		if s != tt.exit || r != tt.exit {
			t.Errorf("answer %q: exit %d, %d; want %d\n%s\n%s", tt.answer, s, r, tt.exit, &send.err, &recv.err)
		}
		a, b := send.await(t, `Verifier: ([0-9a-f]{64})`), recv.await(t, `Verifier: ([0-9a-f]{64})`)
		if a[1] != b[1] {
			t.Error("the two sides show different verifiers")
		}
		if want := map[bool]string{true: "y\ny\n"}[tt.exit == 0]; recv.out.String() != want {
			t.Errorf("answer %q: received %q", tt.answer, recv.out.String())
		}
	}
}

func TestWrongCode(t *testing.T) {
	url, _ := relaytest.Start(t)
	send := start(t, noInput, "", on(url, "send", "--text", "secret", "-c", "7-a-b")...)
	recv := start(t, noInput, "", on(url, "receive", "7-a-c")...)
	if s, r := send.wait(t), recv.wait(t); s != exitFailure || r != exitFailure || recv.out.String() != "" {
		t.Fatalf("exit %d, %d, received %q", s, r, recv.out.String())
	}
	recv.await(t, "codes don't match")
}

func TestChatPipeline(t *testing.T) {
	url, _ := relaytest.Start(t)
	listen := start(t, noInput, "", on(url, "listen", "-s")...)
	code := listen.await(t, `^(\S+)\n`)[1]
	chat := start(t, strings.NewReader("one\ntwo\n"), "", on(url, "chat", "-s", code)...)
	if c, l := chat.wait(t), listen.wait(t); c != 0 || l != 0 || listen.out.String() != "one\ntwo\n" {
		t.Fatalf("exit %d, %d, received %q", c, l, listen.out.String())
	}
}

func TestZeroMode(t *testing.T) {
	url, _ := relaytest.Start(t)
	send := start(t, noInput, "", on(url, "send", "--text", "hi", "-0")...)
	recv := start(t, noInput, "", on(url, "receive", "-0")...)
	if s, r := send.wait(t), recv.wait(t); s != 0 || r != 0 || recv.out.String() != "hi\n" {
		t.Fatalf("exit %d, %d, received %q", s, r, recv.out.String())
	}
	send.await(t, "Warning: the code 0- is public")
}

// echoServer answers one line in upper case per connection.
func echoServer(t *testing.T) (port string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				if line, err := readLine(context.Background(), c); err == nil {
					io.WriteString(c, strings.ToUpper(line)+"\n")
				}
			}()
		}
	}()
	_, port, _ = net.SplitHostPort(ln.Addr().String())
	return port
}

func TestTunnel(t *testing.T) {
	url, transitAddr := relaytest.Start(t)
	host := start(t, noInput, "", on(url, "tunnel", "--transit-helper", transitAddr, echoServer(t))...)
	code := host.await(t, `tunnel --listen <port> (\S+)`)[1]
	client := start(t, noInput, "", on(url, "tunnel", "--transit-helper", transitAddr, "-l", "0", code)...)
	addr := client.await(t, `Use (127\.0\.0\.1:\d+) to reach`)[1]
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	io.WriteString(conn, "hello\n")
	if got, err := io.ReadAll(conn); err != nil || string(got) != "HELLO\n" {
		t.Fatalf("got %q, %v", got, err)
	}
	host.stop()
	if h, c := host.wait(t), client.wait(t); h != exitCancelled || c != 0 {
		t.Fatalf("exit %d, %d", h, c)
	}
	client.await(t, "other side closed the tunnel")
}

func TestTunnelWarnsAboutOtherInterfaces(t *testing.T) {
	url, _ := relaytest.Start(t)
	host := start(t, noInput, "", on(url, "tunnel", "-c", "7-a-b", echoServer(t))...)
	client := start(t, noInput, "", on(url, "tunnel", "-s", "-l", "0.0.0.0:0", "7-a-b")...)
	client.await(t, "Warning: other machines can connect")
	client.stop()
	client.wait(t)
	host.wait(t)
}

// TestSSH has a stand-in for ssh that runs the ProxyCommand the way ssh does.
func TestSSH(t *testing.T) {
	url, _ := relaytest.Start(t)
	host := start(t, noInput, "", on(url, "ssh", "--serve", "--port", echoServer(t))...)
	code := host.await(t, `wormhole ssh \[user@\](\S+)`)[1]

	env := teststub.New(t)
	env.WriteLogged("ssh", `
for arg; do
	case $arg in ProxyCommand=*) proxy=$(printf %s "${arg#ProxyCommand=}" | sed 's/%%/%/g');; esac
done
echo "through ssh" | sh -c "$proxy"
exit 7
`)
	env.PrependPATH()
	t.Setenv("WORMHOLE_TEST_AS_PROGRAM", "1")
	client := start(t, noInput, "", on(url, "ssh", "me@"+code)...)
	if exit := client.wait(t); exit != 7 || client.out.String() != "THROUGH SSH\n" {
		t.Fatalf("exit %d, got %q\n%s", exit, client.out.String(), &client.err)
	}
	host.wait(t)
}

func TestSSHArgs(t *testing.T) {
	o := sessionOptions{relayURL: "ws://h/$(touch pwned)", transit: "tcp:h:1", appID: "it's 100%", code: "7-a;b"}
	args := o.sshArgs("/opt/my tools/wormhole", "-oProxyCommand=evil")
	if got := strings.Join(args[len(args)-4:], " "); got != "-l -oProxyCommand=evil -- wormhole-peer" {
		t.Errorf("destination: %q", got)
	}
	// Undo what ssh and the shell do, and see whether the arguments survive.
	proxy := strings.ReplaceAll(strings.TrimPrefix(args[1], "ProxyCommand=exec "), "%%", "%")
	out, err := exec.Command("sh", "-c", "printf '%s\\n' "+proxy).Output()
	if err != nil {
		t.Fatal(err)
	}
	want := "/opt/my tools/wormhole\ntunnel\n--stdio\n--relay-url\nws://h/$(touch pwned)\n--transit-helper\ntcp:h:1\n--appid\nit's 100%\n--code\n7-a;b\n"
	if string(out) != want {
		t.Errorf("got  %q\nwant %q", out, want)
	}
}

// TestClip never touches a real clipboard: PATH holds nothing but stand-ins.
func TestClip(t *testing.T) {
	url, _ := relaytest.Start(t)
	env := teststub.New(t)
	stored := filepath.Join(env.StateDir, "clipboard")
	env.PassThrough("cat")
	env.Write("wl-paste", "printf 'copied text'")
	env.Write("wl-copy", "cat > '"+stored+"'")
	env.IsolatePATH()
	t.Setenv("WAYLAND_DISPLAY", "stand-in")
	t.Setenv("DISPLAY", "")

	send := start(t, noInput, "", on(url, "clip")...)
	code := send.await(t, `wormhole clip receive (\S+)`)[1]
	recv := start(t, noInput, "", on(url, "clip", "receive", code)...)
	if s, r := send.wait(t), recv.wait(t); s != 0 || r != 0 {
		t.Fatalf("exit %d, %d\n%s\n%s", s, r, &send.err, &recv.err)
	}
	if got, err := os.ReadFile(stored); err != nil || string(got) != "copied text" {
		t.Fatalf("got %q, %v", got, err)
	}

	t.Setenv("WAYLAND_DISPLAY", "")
	if r := start(t, noInput, "", on(url, "clip", "receive", "7-a-b")...); r.wait(t) != exitFailure {
		t.Error("no error without a clipboard")
	}
}

func TestRelayCommand(t *testing.T) {
	r := start(t, noInput, "", "relay", "--ws-port", "0", "--transit-port", "0")
	m := r.await(t, `--relay-url (ws://127\.0\.0\.1:\d+/v1) --transit-helper (tcp:127\.0\.0\.1:\d+)`)
	send := start(t, noInput, "", "send", "--relay-url", m[1], "--text", "x", "-c", "7-a-b")
	recv := start(t, noInput, "", "receive", "--relay-url", m[1], "7-a-b")
	if s, r := send.wait(t), recv.wait(t); s != 0 || r != 0 {
		t.Fatalf("exit %d, %d", s, r)
	}
	r.stop()
	if code := r.wait(t); code != 0 {
		t.Errorf("exit %d", code)
	}
}

func TestCancelWhileAsking(t *testing.T) {
	in, w := io.Pipe()
	defer w.Close()
	r := start(t, in, "", "receive")
	r.await(t, "Enter the wormhole code")
	r.stop()
	if code := r.wait(t); code != exitCancelled {
		t.Errorf("exit %d", code)
	}
}

func TestUsageErrors(t *testing.T) {
	file := filepath.Join(t.TempDir(), "f")
	os.WriteFile(file, nil, 0o644)
	for _, args := range []string{
		"",
		"frobnicate",
		"send",
		"send a b",
		"send --text x " + file,
		"send --frobnicate",
		"send --text x --code-length 0",
		"send --text x -c nonsense",
		"send --text x -c 7-a -0",
		"receive 7-a 7-b",
		"receive -c 7-a 7-b",
		"receive myservice",
		"chat 7-a b",
		"clip send 7-a-b",
		"tunnel",
		"tunnel http",
		"tunnel 99999",
		"tunnel 3000 7-a-b",
		"tunnel --stdio",
		"tunnel -l 0 --stdio 7-a",
		"tunnel -c 0- 3000",
		"tunnel -l 0 0-",
		"tunnel -0 3000",
		"ssh",
		"ssh 0-",
		"ssh --serve x",
		"relay x",
		"menu x",
		"help frobnicate",
	} {
		r := start(t, noInput, "", strings.Fields(args)...)
		if code := r.wait(t); code != exitUsage {
			t.Errorf("wormhole %s: exit %d\n%s", args, code, &r.err)
		}
	}
	// Anything wrong with the source shows before there is a code.
	r := start(t, noInput, "", "send", "/nonexistent")
	if code := r.wait(t); code != exitFailure || strings.Contains(r.err.String(), "code is") {
		t.Errorf("exit %d\n%s", code, &r.err)
	}
}

func TestHelp(t *testing.T) {
	for _, args := range []string{"help", "--help", "-h", "version", "--version"} {
		r := start(t, noInput, "", args)
		if code := r.wait(t); code != 0 || r.out.String() == "" || r.err.String() != "" {
			t.Errorf("%s: exit %d, %q", args, code, r.err.String())
		}
	}
	for _, c := range commands() {
		for _, args := range [][]string{{"help", c.name}, {c.name, "--help"}, {c.name, "-h"}} {
			r := start(t, noInput, "", args...)
			if code := r.wait(t); code != 0 || !strings.Contains(r.out.String(), "wormhole "+c.name) {
				t.Errorf("%v: exit %d, %q", args, code, r.out.String())
			}
		}
		for l := range strings.Lines(c.help()) {
			if len(l) > 101 {
				t.Errorf("%s --help has a line of %d characters: %s", c.name, len(l), l)
			}
		}
	}
}

func TestCodeURI(t *testing.T) {
	if got := codeURI("7-a-b", rendezvous.DefaultRelayURL); got != "wormhole-transfer:7-a-b" {
		t.Errorf("got %q", got)
	}
	if got := codeURI("7-a-b", "ws://h:4000/v1"); got != "wormhole-transfer:7-a-b?rendezvous=ws%3A%2F%2Fh%3A4000%2Fv1" {
		t.Errorf("got %q", got)
	}
}
