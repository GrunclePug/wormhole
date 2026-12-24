package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/safe"
	"github.com/grunclepug/wormhole/internal/transit"
	"github.com/grunclepug/wormhole/internal/tunnel"
)

type connectFunc func(context.Context, *rendezvous.Session, transit.Options) (*tunnel.Tunnel, error)

var tunnelCommand = command{
	name:     "tunnel",
	synopsis: []string{"[options] <port>", "[options] --listen <port> [code]", "[options] --stdio [code]"},
	summary:  "Give the other side access to one TCP port",
	about: `
The first form shares a port, for example of a web server, and shows the code
for the other side. The other side runs the second form and connects to its own
port instead. It can reach that one port and nothing else.

A port can also be <host>:<port>. Without a host, it is this machine only. With
--stdio, the command ends when both its input and what the shared port sends have
ended, or if you type the input, as soon as the port has nothing more to send.
Both sides must use this program.`,
	setup: func(f *flags) runFunc {
		var o sessionOptions
		var listen string
		var stdio bool
		f.string(&listen, "", "port", "connect to a shared port: listen here and pass everything on", "l", "listen")
		f.bool(&stdio, "connect standard input and output to a shared port, once", "stdio")
		o.register(f, rendezvous.DefaultAppID+"/tunnel")
		o.registerWords(f)
		o.registerTransit(f)

		return func(ctx context.Context, a *app, args []string) error {
			if listen != "" && stdio {
				return usagef("--listen and --stdio don't go together")
			}
			if listen == "" && !stdio {
				if len(args) != 1 {
					return usagef("name one port to share, or use --listen <port> to connect to a shared one")
				}
				if err := o.setCode(nil); err != nil {
					return err
				}
				return o.hostTunnel(ctx, a, args[0], func(code string) string {
					return "wormhole tunnel --listen <port> " + code
				})
			}
			if err := o.setCode(args); err != nil {
				return err
			}
			if stdio {
				if o.code == "" && os.Getenv(codeVariable) == "" {
					return usagef("--stdio needs a code")
				}
				return o.pipeTunnel(ctx, a)
			}
			return o.joinTunnel(ctx, a, listen)
		}
	},
}

func (o *sessionOptions) hostTunnel(ctx context.Context, a *app, target string, onOtherSide func(code string) string) error {
	target, err := tunnel.Address(target)
	if err != nil {
		return usageError{err}
	}
	sess, err := o.host(ctx, a, onOtherSide)
	if err != nil {
		return err
	}
	t, err := o.openTunnel(ctx, a, sess, tunnel.Host)
	if err != nil {
		return err
	}
	fmt.Fprintf(o.status(a), "Connected. The other side can now reach %s. Press Ctrl+C to stop.\n", target)
	return o.tunnelEnded(a, t.Forward(ctx, target, o.status(a)))
}

func (o *sessionOptions) joinTunnel(ctx context.Context, a *app, listen string) error {
	addr, err := tunnel.Address(listen)
	if err != nil {
		return usageError{err}
	}
	// A code works only once, so make sure the port is free first.
	ln, err := new(net.ListenConfig).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer ln.Close()
	sess, err := o.join(ctx, a)
	if err != nil {
		return err
	}
	t, err := o.openTunnel(ctx, a, sess, tunnel.Join)
	if err != nil {
		return err
	}
	o.announce(a, ln.Addr(), strings.HasSuffix(addr, ":0"))
	return o.tunnelEnded(a, t.Listen(ctx, ln))
}

// announce tells the user where the tunnel begins. A script only needs to know
// if it had us choose the port.
func (o *sessionOptions) announce(a *app, addr net.Addr, chosen bool) {
	if !tunnel.IsLoopback(addr) {
		fmt.Fprintf(a.err, "Warning: other machines can connect to %s too.\n", addr)
	}
	if o.silent && chosen {
		fmt.Fprintln(a.err, addr)
	}
	fmt.Fprintf(o.status(a), "Connected. Use %s to reach the other side. Press Ctrl+C to stop.\n", addr)
}

func (o *sessionOptions) pipeTunnel(ctx context.Context, a *app) error {
	sess, err := o.join(ctx, a)
	if err != nil {
		return err
	}
	t, err := o.openTunnel(ctx, a, sess, tunnel.Join)
	if err != nil {
		return err
	}
	out := a.out
	if isTerminal(out) {
		out = &safe.Writer{W: out}
	}
	return t.Pipe(ctx, a.in, out, isTerminal(a.in))
}

// openTunnel turns sess into a tunnel. It closes sess, which has done its job.
func (o *sessionOptions) openTunnel(ctx context.Context, a *app, sess *rendezvous.Session, connect connectFunc) (t *tunnel.Tunnel, err error) {
	defer func() { finish(ctx, sess, err) }()
	if err := o.establish(ctx, a, sess); err != nil {
		return nil, err
	}
	return connect(ctx, sess, o.transitOptions(a))
}

func (o *sessionOptions) tunnelEnded(a *app, err error) error {
	if errors.Is(err, tunnel.ErrPeerLeft) {
		fmt.Fprintln(o.status(a), "The connection has ended.")
		return nil
	}
	return err
}
