package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/grunclepug/rig/tty"
	"golang.org/x/sys/unix"
)

func isTerminal(v any) bool {
	f, ok := v.(*os.File)
	return ok && tty.IsTerminal(f)
}

// interruptible lets go of a Read when ctx ends. Whatever the abandoned read
// still gets is lost, so it is only for when the program is about to exit.
type interruptible struct {
	ctx context.Context
	r   io.Reader
}

func (i interruptible) Read(p []byte) (int, error) {
	type result struct {
		n   int
		err error
	}
	buf := make([]byte, len(p)) // p isn't ours any more once we return
	done := make(chan result, 1)
	go func() {
		n, err := i.r.Read(buf)
		done <- result{n, err}
	}()
	select {
	case r := <-done:
		return copy(p, buf[:r.n]), r.err
	case <-i.ctx.Done():
		return 0, i.ctx.Err()
	}
}

// readLine reads a line from r and not a byte more, so that what follows it is
// still there for whoever reads r next.
func readLine(ctx context.Context, r io.Reader) (string, error) {
	const limit = 1024
	in := interruptible{ctx, r}
	var line []byte
	for one := make([]byte, 1); len(line) < limit; {
		n, err := in.Read(one)
		if n == 1 {
			if one[0] == '\n' {
				return strings.TrimSpace(string(line)), nil
			}
			line = append(line, one[0])
		}
		if err == io.EOF && len(line) > 0 {
			return strings.TrimSpace(string(line)), nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("that line is too long")
}

// ask puts a yes-or-no question to the user, who answers on r. No answer at all
// counts as a no.
func (a *app) ask(ctx context.Context, r io.Reader, question string, byDefault bool) (bool, error) {
	choices := "(y/N)"
	if byDefault {
		choices = "(Y/n)"
	}
	for {
		discardTyped(r)
		fmt.Fprintf(a.err, "%s %s ", question, choices)
		line, err := readLine(ctx, r)
		if errors.Is(err, io.EOF) {
			fmt.Fprintln(a.err)
			return false, nil
		}
		if err != nil {
			return false, err
		}
		switch strings.ToLower(line) {
		case "":
			return byDefault, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
	}
}

// discardTyped drops what was typed on a terminal so far. It can't be the
// answer to a question that wasn't there yet.
func discardTyped(r io.Reader) {
	if isTerminal(r) {
		_ = unix.IoctlSetInt(int(r.(*os.File).Fd()), unix.TCFLSH, unix.TCIFLUSH)
	}
}

// askTerminal is ask for when standard input may hold something else.
func (a *app) askTerminal(ctx context.Context, question string) (bool, error) {
	if isTerminal(a.in) {
		return a.ask(ctx, a.in, question, false)
	}
	f, err := a.openTerminal()
	if err != nil {
		return false, fmt.Errorf("there is no terminal to ask on: %w", err)
	}
	defer f.Close()
	return a.ask(ctx, f, question, false)
}

func openTerminal() (io.ReadCloser, error) { return os.Open("/dev/tty") }

// codeVariable is the environment variable that can hold the code. Unlike the
// arguments of a program, other users can't see it.
const codeVariable = "WORMHOLE_CODE"

// askCode gets the code from the environment or the user.
func (a *app) askCode(ctx context.Context) (string, error) {
	if code := os.Getenv(codeVariable); code != "" {
		return code, nil
	}
	fmt.Fprint(a.err, "Enter the wormhole code: ")
	code, err := readLine(ctx, a.in)
	if errors.Is(err, io.EOF) {
		fmt.Fprintln(a.err)
		return "", errors.New("no code given")
	}
	return code, err
}
