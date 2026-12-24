// Package cli is the command line of wormhole.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/grunclepug/rig/flexflag"
)

const (
	exitFailure   = 1
	exitUsage     = 2
	exitCancelled = 130 // what shells report after Ctrl+C
)

// app is what the commands need from the process they run in.
type app struct {
	version string
	in      io.Reader
	out     io.Writer
	err     io.Writer

	// listen is the address for direct connections. Empty means any port on
	// every interface.
	listen string
	// openTerminal gives access to the user when in is not the terminal.
	openTerminal func() (io.ReadCloser, error)
}

// command is one of wormhole's subcommands.
type command struct {
	name     string
	synopsis []string // the forms of its arguments
	summary  string
	about    string // more help, optional
	setup    func(f *flags) runFunc
}

// runFunc runs a command after its flags have been parsed. args is what is left.
type runFunc func(ctx context.Context, a *app, args []string) error

func commands() []command {
	return []command{
		sendCommand, receiveCommand, chatCommand, listenCommand, clipCommand,
		tunnelCommand, sshCommand, relayCommand, menuCommand(),
	}
}

func findCommand(name string) (command, bool) {
	if name == "rx" {
		name = "receive"
	}
	for _, c := range commands() {
		if c.name == name {
			return c, true
		}
	}
	return command{}, false
}

// usageError means the command line makes no sense.
type usageError struct{ error }

func usagef(format string, args ...any) error {
	return usageError{fmt.Errorf(format, args...)}
}

// exitError passes on the exit status of a program that wormhole ran.
type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// Main runs wormhole with the arguments that follow its name, and returns its
// exit status.
func Main(version string, args []string) int {
	a := &app{version: version, in: os.Stdin, out: os.Stdout, err: os.Stderr, openTerminal: openTerminal}
	return a.main(args)
}

func (a *app) main(args []string) int {
	signals := []os.Signal{syscall.SIGTERM, syscall.SIGHUP}
	if len(args) > 0 && args[0] == "menu" {
		// Ctrl+C is for the command that the menu runs. Not signal.Ignore,
		// which that command would inherit.
		signal.Notify(make(chan os.Signal, 1), os.Interrupt)
	} else {
		signals = append(signals, os.Interrupt)
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	defer stop()
	// A second signal ends us at once, in case cleaning up gets stuck.
	context.AfterFunc(ctx, stop)

	return a.run(ctx, args)
}

func (a *app) run(ctx context.Context, args []string) int {
	err := a.dispatch(ctx, args)
	var usage usageError
	var exit exitError
	switch {
	case err == nil:
		return 0
	case ctx.Err() != nil:
		fmt.Fprintln(a.err, "\nCancelled.")
		return exitCancelled
	case errors.As(err, &usage):
		fmt.Fprintf(a.err, "wormhole: %v\n", err)
		return exitUsage
	case errors.As(err, &exit):
		return int(exit)
	}
	fmt.Fprintf(a.err, "wormhole: %v\n", err)
	return exitFailure
}

func (a *app) dispatch(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Fprint(a.err, usage())
		return usagef("no command given")
	}
	name, args := args[0], args[1:]
	switch name {
	case "help", "-h", "-help", "--help":
		if len(args) == 0 {
			fmt.Fprint(a.out, usage())
			return nil
		}
		c, ok := findCommand(args[0])
		if !ok {
			return usagef("unknown command %q", args[0])
		}
		fmt.Fprint(a.out, c.help())
		return nil
	case "version", "-version", "--version":
		fmt.Fprintln(a.out, "wormhole", a.version)
		return nil
	}

	c, ok := findCommand(name)
	if !ok {
		return usagef("unknown command %q; `wormhole help` lists them", name)
	}
	f := newFlags(c.name)
	run := c.setup(f)
	rest, err := flexflag.Parse(f.set, args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(a.out, c.help())
		return nil
	}
	if err != nil {
		return usagef("%s: %w; see `wormhole %s --help`", c.name, err, c.name)
	}
	return run(ctx, a, rest)
}

func usage() string {
	var b strings.Builder
	b.WriteString("Moves files, text and connections between two computers that share a short code.\n\nUsage:\n")
	for _, c := range commands() {
		for _, s := range c.synopsis {
			fmt.Fprintf(&b, "  %s\n", strings.TrimSpace("wormhole "+c.name+" "+s))
		}
	}
	b.WriteString("\nCommands:\n")
	for _, c := range commands() {
		fmt.Fprintf(&b, "  %-9s %s\n", c.name, c.summary)
	}
	b.WriteString("\n`wormhole <command> --help` explains a command and its options.\n")
	return b.String()
}

func (c command) help() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s.\n\nUsage:\n", c.summary)
	for _, s := range c.synopsis {
		fmt.Fprintf(&b, "  %s\n", strings.TrimSpace("wormhole "+c.name+" "+s))
	}
	if c.about != "" {
		fmt.Fprintf(&b, "\n%s\n", strings.TrimSpace(c.about))
	}
	f := newFlags(c.name)
	c.setup(f)
	if len(f.docs) > 0 {
		fmt.Fprintf(&b, "\nOptions:\n%s", f.help())
	}
	return b.String()
}
