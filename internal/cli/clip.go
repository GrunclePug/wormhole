package cli

import (
	"context"
	"fmt"

	"github.com/grunclepug/wormhole/internal/clip"
	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transfer"
)

var clipCommand = command{
	name:     "clip",
	synopsis: []string{"[options] [send]", "[options] receive [code]"},
	summary:  "Send the text on the clipboard, or receive text into it",
	about: `
It needs wl-clipboard on Wayland, or xclip or xsel on X11. Both sides must use
this program.`,
	setup: func(f *flags) runFunc {
		var o sessionOptions
		o.register(f, rendezvous.DefaultAppID+"/clip")
		o.registerWords(f)
		o.registerZero(f)

		return func(ctx context.Context, a *app, args []string) error {
			receiving := false
			if len(args) > 0 {
				switch args[0] {
				case "send":
					if len(args) > 1 {
						return usagef("unexpected argument %q; use --code to choose the code", args[1])
					}
					args = nil
				case "receive", "rx":
					receiving = true
					args = args[1:]
				default:
					receiving = true // `wormhole clip <code>`
				}
			}
			if err := o.setCode(args); err != nil {
				return err
			}
			if receiving {
				return o.receiveClip(ctx, a)
			}
			return o.sendClip(ctx, a)
		}
	},
}

func (o *sessionOptions) sendClip(ctx context.Context, a *app) (err error) {
	text, err := clip.Read(ctx)
	if err != nil {
		return err
	}
	if err := transfer.CheckText(text); err != nil {
		return err
	}
	sess, err := o.host(ctx, a, func(code string) string { return "wormhole clip receive " + code })
	if err != nil {
		return err
	}
	defer func() { finish(ctx, sess, err) }()
	if err := o.establish(ctx, a, sess); err != nil {
		return err
	}
	if err := transfer.SendText(ctx, sess, text); err != nil {
		return err
	}
	fmt.Fprintf(o.status(a), "Sent %s. The other side has confirmed it.\n", transfer.FormatBytes(int64(len(text))))
	return nil
}

func (o *sessionOptions) receiveClip(ctx context.Context, a *app) (err error) {
	// A code works only once, so make sure there is a use for it.
	if err := clip.Check(); err != nil {
		return err
	}
	sess, err := o.join(ctx, a)
	if err != nil {
		return err
	}
	defer func() { finish(ctx, sess, err) }()
	if err := o.establish(ctx, a, sess); err != nil {
		return err
	}
	return transfer.ReceiveText(ctx, sess, func(text string) error {
		if err := clip.Write(ctx, text); err != nil {
			return err
		}
		fmt.Fprintf(o.status(a), "Copied %s to the clipboard.\n", transfer.FormatBytes(int64(len(text))))
		return nil
	})
}
