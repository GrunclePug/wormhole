package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/grunclepug/wormhole/internal/rendezvous"
)

var sshCommand = command{
	name:     "ssh",
	synopsis: []string{"[options] --serve", "[options] [user@]<code>"},
	summary:  "Log in to the other side with ssh",
	about: `
The first form shares the port of this machine's SSH server and shows the code
for the other side. The second form runs ssh through the tunnel. The SSH server
still asks for a key or password. ssh also asks you to confirm the server's host
key every time, because it has no name to remember it by.`,
	setup: func(f *flags) runFunc {
		var o sessionOptions
		var serve bool
		var port string
		f.bool(&serve, "share this machine's SSH server", "serve")
		f.string(&port, "22", "port", "with --serve: the SSH server's port", "port")
		o.register(f, rendezvous.DefaultAppID+"/ssh")
		o.registerWords(f)
		o.registerTransit(f)

		return func(ctx context.Context, a *app, args []string) error {
			if serve {
				if len(args) > 0 {
					return usagef("unexpected argument %q; use --code to choose the code", args[0])
				}
				if err := o.setCode(nil); err != nil {
					return err
				}
				return o.hostTunnel(ctx, a, port, func(code string) string { return "wormhole ssh [user@]" + code })
			}
			var user string
			if len(args) > 0 {
				if i := strings.LastIndex(args[0], "@"); i >= 0 {
					user = args[0][:i]
					args[0] = args[0][i+1:]
				}
				if args[0] == "" {
					args = args[1:] // `user@`, with --code
				}
			}
			if err := o.setCode(args); err != nil {
				return err
			}
			if o.code == "" {
				return usagef("name the code to connect to, or use --serve to share this machine's SSH server")
			}
			return o.runSSH(ctx, a, user)
		}
	},
}

func (o *sessionOptions) runSSH(ctx context.Context, a *app, user string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "ssh", o.sshArgs(self, user)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.in, a.out, a.err
	// Let ssh put the terminal back in order.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	err = cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 {
		return exitError(exit.ExitCode())
	}
	return err
}

// sshArgs returns the arguments that make ssh connect through self.
func (o *sessionOptions) sshArgs(self, user string) []string {
	proxy := []string{self, "tunnel", "--stdio",
		"--relay-url", o.relayURL, "--transit-helper", o.transit, "--appid", o.appID, "--code", o.code}
	if o.silent {
		proxy = append(proxy, "--silent")
	}
	options := []string{
		// ssh expands % sequences and has a shell run the result.
		"ProxyCommand=exec " + strings.ReplaceAll(shellJoin(proxy), "%", "%%"),
		// Every machine would be the same host to ssh. Remembering its key
		// would vouch for one machine with the key of another.
		"UserKnownHostsFile=/dev/null",
		"GlobalKnownHostsFile=/dev/null",
		"StrictHostKeyChecking=ask",
		"ControlPath=none",
		// What the configuration allows for every host isn't meant for this one.
		"ForwardAgent=no",
		"ForwardX11=no",
	}
	var args []string
	for _, opt := range options {
		args = append(args, "-o", opt)
	}
	if user != "" {
		args = append(args, "-l", user)
	}
	return append(args, "--", "wormhole-peer")
}
