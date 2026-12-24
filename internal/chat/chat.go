// Package chat exchanges lines of text over the mailbox connection of a
// session.
package chat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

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

// quitTimeout is how long the server may take to confirm that it has everything,
// if a user is waiting for that. A variable for the tests.
var quitTimeout = 10 * time.Second

type message struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	// Error stands alone, when the other side gave up before the chat began.
	Error *string `json:"error,omitempty"`
}

// Options configures Run.
type Options struct {
	In          io.Reader
	Interactive bool      // a user types into In, and can leave with /quit
	Out         io.Writer // the messages
	Status      io.Writer // everything else
	Silent      bool      // print nothing but the peer's messages
	ReceiveOnly bool      // don't read In
}

type screen struct {
	opts      Options
	terminal  bool // Out is a terminal
	echoed    bool // and it has already shown what the user typed
	you, peer string
}

func newScreen(opts Options) *screen {
	out, ok := opts.Out.(*os.File)
	s := &screen{opts: opts, terminal: ok && tty.IsTerminal(out), you: "[you]  ", peer: "[peer] "}
	s.echoed = s.terminal && opts.Interactive
	if s.terminal && os.Getenv("NO_COLOR") == "" {
		s.you = "\x1b[36m[you]\x1b[0m  "
		s.peer = "\x1b[33m[peer]\x1b[0m "
	}
	return s
}

func (s *screen) received(text string) error {
	if s.opts.Silent && !s.terminal {
		_, err := fmt.Fprintln(s.opts.Out, text)
		return err
	}
	text = strings.TrimSuffix(text, "\r")
	switch {
	case s.opts.Silent:
		text = safe.Text(text)
	case s.terminal:
		// Replace the line the user may be typing on.
		text = "\r\x1b[2K" + s.peer + safe.Line(text)
	default:
		text = s.peer + safe.Line(text)
	}
	_, err := fmt.Fprintln(s.opts.Out, text)
	return err
}

func (s *screen) sent(text string) error {
	if s.opts.Silent {
		return nil
	}
	text = s.you + safe.Line(strings.TrimSuffix(text, "\r"))
	if s.echoed {
		text = "\x1b[1A\x1b[2K\r" + text // replace what the user typed
	}
	_, err := fmt.Fprintln(s.opts.Out, text)
	return err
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

// Run chats until either side leaves or ctx ends. The user leaves with the end
// of the input or, if they are typing it, with /quit or /exit. If Run fails, the
// caller has to tell the other side, which would otherwise think it has
// everything.
func Run(ctx context.Context, sess *rendezvous.Session, opts Options) error {
	s := newScreen(opts)
	switch {
	case opts.ReceiveOnly:
		s.status("Connected. Messages from the other side appear here. Press Ctrl+C to leave.")
	case opts.Interactive:
		s.status("Connected. Type a message and press Enter to send it, or /quit to leave.")
	default:
		s.status("Connected.")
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

	// Once we have nothing more to send, left reports that the server has it all.
	var left chan error
	finish := func() {
		lines, readErr = nil, nil
		left = make(chan error, 1)
		go func() {
			ctx := ctx
			if opts.Interactive {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, quitTimeout)
				defer cancel()
			}
			err := send(ctx, sess, message{Type: typeLeave})
			if err == nil {
				err = sess.Flush(ctx)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				err = errors.New("the relay does not answer, so the other side may not get your last messages")
			}
			left <- err
		}()
	}

	for {
		select {
		case err := <-left:
			return err
		case text := <-received:
			if err := s.received(text); err != nil {
				return err
			}
		case err := <-recvErr:
			if ctx.Err() != nil {
				if opts.Interactive || opts.ReceiveOnly {
					leave(ctx, sess) // the usual way to do so
				}
				return ctx.Err()
			}
			if err != nil {
				return err
			}
			if left != nil {
				recvErr = nil
				continue
			}
			if !opts.Interactive && !opts.ReceiveOnly {
				select {
				case err := <-readErr:
					return err
				default:
					return errors.New("the other side left before the end of the input")
				}
			}
			s.status("The other side left.")
			return nil
		case text := <-lines:
			cmd := strings.TrimSpace(text)
			if opts.Interactive && (cmd == "/quit" || cmd == "/exit") {
				finish()
				continue
			}
			if !opts.Interactive && !utf8.ValidString(text) {
				return errors.New("the input is not valid UTF-8")
			}
			if cmd == "" && !opts.Silent {
				continue
			}
			if err := send(ctx, sess, message{Type: typeChat, Text: text}); err != nil {
				return err
			}
			if err := s.sent(text); err != nil {
				return err
			}
		case err := <-readErr:
			if err != nil {
				return err
			}
			finish()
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

// leave tells the peer that we are going, though ctx has ended.
func leave(ctx context.Context, sess *rendezvous.Session) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = send(ctx, sess, message{Type: typeLeave})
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
		if m.Error != nil {
			return fmt.Errorf("the other side gave up: %.200q", *m.Error)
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
		scanner.Split(splitLines)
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

// splitLines is bufio.ScanLines, but keeps a carriage return.
func splitLines(data []byte, atEOF bool) (advance int, line []byte, err error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}
