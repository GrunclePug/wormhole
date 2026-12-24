// Package chat exchanges lines of text over the mailbox connection of a
// session.
package chat

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/grunclepug/rig/tty"
	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/safe"
)

// maxLine is the longest line that can be sent, in bytes.
const maxLine = 1 << 20

const (
	typeChat  = "chat"
	typeLeave = "leave"
)

type message struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// Options configures Run.
type Options struct {
	In          io.Reader
	Out         io.Writer // the messages
	Status      io.Writer // everything else
	Silent      bool      // print nothing but the peer's messages
	ReceiveOnly bool      // don't read In
}

type screen struct {
	opts      Options
	terminal  bool // Out is a terminal
	echoed    bool // so is In, and it has already shown what the user typed
	you, peer string
}

func newScreen(opts Options) *screen {
	isTerminal := func(v any) bool {
		f, ok := v.(*os.File)
		return ok && tty.IsTerminal(f)
	}
	s := &screen{opts: opts, terminal: isTerminal(opts.Out), you: "[you]  ", peer: "[peer] "}
	s.echoed = s.terminal && isTerminal(opts.In)
	if s.terminal && os.Getenv("NO_COLOR") == "" {
		s.you = "\x1b[36m[you]\x1b[0m  "
		s.peer = "\x1b[33m[peer]\x1b[0m "
	}
	return s
}

func (s *screen) received(text string) {
	switch {
	case !s.opts.Silent && s.terminal:
		// Replace the line the user may be typing on.
		fmt.Fprintf(s.opts.Out, "\r\x1b[2K%s%s\n", s.peer, safe.Line(text))
	case !s.opts.Silent:
		fmt.Fprintf(s.opts.Out, "%s%s\n", s.peer, safe.Line(text))
	case s.terminal:
		fmt.Fprintln(s.opts.Out, safe.Text(text))
	default:
		fmt.Fprintln(s.opts.Out, text)
	}
}

func (s *screen) sent(text string) {
	switch {
	case s.opts.Silent:
	case s.echoed:
		// Replace what the user typed.
		fmt.Fprintf(s.opts.Out, "\x1b[1A\x1b[2K\r%s%s\n", s.you, text)
	default:
		fmt.Fprintf(s.opts.Out, "%s%s\n", s.you, text)
	}
}

func (s *screen) status(text string) {
	if s.opts.Silent {
		return
	}
	if s.echoed {
		text = "\r\x1b[2K" + text // the user may be typing
	}
	fmt.Fprintln(s.opts.Status, text)
}

// Run chats until either side leaves or ctx ends. The user leaves with /quit,
// /exit or the end of the input.
func Run(ctx context.Context, sess *rendezvous.Session, opts Options) error {
	s := newScreen(opts)
	if opts.ReceiveOnly {
		s.status("Connected. Messages from the other side appear here. Press Ctrl+C to leave.")
	} else {
		s.status("Connected. Type a message and press Enter to send it, or /quit to leave.")
	}

	recvCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	received := make(chan string)
	recvErr := make(chan error, 1)
	go func() { recvErr <- receive(recvCtx, sess, received) }()

	var lines <-chan string
	var readErr <-chan error
	if !opts.ReceiveOnly {
		lines, readErr = readLines(recvCtx, opts.In)
	}

	for {
		select {
		case text := <-received:
			s.received(text)
		case err := <-recvErr:
			if ctx.Err() != nil {
				leave(ctx, sess)
				return ctx.Err()
			}
			if err != nil {
				return err
			}
			s.status("The other side left.")
			return nil
		case text := <-lines:
			if cmd := strings.TrimSpace(text); cmd == "/quit" || cmd == "/exit" {
				return leave(ctx, sess)
			}
			if strings.TrimSpace(text) == "" && !opts.Silent {
				continue
			}
			if err := send(ctx, sess, message{Type: typeChat, Text: text}); err != nil {
				return err
			}
			s.sent(text)
		case err := <-readErr:
			return errors.Join(err, leave(ctx, sess))
		}
	}
}

func send(ctx context.Context, sess *rendezvous.Session, m message) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return sess.SendAppMessage(ctx, data)
}

// leave tells the peer that we are going, even if that is because ctx ended.
func leave(ctx context.Context, sess *rendezvous.Session) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	return send(ctx, sess, message{Type: typeLeave})
}

// receive passes on the peer's messages. It returns nil when the peer leaves.
func receive(ctx context.Context, sess *rendezvous.Session, out chan<- string) error {
	for {
		data, err := sess.ReceiveAppMessage(ctx)
		if err != nil {
			return err
		}
		var m message
		if err := json.Unmarshal(data, &m); err != nil {
			return fmt.Errorf("the other side sent something unexpected: %w", err)
		}
		switch m.Type {
		case typeLeave:
			return nil
		case typeChat:
			select {
			case out <- m.Text:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// readLines reads r line by line until it ends, and then reports how. Nothing
// can interrupt a read from a terminal, so its goroutine may outlive ctx.
func readLines(ctx context.Context, r io.Reader) (<-chan string, <-chan error) {
	lines := make(chan string)
	done := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(r)
		scanner.Buffer(nil, maxLine)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
		err := scanner.Err()
		if errors.Is(err, bufio.ErrTooLong) {
			err = fmt.Errorf("can't send a line longer than %d MiB", maxLine>>20)
		}
		done <- err
	}()
	return lines, done
}
