package main

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/grunclepug/wormhole/internal/chat"
	"github.com/grunclepug/wormhole/internal/clip"
	"github.com/grunclepug/wormhole/internal/relay"
	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transfer"
	"github.com/grunclepug/wormhole/internal/transit"
	"github.com/grunclepug/wormhole/internal/tunnel"
	"github.com/hashicorp/yamux"
	"github.com/skip2/go-qrcode"
)

// Version is set at build time with -ldflags "-X main.Version=...".
var Version = "dev"

func printUsage() {
	fmt.Fprintf(os.Stderr, `Usage:
  wormhole send [options] <file|directory|->
  wormhole receive [options] [-] [code]
  wormhole chat [options] [code]
  wormhole listen [options] [code]
  wormhole tunnel [options] <target-port>
  wormhole tunnel [options] --listen <local-port> [code]
  wormhole clip [options] [send|receive] [code]
  wormhole ssh [options] [user@]<code>
  wormhole relay [options]
  wormhole menu

Commands:
  menu      Interactive terminal menu wizard with live help and configuration
  send      Send a file, directory, stdin stream, or text message
  receive   Receive a payload, text message, or pipe to stdout
  chat      Start an interactive encrypted two-way terminal chat
  listen    Listen-only mode: receive and stream messages to stdout
  tunnel    Encrypted peer-to-peer TCP port forwarding tunnel
  clip      Send or receive text directly to/from system clipboard
  ssh       Connect or host an encrypted SSH terminal over Wormhole
  relay     Run a standalone WebSocket Mailbox and TCP Transit server

Global Options:
  --relay-url <url>         WebSocket Mailbox relay URL (default: %s)
  --transit-helper <addr>   TCP Transit relay endpoint (default: %s)
  --appid <id>              Application ID scoping the wormhole (default: %s)
  --qr                      Display terminal ASCII QR code for code
  --verify                  Display verifier comparison string
  -s, --silent              Silent mode: suppress status messages and banners
  -q, --hide-progress       Disable progress bars

Predefined Codes & Automation:
  -0, --zeromode            Use code '0-' (predefined channel, zero security)
  -c, --code <code>         Predefined custom code (e.g. 'myservice', '42-mysecret')

Send Options:
  --text <msg>              Send a text message
  --code-length <num>       Number of words in generated code (default: 2)
  --qr                      Display QR code
  -0, --zeromode            Use code '0-'
  -c, --code <code>         Specify custom code instead of generating one

Receive Options:
  -o, --output-file <path>  Destination filename or directory
  -y, --accept-file         Accept transfers and overwrite existing files without confirmation
  -r, --resume              Resume an interrupted file transfer from existing partial file
  -0, --zeromode            Use code '0-'
  -c, --code <code>         Specify code manually (or pass as argument)

Chat / Listen Options:
  --listen, --receive-only  One-way mode: only receive messages from peer
  -s, --silent              Output only raw message text to stdout, suppress all headers
  --qr                      Display QR code
  -0, --zeromode            Use code '0-'
  -c, --code <code>         Specify custom code instead of generating one

Tunnel Options:
  --listen, -l <port>       Local port to listen on and forward to remote target
  --stdio                   Bridge stdin/stdout to stream (for SSH ProxyCommand)
  --qr                      Display QR code

Clipboard Options:
  wormhole clip [send]      Send system clipboard contents
  wormhole clip receive     Receive text and copy directly into system clipboard
  --qr                      Display QR code

SSH Options:
  wormhole ssh --serve      Expose local SSH daemon port 22 across wormhole
  wormhole ssh [user@]<code> Connect to remote SSH host through wormhole tunnel

Relay Server Options:
  --ws-port <port>          Mailbox WebSocket port (default: 4000)
  --transit-port <port>     Transit Helper TCP port (default: 4001)
  --host <interface>        Listen address (default: 0.0.0.0)
`, rendezvous.DefaultRelayURL, transit.DefaultTransitRelay, rendezvous.DefaultAppID)
}

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	var err error
	switch cmd {
	case "menu":
		err = runMenu(ctx, args)
	case "send":
		err = runSend(ctx, args)
	case "receive", "rx":
		err = runReceive(ctx, args)
	case "chat":
		err = runChat(ctx, args)
	case "listen":
		err = runChat(ctx, append([]string{"--listen"}, args...))
	case "tunnel":
		err = runTunnel(ctx, args)
	case "clip":
		err = runClip(ctx, args)
	case "ssh":
		err = runSSH(ctx, args)
	case "ssh-serve":
		err = runSSH(ctx, append([]string{"--serve"}, args...))
	case "relay":
		err = runRelay(ctx, args)
	case "version", "--version":
		fmt.Println("wormhole", Version)
		return
	case "help", "-h", "--help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", cmd)
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "\nCancelled.")
			os.Exit(130)
		}
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func runSend(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var relayURL string
	var transitRelay string
	var appID string
	var textMsg string
	var codeLength int
	var manualCode string
	var zeroMode bool
	var showQR bool
	var verify bool
	var hideProgress bool
	var silent bool

	fs.StringVar(&relayURL, "relay-url", rendezvous.DefaultRelayURL, "Relay URL")
	fs.StringVar(&transitRelay, "transit-helper", transit.DefaultTransitRelay, "Transit Helper")
	fs.StringVar(&appID, "appid", rendezvous.DefaultAppID, "Application ID")
	fs.StringVar(&textMsg, "text", "", "Text message to send")
	fs.IntVar(&codeLength, "code-length", 2, "Length of words")
	fs.StringVar(&manualCode, "c", "", "Manual code")
	fs.StringVar(&manualCode, "code", "", "Manual code")
	fs.BoolVar(&zeroMode, "0", false, "Zero mode (code '0-')")
	fs.BoolVar(&zeroMode, "zeromode", false, "Zero mode (code '0-')")
	fs.BoolVar(&showQR, "qr", false, "Display QR code")
	fs.BoolVar(&verify, "verify", false, "Verify key")
	fs.BoolVar(&hideProgress, "q", false, "Quiet mode")
	fs.BoolVar(&hideProgress, "hide-progress", false, "Quiet mode")
	fs.BoolVar(&silent, "s", false, "Silent mode")
	fs.BoolVar(&silent, "silent", false, "Silent mode")

	if err := fs.Parse(args); err != nil {
		return err
	}

	if silent {
		hideProgress = true
	}

	trailing := fs.Args()
	filtered := make([]string, 0, len(trailing))
	for _, arg := range trailing {
		if arg == "-0" || arg == "--zeromode" {
			zeroMode = true
		} else {
			filtered = append(filtered, arg)
		}
	}
	trailing = filtered

	var target string
	if len(trailing) > 0 {
		target = trailing[0]
	}

	if textMsg == "" && target == "" {
		fmt.Fprintln(os.Stderr, "Must specify a file, directory, '-' for stdin, or --text <msg>")
		return errors.New("missing send target")
	}

	var sess *rendezvous.Session
	var code string
	var err error

	if zeroMode {
		code = "0-"
	} else if manualCode != "" {
		code = manualCode
	}

	if code != "" {
		sess, err = rendezvous.NewSessionWithCode(ctx, relayURL, appID, code)
	} else {
		sess, code, err = rendezvous.NewSenderSession(ctx, relayURL, appID, codeLength)
	}
	if err != nil {
		return fmt.Errorf("starting wormhole session: %w", err)
	}

	if silent {
		if manualCode == "" && !zeroMode {
			fmt.Fprintln(os.Stderr, code)
		}
	} else {
		fmt.Fprintf(os.Stderr, "Wormhole code is: %s\n", code)
		if showQR {
			printQRCode(code)
		}
		fmt.Fprintln(os.Stderr, "On the other computer, please run:")
		fmt.Fprintln(os.Stderr)
		if target == "-" {
			if zeroMode {
				fmt.Fprintf(os.Stderr, "    wormhole receive -0 -\n")
			} else {
				fmt.Fprintf(os.Stderr, "    wormhole receive - %s\n", code)
			}
		} else {
			if zeroMode {
				fmt.Fprintf(os.Stderr, "    wormhole receive -0\n")
			} else {
				fmt.Fprintf(os.Stderr, "    wormhole receive %s\n", code)
			}
		}
		fmt.Fprintln(os.Stderr)
	}

	var stdinFile *os.File
	var stdinSize int64
	var stdinErr error
	var stdinDone chan struct{}

	if target == "-" {
		stdinDone = make(chan struct{})
		tmp, err := os.CreateTemp("", "wormhole-stdin-*")
		if err != nil {
			return fmt.Errorf("creating temp file for stdin: %w", err)
		}
		stdinFile = tmp
		defer func() {
			_ = stdinFile.Close()
			_ = os.Remove(stdinFile.Name())
		}()

		if isTerminal(os.Stdin) {
			fmt.Fprintln(os.Stderr, "Reading from stdin (press Ctrl+D when finished)...")
		}

		go func() {
			defer close(stdinDone)
			n, err := io.Copy(stdinFile, os.Stdin)
			if err != nil {
				stdinErr = fmt.Errorf("reading stdin: %w", err)
				return
			}
			if _, err := stdinFile.Seek(0, io.SeekStart); err != nil {
				stdinErr = err
				return
			}
			stdinSize = n
		}()
	}

	_, verifier, err := sess.EstablishKey(ctx)
	if err != nil {
		return fmt.Errorf("establishing key: %w", err)
	}

	if verify {
		fmt.Fprintf(os.Stderr, "Verifier: %s\n", hex.EncodeToString(verifier))
	}

	var progressWriter io.Writer = os.Stderr
	if hideProgress {
		progressWriter = nil
	}

	// Route send type
	if textMsg != "" {
		return transfer.SendText(ctx, sess, textMsg)
	}

	if target == "-" {
		select {
		case <-stdinDone:
			if stdinErr != nil {
				return stdinErr
			}
		case <-ctx.Done():
			return ctx.Err()
		}
		return transfer.SendStream(ctx, sess, transitRelay, stdinFile, "stdin", stdinSize, progressWriter)
	}

	st, err := os.Stat(target)
	if err != nil {
		return fmt.Errorf("stat target %s: %w", target, err)
	}

	if st.IsDir() {
		return transfer.SendDirectory(ctx, sess, transitRelay, target, progressWriter)
	}

	return transfer.SendFile(ctx, sess, transitRelay, target, progressWriter)
}

func runReceive(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("receive", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var relayURL string
	var transitRelay string
	var appID string
	var outputOverride string
	var acceptFile bool
	var verify bool
	var hideProgress bool
	var silent bool
	var zeroMode bool
	var manualCode string
	var resume bool

	fs.StringVar(&relayURL, "relay-url", rendezvous.DefaultRelayURL, "Relay URL")
	fs.StringVar(&transitRelay, "transit-helper", transit.DefaultTransitRelay, "Transit Helper")
	fs.StringVar(&appID, "appid", rendezvous.DefaultAppID, "Application ID")
	fs.StringVar(&outputOverride, "o", "", "Output filename or directory")
	fs.StringVar(&outputOverride, "output-file", "", "Output filename or directory")
	fs.BoolVar(&acceptFile, "y", false, "Accept without prompt")
	fs.BoolVar(&acceptFile, "accept-file", false, "Accept without prompt")
	fs.BoolVar(&resume, "r", false, "Resume interrupted file transfer")
	fs.BoolVar(&resume, "resume", false, "Resume interrupted file transfer")
	fs.BoolVar(&verify, "verify", false, "Verify key")
	fs.BoolVar(&hideProgress, "q", false, "Quiet mode")
	fs.BoolVar(&hideProgress, "hide-progress", false, "Quiet mode")
	fs.BoolVar(&silent, "s", false, "Silent mode")
	fs.BoolVar(&silent, "silent", false, "Silent mode")
	fs.BoolVar(&zeroMode, "0", false, "Zero mode (code '0-')")
	fs.BoolVar(&zeroMode, "zeromode", false, "Zero mode (code '0-')")
	fs.StringVar(&manualCode, "c", "", "Manual code")
	fs.StringVar(&manualCode, "code", "", "Manual code")

	if err := fs.Parse(args); err != nil {
		return err
	}

	if silent {
		hideProgress = true
	}

	trailing := fs.Args()
	toStdout := false
	var code string

	filtered := make([]string, 0, len(trailing))
	for _, arg := range trailing {
		if arg == "-0" || arg == "--zeromode" {
			zeroMode = true
		} else {
			filtered = append(filtered, arg)
		}
	}
	trailing = filtered

	if len(trailing) > 0 && trailing[0] == "-" {
		toStdout = true
		trailing = trailing[1:]
	}

	if zeroMode {
		code = "0-"
	} else if manualCode != "" {
		code = manualCode
	} else if len(trailing) > 0 {
		code = trailing[0]
	}

	if code == "" {
		fmt.Fprint(os.Stderr, "Enter receive wormhole code: ")
		reader := bufio.NewReader(os.Stdin)
		input, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		code = strings.TrimSpace(input)
		if code == "-0" || code == "--zeromode" {
			code = "0-"
		}
	}

	if code == "" {
		return errors.New("empty wormhole code")
	}

	if !silent {
		fmt.Fprintf(os.Stderr, "Receiving with code: %s...\n", code)
	}

	sess, err := rendezvous.NewSessionWithCode(ctx, relayURL, appID, code)
	if err != nil {
		return fmt.Errorf("starting receiver session: %w", err)
	}

	_, verifier, err := sess.EstablishKey(ctx)
	if err != nil {
		return fmt.Errorf("establishing key: %w", err)
	}

	if verify && !silent {
		fmt.Fprintf(os.Stderr, "Verifier: %s\n", hex.EncodeToString(verifier))
	}

	var progressWriter io.Writer = os.Stderr
	if hideProgress || silent {
		progressWriter = nil
	}

	opts := transfer.ReceiveOptions{
		ToStdout:       toStdout,
		AcceptFile:     acceptFile,
		Resume:         resume,
		OutputOverride: outputOverride,
		TransitRelay:   transitRelay,
		StdinReader:    os.Stdin,
		Stdout:         os.Stdout,
		Stderr:         progressWriter,
	}

	return transfer.Receive(ctx, sess, opts)
}

func runChat(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var relayURL string
	var appID string
	var codeLength int
	var manualCode string
	var zeroMode bool
	var showQR bool
	var verify bool
	var silent bool
	var listen bool

	fs.StringVar(&relayURL, "relay-url", rendezvous.DefaultRelayURL, "Relay URL")
	fs.StringVar(&appID, "appid", rendezvous.DefaultAppID+"/chat", "Application ID")
	fs.IntVar(&codeLength, "code-length", 2, "Length of words")
	fs.StringVar(&manualCode, "c", "", "Join chat with code")
	fs.StringVar(&manualCode, "code", "", "Join chat with code")
	fs.BoolVar(&zeroMode, "0", false, "Zero mode (code '0-')")
	fs.BoolVar(&zeroMode, "zeromode", false, "Zero mode (code '0-')")
	fs.BoolVar(&showQR, "qr", false, "Display QR code")
	fs.BoolVar(&verify, "verify", false, "Verify key")
	fs.BoolVar(&silent, "s", false, "Silent mode: output only messages to stdout")
	fs.BoolVar(&silent, "silent", false, "Silent mode: output only messages to stdout")
	fs.BoolVar(&listen, "listen", false, "Listen-only / one-way mode (receive messages only)")
	fs.BoolVar(&listen, "receive-only", false, "Listen-only / one-way mode (receive messages only)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	trailing := fs.Args()
	var code string

	filtered := make([]string, 0, len(trailing))
	for _, arg := range trailing {
		if arg == "-0" || arg == "--zeromode" {
			zeroMode = true
		} else {
			filtered = append(filtered, arg)
		}
	}
	trailing = filtered

	if zeroMode {
		code = "0-"
	} else if manualCode != "" {
		code = manualCode
	} else if len(trailing) > 0 {
		code = trailing[0]
	}

	var sess *rendezvous.Session
	var err error

	if code != "" {
		if !silent {
			fmt.Fprintf(os.Stderr, "Connecting using code: %s...\n", code)
		}
		sess, err = rendezvous.NewSessionWithCode(ctx, relayURL, appID, code)
	} else {
		sess, code, err = rendezvous.NewSenderSession(ctx, relayURL, appID, codeLength)
		if err == nil {
			if silent {
				fmt.Fprintln(os.Stderr, code)
			} else {
				fmt.Fprintf(os.Stderr, "Wormhole code is: %s\n", code)
				if showQR {
					printQRCode(code)
				}
				fmt.Fprintln(os.Stderr, "On the other computer, please run:")
				fmt.Fprintln(os.Stderr)
				fmt.Fprintf(os.Stderr, "    wormhole chat %s\n", code)
				fmt.Fprintln(os.Stderr)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("starting wormhole session: %w", err)
	}

	_, verifier, err := sess.EstablishKey(ctx)
	if err != nil {
		return fmt.Errorf("establishing key: %w", err)
	}

	if verify && !silent {
		fmt.Fprintf(os.Stderr, "Verifier: %s\n", hex.EncodeToString(verifier))
	}

	var errWriter io.Writer = os.Stderr
	if silent {
		errWriter = io.Discard
	}

	chatOpts := chat.Options{
		Silent:      silent,
		ReceiveOnly: listen,
	}

	return chat.Run(ctx, sess, os.Stdin, os.Stdout, errWriter, chatOpts)
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func printQRCode(code string) {
	qr, err := qrcode.New(code, qrcode.Medium)
	if err != nil {
		return
	}
	fmt.Fprintln(os.Stderr)
	fmt.Fprint(os.Stderr, qr.ToSmallString(false))
	fmt.Fprintln(os.Stderr)
}

func isPort(s string) bool {
	p, err := strconv.Atoi(s)
	return err == nil && p > 0 && p <= 65535
}

func runClip(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("clip", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var relayURL string
	var appID string
	var codeLength int
	var manualCode string
	var zeroMode bool
	var showQR bool
	var silent bool

	fs.StringVar(&relayURL, "relay-url", rendezvous.DefaultRelayURL, "Relay URL")
	fs.StringVar(&appID, "appid", rendezvous.DefaultAppID+"/clip", "Application ID")
	fs.IntVar(&codeLength, "code-length", 2, "Length of words")
	fs.StringVar(&manualCode, "c", "", "Manual code")
	fs.StringVar(&manualCode, "code", "", "Manual code")
	fs.BoolVar(&zeroMode, "0", false, "Zero mode (code '0-')")
	fs.BoolVar(&zeroMode, "zeromode", false, "Zero mode (code '0-')")
	fs.BoolVar(&showQR, "qr", false, "Display QR code")
	fs.BoolVar(&silent, "s", false, "Silent mode")
	fs.BoolVar(&silent, "silent", false, "Silent mode")

	if err := fs.Parse(args); err != nil {
		return err
	}

	trailing := fs.Args()
	mode := "send"
	var code string

	if len(trailing) > 0 {
		first := trailing[0]
		if first == "send" {
			mode = "send"
			trailing = trailing[1:]
		} else if first == "receive" || first == "recv" || first == "rx" {
			mode = "receive"
			trailing = trailing[1:]
		} else if first != "-0" && strings.Contains(first, "-") {
			mode = "receive"
			code = first
		}
	}

	if zeroMode {
		code = "0-"
	} else if manualCode != "" {
		code = manualCode
	} else if code == "" && len(trailing) > 0 {
		code = trailing[0]
		if mode == "send" && (code == "-0" || strings.Contains(code, "-")) {
			mode = "receive"
		}
	}

	if mode == "receive" {
		if code == "" {
			fmt.Fprint(os.Stderr, "Enter clip wormhole code: ")
			reader := bufio.NewReader(os.Stdin)
			input, err := reader.ReadString('\n')
			if err != nil {
				return err
			}
			code = strings.TrimSpace(input)
		}
		if code == "" {
			return errors.New("empty wormhole code")
		}

		sess, err := rendezvous.NewSessionWithCode(ctx, relayURL, appID, code)
		if err != nil {
			return fmt.Errorf("starting receiver session: %w", err)
		}
		defer sess.Close(context.Background(), "happy")

		if _, _, err := sess.EstablishKey(ctx); err != nil {
			return fmt.Errorf("establishing key: %w", err)
		}

		msgBytes, err := sess.ReceiveAppMessage(ctx)
		if err != nil {
			return fmt.Errorf("receiving clipboard data: %w", err)
		}

		var offer transfer.OfferMsg
		_ = json.Unmarshal(msgBytes, &offer)
		if offer.Offer.Message == nil {
			return errors.New("received invalid clipboard payload")
		}

		text := *offer.Offer.Message
		if err := clip.Write(text); err != nil {
			fmt.Println(text)
			return fmt.Errorf("writing to clipboard: %w", err)
		}

		ackBytes, _ := json.Marshal(transfer.AnswerMsg{
			Answer: transfer.AnswerPayload{MessageAck: "ok"},
		})
		_ = sess.SendAppMessage(ctx, ackBytes)

		if !silent {
			fmt.Fprintf(os.Stderr, "Copied %d bytes to clipboard!\n", len(text))
		}
		return nil
	}

	// Mode is send
	text, err := clip.Read()
	if err != nil {
		return fmt.Errorf("reading clipboard: %w", err)
	}

	var sess *rendezvous.Session
	if code != "" {
		sess, err = rendezvous.NewSessionWithCode(ctx, relayURL, appID, code)
	} else {
		sess, code, err = rendezvous.NewSenderSession(ctx, relayURL, appID, codeLength)
	}
	if err != nil {
		return fmt.Errorf("starting sender session: %w", err)
	}
	defer sess.Close(context.Background(), "happy")

	if !silent {
		fmt.Fprintf(os.Stderr, "Wormhole clip code is: %s\n", code)
		if showQR {
			printQRCode(code)
		}
		fmt.Fprintln(os.Stderr, "On the other computer, please run:")
		fmt.Fprintln(os.Stderr)
		if code == "0-" {
			fmt.Fprintf(os.Stderr, "    wormhole clip receive -0\n")
		} else {
			fmt.Fprintf(os.Stderr, "    wormhole clip receive %s\n", code)
		}
		fmt.Fprintln(os.Stderr)
	}

	if _, _, err := sess.EstablishKey(ctx); err != nil {
		return fmt.Errorf("establishing key: %w", err)
	}

	return transfer.SendText(ctx, sess, text)
}

func runTunnel(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("tunnel", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var relayURL string
	var transitRelay string
	var appID string
	var codeLength int
	var manualCode string
	var zeroMode bool
	var showQR bool
	var silent bool
	var listenAddr string
	var stdio bool

	fs.StringVar(&relayURL, "relay-url", rendezvous.DefaultRelayURL, "Relay URL")
	fs.StringVar(&transitRelay, "transit-helper", transit.DefaultTransitRelay, "Transit Helper")
	fs.StringVar(&appID, "appid", rendezvous.DefaultAppID+"/tunnel", "Application ID")
	fs.IntVar(&codeLength, "code-length", 2, "Length of words")
	fs.StringVar(&manualCode, "c", "", "Manual code")
	fs.StringVar(&manualCode, "code", "", "Manual code")
	fs.BoolVar(&zeroMode, "0", false, "Zero mode (code '0-')")
	fs.BoolVar(&zeroMode, "zeromode", false, "Zero mode (code '0-')")
	fs.BoolVar(&showQR, "qr", false, "Display QR code")
	fs.BoolVar(&silent, "s", false, "Silent mode")
	fs.BoolVar(&silent, "silent", false, "Silent mode")
	fs.StringVar(&listenAddr, "listen", "", "Local port to listen on and forward to remote target")
	fs.StringVar(&listenAddr, "l", "", "Local port to listen on and forward to remote target")
	fs.BoolVar(&stdio, "stdio", false, "Bridge stdio directly (for SSH ProxyCommand)")

	if err := fs.Parse(args); err != nil {
		return err
	}

	trailing := fs.Args()
	cleanedTrailing := make([]string, 0, len(trailing))
	for i := 0; i < len(trailing); i++ {
		arg := trailing[i]
		if arg == "-c" || arg == "--code" {
			if i+1 < len(trailing) {
				manualCode = trailing[i+1]
				i++
			}
		} else if arg == "-l" || arg == "--listen" {
			if i+1 < len(trailing) {
				listenAddr = trailing[i+1]
				i++
			}
		} else if arg == "-0" || arg == "--zeromode" {
			zeroMode = true
		} else if arg == "--stdio" {
			stdio = true
		} else if arg == "--qr" {
			showQR = true
		} else if arg == "-s" || arg == "--silent" {
			silent = true
		} else {
			cleanedTrailing = append(cleanedTrailing, arg)
		}
	}
	trailing = cleanedTrailing

	var code string
	if zeroMode {
		code = "0-"
	} else if manualCode != "" {
		code = manualCode
	}

	if stdio {
		if code == "" && len(trailing) > 0 {
			code = trailing[0]
		}
		if code == "" {
			return errors.New("tunnel --stdio requires a code argument")
		}

		sess, err := rendezvous.NewSessionWithCode(ctx, relayURL, appID, code)
		if err != nil {
			return fmt.Errorf("starting tunnel session: %w", err)
		}
		defer sess.Close(context.Background(), "happy")

		if _, _, err := sess.EstablishKey(ctx); err != nil {
			return fmt.Errorf("establishing key: %w", err)
		}

		pipe, err := tunnel.ConnectTransit(ctx, sess, transit.RoleReceiver, transitRelay)
		if err != nil {
			return fmt.Errorf("connecting transit: %w", err)
		}
		defer pipe.Close()

		ySession, err := yamux.Client(pipe, nil)
		if err != nil {
			return fmt.Errorf("yamux client: %w", err)
		}
		defer ySession.Close()

		return tunnel.BridgeStdio(ctx, ySession)
	}

	isClient := false
	if listenAddr != "" {
		isClient = true
		if code == "" && len(trailing) > 0 {
			code = trailing[0]
		}
	} else if len(trailing) >= 2 && manualCode == "" && !zeroMode {
		isClient = true
		listenAddr = trailing[0]
		code = trailing[1]
	}

	if isClient {
		if code == "" {
			fmt.Fprint(os.Stderr, "Enter tunnel wormhole code: ")
			reader := bufio.NewReader(os.Stdin)
			input, err := reader.ReadString('\n')
			if err != nil {
				return err
			}
			code = strings.TrimSpace(input)
		}
		if code == "" {
			return errors.New("empty wormhole code")
		}

		if !silent {
			fmt.Fprintf(os.Stderr, "Connecting tunnel using code: %s...\n", code)
		}

		sess, err := rendezvous.NewSessionWithCode(ctx, relayURL, appID, code)
		if err != nil {
			return fmt.Errorf("starting tunnel session: %w", err)
		}
		defer sess.Close(context.Background(), "happy")

		if _, _, err := sess.EstablishKey(ctx); err != nil {
			return fmt.Errorf("establishing key: %w", err)
		}

		pipe, err := tunnel.ConnectTransit(ctx, sess, transit.RoleReceiver, transitRelay)
		if err != nil {
			return fmt.Errorf("connecting transit: %w", err)
		}
		defer pipe.Close()

		ySession, err := yamux.Client(pipe, nil)
		if err != nil {
			return fmt.Errorf("yamux client: %w", err)
		}
		defer ySession.Close()

		var logWriter io.Writer = os.Stderr
		if silent {
			logWriter = nil
		}

		return tunnel.ServeListener(ctx, ySession, listenAddr, logWriter)
	}

	// Host mode
	targetAddr := "127.0.0.1:80"
	if len(trailing) > 0 {
		targetAddr = trailing[0]
	} else {
		return errors.New("must specify target port or address to tunnel (e.g. wormhole tunnel 3000)")
	}

	var sess *rendezvous.Session
	var err error

	if code != "" {
		sess, err = rendezvous.NewSessionWithCode(ctx, relayURL, appID, code)
	} else {
		sess, code, err = rendezvous.NewSenderSession(ctx, relayURL, appID, codeLength)
	}
	if err != nil {
		return fmt.Errorf("starting tunnel session: %w", err)
	}
	defer sess.Close(context.Background(), "happy")

	if !silent {
		fmt.Fprintf(os.Stderr, "Wormhole tunnel code is: %s\n", code)
		if showQR {
			printQRCode(code)
		}
		fmt.Fprintln(os.Stderr, "On the client machine, run:")
		fmt.Fprintln(os.Stderr)
		if code == "0-" {
			fmt.Fprintf(os.Stderr, "    wormhole tunnel --listen <local-port> -0\n")
		} else {
			fmt.Fprintf(os.Stderr, "    wormhole tunnel --listen <local-port> %s\n", code)
		}
		fmt.Fprintln(os.Stderr)
	}

	if _, _, err := sess.EstablishKey(ctx); err != nil {
		return fmt.Errorf("establishing key: %w", err)
	}

	pipe, err := tunnel.ConnectTransit(ctx, sess, transit.RoleSender, transitRelay)
	if err != nil {
		return fmt.Errorf("connecting transit: %w", err)
	}
	defer pipe.Close()

	ySession, err := yamux.Server(pipe, nil)
	if err != nil {
		return fmt.Errorf("yamux server: %w", err)
	}
	defer ySession.Close()

	var logWriter io.Writer = os.Stderr
	if silent {
		logWriter = nil
	}

	return tunnel.ServeTarget(ctx, ySession, targetAddr, logWriter)
}

func runSSH(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ssh", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var serve bool
	var sshPort string
	var relayURL string
	var transitRelay string
	var appID string
	var manualCode string
	var zeroMode bool
	var showQR bool

	fs.BoolVar(&serve, "serve", false, "Serve/host local SSH daemon port across wormhole")
	fs.BoolVar(&serve, "s", false, "Serve/host local SSH daemon port across wormhole")
	fs.StringVar(&sshPort, "port", "22", "Local SSH port to expose (when --serve is used)")
	fs.StringVar(&relayURL, "relay-url", rendezvous.DefaultRelayURL, "Relay URL")
	fs.StringVar(&transitRelay, "transit-helper", transit.DefaultTransitRelay, "Transit Helper")
	fs.StringVar(&appID, "appid", rendezvous.DefaultAppID+"/ssh", "Application ID")
	fs.StringVar(&manualCode, "c", "", "Manual code")
	fs.StringVar(&manualCode, "code", "", "Manual code")
	fs.BoolVar(&zeroMode, "0", false, "Zero mode")
	fs.BoolVar(&zeroMode, "zeromode", false, "Zero mode")
	fs.BoolVar(&showQR, "qr", false, "Display QR code")

	if err := fs.Parse(args); err != nil {
		return err
	}

	trailing := fs.Args()
	if serve {
		tunnelArgs := []string{
			"--relay-url", relayURL,
			"--transit-helper", transitRelay,
			"--appid", appID,
		}
		if manualCode != "" {
			tunnelArgs = append(tunnelArgs, "-c", manualCode)
		}
		if zeroMode {
			tunnelArgs = append(tunnelArgs, "-0")
		}
		if showQR {
			tunnelArgs = append(tunnelArgs, "--qr")
		}
		tunnelArgs = append(tunnelArgs, sshPort)
		return runTunnel(ctx, tunnelArgs)
	}

	if len(trailing) == 0 && manualCode == "" && !zeroMode {
		return errors.New("must specify code or user@code to connect (e.g. wormhole ssh user@4-foo-bar), or --serve to host")
	}

	target := ""
	if len(trailing) > 0 {
		target = trailing[0]
	}
	if target == "-0" || target == "--zeromode" {
		zeroMode = true
		target = ""
	}

	user := ""
	code := manualCode
	if zeroMode {
		code = "0-"
	}

	if target != "" {
		if idx := strings.Index(target, "@"); idx != -1 {
			user = target[:idx]
			code = target[idx+1:]
		} else {
			code = target
		}
	}

	if code == "" {
		return errors.New("missing wormhole code")
	}

	binPath, err := os.Executable()
	if err != nil {
		binPath = "wormhole"
	}

	sshCmd := exec.CommandContext(ctx, "ssh",
		"-o", fmt.Sprintf("ProxyCommand=%s tunnel --appid %s --relay-url %s --transit-helper %s --stdio %s",
			binPath, appID, relayURL, transitRelay, code),
		"-o", "StrictHostKeyChecking=accept-new",
	)
	if user != "" {
		sshCmd.Args = append(sshCmd.Args, user+"@wormhole-peer")
	} else {
		sshCmd.Args = append(sshCmd.Args, "wormhole-peer")
	}

	sshCmd.Stdin = os.Stdin
	sshCmd.Stdout = os.Stdout
	sshCmd.Stderr = os.Stderr

	return sshCmd.Run()
}

func runRelay(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("relay", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var wsPort int
	var transitPort int
	var host string

	fs.IntVar(&wsPort, "ws-port", 4000, "WebSocket Mailbox relay listen port")
	fs.IntVar(&transitPort, "transit-port", 4001, "TCP Transit Helper listen port")
	fs.StringVar(&host, "host", "0.0.0.0", "Listen host/interface")

	if err := fs.Parse(args); err != nil {
		return err
	}

	wsAddr := fmt.Sprintf("%s:%d", host, wsPort)
	transitAddr := fmt.Sprintf("%s:%d", host, transitPort)

	fmt.Fprintf(os.Stderr, "Starting Magic-Wormhole Relay Server...\n")
	fmt.Fprintf(os.Stderr, "  Mailbox WebSocket: ws://%s/v1\n", wsAddr)
	fmt.Fprintf(os.Stderr, "  Transit Helper:    tcp:%s\n", transitAddr)
	fmt.Fprintf(os.Stderr, "Press Ctrl+C to stop.\n")

	srv := relay.NewServer()
	return srv.Run(ctx, wsAddr, transitAddr)
}
