package cli

import (
	"context"
	"fmt"
	"net"
	"strconv"

	"github.com/grunclepug/wormhole/internal/relay"
)

var relayCommand = command{
	name:     "relay",
	synopsis: []string{"[options]"},
	summary:  "Run a mailbox server and transit relay of your own",
	about: `
Clients use it with --relay-url and --transit-helper. It never sees what they
send, but it accepts everyone who can reach it, so by default that is only this
machine. It keeps everything in memory and stops with Ctrl+C.`,
	setup: func(f *flags) runFunc {
		var host string
		var mailboxPort, transitPort int
		f.string(&host, "127.0.0.1", "address", "address to listen on; 0.0.0.0 for every interface", "host")
		f.int(&mailboxPort, 4000, "port", "port of the mailbox server", "ws-port")
		f.int(&transitPort, 4001, "port", "port of the transit relay", "transit-port")

		return func(ctx context.Context, a *app, args []string) error {
			if len(args) > 0 {
				return usagef("unexpected argument %q", args[0])
			}
			srv, err := relay.Listen(ctx,
				net.JoinHostPort(host, strconv.Itoa(mailboxPort)), net.JoinHostPort(host, strconv.Itoa(transitPort)))
			if err != nil {
				return err
			}
			fmt.Fprintf(a.err, "The relay is running. Clients on both sides need these options (chat and clip only the first):\n\n    --relay-url %s --transit-helper %s\n\n",
				srv.MailboxURL(), srv.TransitAddr())
			if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
				fmt.Fprintln(a.err, "Replace the address with one that the clients can reach. Anyone who can may use the relay.")
			}
			return srv.Serve(ctx)
		}
	},
}
