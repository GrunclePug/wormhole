package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/grunclepug/rig/teststub"
	"github.com/grunclepug/wormhole/internal/relay/relaytest"
	"github.com/grunclepug/wormhole/internal/rendezvous"
	"golang.org/x/sys/unix"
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
	return startApp(t, &app{in: in, openTerminal: func() (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(terminal)), nil
	}}, args...)
}

// startApp is like start, but leaves more of the environment to the caller.
func startApp(t *testing.T, a *app, args ...string) *running {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	r := &running{stop: cancel, exit: make(chan int, 1)}
	a.version, a.err, a.listen = "test", &r.err, "127.0.0.1:0"
	if a.out == nil {
		a.out = &r.out
	}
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
	first := []string{command, "--relay-url", url}
	switch command {
	case "send", "receive", "tunnel", "ssh":
		// Never the public one, even if a direct connection takes long.
		first = append(first, "--transit-helper", "tcp:127.0.0.1:1")
	}
	return append(first, args...)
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
	recv := start(t, noInput, "", on(url, "receive", "-s", "-y", "-", "7-a-b")...)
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
		recv := start(t, noInput, "y\n", on(url, "receive", "-y", "--verify", "-", "7-a-b")...)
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

// TestChatInputFails: the listener used to think that it had everything.
func TestChatInputFails(t *testing.T) {
	url, _ := relaytest.Start(t)
	listen := start(t, noInput, "", on(url, "listen", "-s", "-c", "7-a-b")...)
	chat := start(t, strings.NewReader("one\ncaf\xe9\n"), "", on(url, "chat", "-s", "7-a-b")...)
	if c, l := chat.wait(t), listen.wait(t); c != exitFailure || l != exitFailure || listen.out.String() != "one\n" {
		t.Fatalf("exit %d, %d, received %q", c, l, listen.out.String())
	}
}

// TestInstructions: the other side needs some of our options too.
func TestInstructions(t *testing.T) {
	url, _ := relaytest.Start(t)
	send := start(t, noInput, "", on(url, "send", "--text", "x", "--verify", "--appid", "my app")...)
	want := `(?m)^    wormhole receive \S+ --relay-url ` + url + ` --transit-helper tcp:127\.0\.0\.1:1 --appid 'my app' --verify$`
	send.await(t, want)
	send.stop()
	send.wait(t)
	o := sessionOptions{relayURL: rendezvous.DefaultRelayURL, appID: "a", usualAppID: "a"}
	if got := o.forOtherSide(); got != "" {
		t.Errorf("with the defaults: %q", got)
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
	if h, c := host.wait(t), client.wait(t); h != exitSignal+2 || c != 0 {
		t.Fatalf("exit %d, %d", h, c)
	}
	client.await(t, "connection has ended")
}

func TestAnnounce(t *testing.T) {
	addr := func(ip string) net.Addr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: 80} }
	const warning = "Warning: other machines can connect to 0.0.0.0:80 too.\n"
	for _, tt := range []struct {
		addr   net.Addr
		chosen bool
		want   string
	}{
		{addr("127.0.0.1"), false, ""},
		{addr("127.0.0.1"), true, "127.0.0.1:80\n"}, // how else would a script know the port
		{addr("0.0.0.0"), true, warning + "0.0.0.0:80\n"},
	} {
		a := &app{err: new(buffer)}
		o := sessionOptions{silent: true}
		o.announce(a, tt.addr, tt.chosen)
		if got := a.err.(*buffer).String(); got != tt.want {
			t.Errorf("%v: %q", tt.addr, got)
		}
	}
}

// TestStdioOnTerminal: like any other way to receive something.
func TestStdioOnTerminal(t *testing.T) {
	url, _ := relaytest.Start(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			io.WriteString(c, "a\x1b[2Jb")
			c.Close()
		}
	}()
	host := start(t, noInput, "", on(url, "tunnel", "-c", "7-a-b", ln.Addr().String())...)
	emulator, terminal := openPTY(t)
	client := startApp(t, &app{in: terminal, out: terminal}, on(url, "tunnel", "--stdio", "7-a-b")...)
	if h, c := host.wait(t), client.wait(t); h != 0 || c != 0 {
		t.Fatalf("exit %d, %d\n%s", h, c, &client.err)
	}
	buf := make([]byte, 100)
	n, err := emulator.Read(buf)
	if got := string(buf[:n]); err != nil || got != `a\u{1b}[2Jb` {
		t.Errorf("got %q, %v", got, err)
	}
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
echo "through ssh" | "$SHELL" -c "exec $proxy"
exit 7
`)
	env.PrependPATH()
	t.Setenv("WORMHOLE_TEST_AS_PROGRAM", "1")
	t.Setenv("SHELL", "/bin/false") // may not be able to run what we quote for sh
	client := start(t, strings.NewReader(code+"\n"), "", on(url, "ssh", "me@")...)
	if exit := client.wait(t); exit != 7 || client.out.String() != "THROUGH SSH\n" {
		t.Fatalf("exit %d, got %q\n%s", exit, client.out.String(), &client.err)
	}
	host.wait(t)
	// Every user of the machine can see the arguments of a program.
	if log := strings.Join(env.CallsFor("ssh"), "\n"); !strings.Contains(log, "-l me") || strings.Contains(log, code) {
		t.Errorf("ssh ran with %s", log)
	}
}

func TestSSHArgs(t *testing.T) {
	o := sessionOptions{relayURL: "ws://h/$(touch pwned)", transit: "tcp:h:1", appID: "it's 100%", code: "7-a-b"}
	args := o.sshArgs("/opt/my tools/wormhole", "-oProxyCommand=evil")
	if got := strings.Join(args[len(args)-4:], " "); got != "-l -oProxyCommand=evil -- wormhole-peer" {
		t.Errorf("destination: %q", got)
	}
	if !strings.Contains(args[1], "100%%") {
		t.Errorf("ssh would expand the %% in %q", args[1])
	}
	// Undo what ssh and the shell do, and see whether the arguments survive.
	proxy := strings.ReplaceAll(strings.TrimPrefix(args[1], "ProxyCommand="), "%%", "%")
	out, err := exec.Command("sh", "-c", "printf '%s\\n' "+proxy).Output()
	if err != nil {
		t.Fatal(err)
	}
	want := "/opt/my tools/wormhole\ntunnel\n--stdio\n--relay-url\nws://h/$(touch pwned)\n--transit-helper\ntcp:h:1\n--appid\nit's 100%\n"
	if string(out) != want {
		t.Errorf("got  %q\nwant %q", out, want)
	}
	// Each of these keeps the user's configuration from vouching for the other
	// machine, or from giving it access to this one.
	wantOptions := "UserKnownHostsFile=/dev/null GlobalKnownHostsFile=/dev/null IgnoreUnknown=* KnownHostsCommand=none " +
		"VerifyHostKeyDNS=no StrictHostKeyChecking=ask ControlPath=none ForwardAgent=no ForwardX11=no ClearAllForwardings=yes " +
		"Tunnel=no PermitLocalCommand=no"
	var options []string
	for i := 2; i+1 < len(args)-4; i += 2 {
		if args[i] != "-o" {
			t.Fatalf("argument %d is %q", i, args[i])
		}
		options = append(options, args[i+1])
	}
	if got := strings.Join(options, " "); got != wantOptions {
		t.Errorf("options: %s", got)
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
	send := start(t, noInput, "", on(m[1], "send", "--text", "x", "-c", "7-a-b")...)
	recv := start(t, noInput, "", on(m[1], "receive", "7-a-b")...)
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
	if code := r.wait(t); code != exitSignal+2 {
		t.Errorf("exit %d", code)
	}
}

// TestInputWithoutNewline: `printf 7-a-b | wormhole receive` used to find no code.
func TestInputWithoutNewline(t *testing.T) {
	for in, want := range map[string]string{"7-a-b": "7-a-b", "7-a-b\nrest": "7-a-b", " x ": "x"} {
		if got, err := readLine(t.Context(), strings.NewReader(in)); err != nil || got != want {
			t.Errorf("readLine(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := readLine(t.Context(), noInput); err != io.EOF {
		t.Errorf("no input: %v", err)
	}
}

// TestOutputEnds: like any program in a pipeline, it ends when nobody reads its
// output any more, but not without telling the other side.
func TestOutputEnds(t *testing.T) {
	url, _ := relaytest.Start(t)
	send := start(t, strings.NewReader("x"), "", on(url, "send", "-c", "7-a-b", "--text", "-")...)
	_, recv := program(t, "sh", append([]string{"-c", `("$0" "$@"; echo "exit $?" >&2) | true`, os.Args[0]}, on(url, "receive", "7-a-b")...)...)
	recv.wait(t)
	if err := recv.err.String(); !strings.Contains(err, "exit 141") || strings.Contains(err, "wormhole:") {
		t.Errorf("stderr %q", err)
	}
	if code := send.wait(t); code != exitFailure || !strings.Contains(send.err.String(), "gave up") {
		t.Errorf("sender: exit %d, %s", code, &send.err)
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
		"ssh 0-",
		"ssh --port 2222 7-a",
		"send --text x --transit-helper nonsense",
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
	if r := start(t, noInput, "", "send", ""); r.wait(t) != exitUsage { // an unset shell variable, say
		t.Errorf("send with an empty path: %s", &r.err)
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

func TestTextFromStandardInput(t *testing.T) {
	url, _ := relaytest.Start(t)
	send := start(t, strings.NewReader("two\nlines"), "", on(url, "send", "--text", "-", "-c", "7-a-b")...)
	t.Setenv(codeVariable, "7-a-b")
	recv := start(t, noInput, "", on(url, "receive")...)
	if s, r := send.wait(t), recv.wait(t); s != 0 || r != 0 || recv.out.String() != "two\nlines\n" {
		t.Fatalf("exit %d, %d, received %q", s, r, recv.out.String())
	}
	for _, in := range []string{"", "caf\xe9", strings.Repeat("x", rendezvous.MaxMessage)} {
		r := start(t, strings.NewReader(in), "", on(url, "send", "--text", "-")...)
		if code := r.wait(t); code != exitFailure || strings.Contains(r.err.String(), "code is") {
			t.Errorf("%.10q: exit %d\n%s", in, code, &r.err)
		}
	}
}

// TestTellsTheOtherSide: whatever ends one side early must end the other too.
func TestTellsTheOtherSide(t *testing.T) {
	file := filepath.Join(t.TempDir(), "f")
	os.WriteFile(file, []byte("x"), 0o644)
	verify := `Does the other side show the same verifier\?`
	for _, tt := range []struct {
		name         string
		quits, waits []string
		question     string // to press Ctrl+C at
	}{
		{"receive", []string{"receive", "7-a-b"}, []string{"send", "-c", "7-a-b", file}, `Receive file "f"`},
		{"send --verify", []string{"send", "--verify", "-c", "7-a-b", file}, []string{"receive", "7-a-b"}, verify},
		{"chat --verify", []string{"chat", "--verify", "7-a-b"}, []string{"listen", "7-a-b"}, verify},
	} {
		t.Run(tt.name, func(t *testing.T) {
			url, _ := relaytest.Start(t)
			in, w := io.Pipe()
			defer w.Close()
			quits := startApp(t, &app{in: in, openTerminal: func() (io.ReadCloser, error) { return in, nil }}, on(url, tt.quits[0], tt.quits[1:]...)...)
			waits := start(t, noInput, "", on(url, tt.waits[0], tt.waits[1:]...)...)
			quits.await(t, tt.question)
			quits.stop()
			if q, o := quits.wait(t), waits.wait(t); q != exitSignal+2 || o != exitFailure {
				t.Errorf("exit %d, %d", q, o)
			}
			waits.await(t, `the other side gave up: "cancelled"`)
		})
	}
}

// program runs a command line in a process of its own, for tests of signals.
func program(t *testing.T, name string, args ...string) (*exec.Cmd, *running) {
	t.Helper()
	r := &running{exit: make(chan int, 1)}
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "WORMHOLE_TEST_AS_PROGRAM=1")
	cmd.Stdout, cmd.Stderr = &r.out, &r.err
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })
	go func() { cmd.Wait(); r.exit <- cmd.ProcessState.ExitCode() }()
	return cmd, r
}

func TestSignals(t *testing.T) {
	url, _ := relaytest.Start(t)
	send := on(url, "send", "--text", "x")
	for _, tt := range []struct {
		signal syscall.Signal
		exit   int
		says   bool
	}{{syscall.SIGINT, 130, true}, {syscall.SIGTERM, 143, false}, {syscall.SIGHUP, 129, false}} {
		cmd, r := program(t, os.Args[0], send...)
		r.await(t, "code is")
		cmd.Process.Signal(tt.signal)
		if code := r.wait(t); code != tt.exit || strings.Contains(r.err.String(), "Cancelled") != tt.says {
			t.Errorf("%v: exit %d\n%s", tt.signal, code, &r.err)
		}
	}

	// As nohup does.
	cmd, r := program(t, "sh", append([]string{"-c", `trap "" HUP; exec "$0" "$@"`, os.Args[0]}, send...)...)
	r.await(t, "code is")
	cmd.Process.Signal(syscall.SIGHUP)
	time.Sleep(100 * time.Millisecond)
	cmd.Process.Signal(syscall.SIGTERM)
	if code := r.wait(t); code != 143 {
		t.Errorf("exit %d, though SIGHUP was to be ignored", code)
	}
}

// openPTY returns a terminal, and the end that a terminal emulator would have.
func openPTY(t *testing.T) (emulator, terminal *os.File) {
	t.Helper()
	emulator, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { emulator.Close() })
	fd := int(emulator.Fd())
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	terminal, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { terminal.Close() })
	return emulator, terminal
}

// TestTypedAhead: an Enter that was meant for something else used to accept a
// file, because that is the default.
func TestTypedAhead(t *testing.T) {
	emulator, terminal := openPTY(t)
	if _, err := emulator.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	a := &app{err: new(buffer)}
	time.AfterFunc(300*time.Millisecond, func() { emulator.WriteString("n\n") })
	if ok, err := a.ask(t.Context(), terminal, "Accept?", true); err != nil || ok {
		t.Errorf("ask = %v, %v", ok, err)
	}
}

// TestReceiveOnTerminal: what arrives could control the terminal.
func TestReceiveOnTerminal(t *testing.T) {
	url, _ := relaytest.Start(t)
	for _, tt := range []struct{ in, send, receive string }{
		{"a\x1b[2Jb\n", "-", "-"},
		{"a\x1b[2Jb", "--text=-", "--"},
	} {
		emulator, terminal := openPTY(t)
		send := start(t, strings.NewReader(tt.in), "", on(url, "send", "-c", "7-a-b", tt.send)...)
		recv := startApp(t, &app{in: noInput, out: terminal}, on(url, "receive", "-y", tt.receive, "7-a-b")...)
		if s, r := send.wait(t), recv.wait(t); s != 0 || r != 0 {
			t.Fatalf("exit %d, %d", s, r)
		}
		buf := make([]byte, 100)
		n, err := emulator.Read(buf)
		if got := string(buf[:n]); err != nil || got != `a\u{1b}[2Jb`+"\r\n" {
			t.Errorf("%s: got %q, %v", tt.send, got, err)
		}
	}
}

func TestErrorsAreSafeToShow(t *testing.T) {
	r := start(t, noInput, "", "send", "\x1b[2J")
	if code := r.wait(t); code != exitFailure || strings.Contains(r.err.String(), "\x1b") {
		t.Errorf("exit %d, %q", code, r.err.String())
	}
}
