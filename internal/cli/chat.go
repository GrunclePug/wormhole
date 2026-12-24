package cli

import (
	"context"

	"github.com/grunclepug/wormhole/internal/chat"
	"github.com/grunclepug/wormhole/internal/rendezvous"
)

var chatCommand = command{
	name:     "chat",
	synopsis: []string{"[options] [code]"},
	summary:  "Exchange lines of text",
	about: `
Without a code, it starts a chat and shows the code for the other side. Both
sides must use this program.`,
	setup: func(f *flags) runFunc { return setupChat(f, false) },
}

var listenCommand = command{
	name:     "listen",
	synopsis: []string{"[options] [code]"},
	summary:  "Print the lines that the other side sends with chat",
	about:    "With --silent, its standard output is only the lines that the other side sent.",
	setup:    func(f *flags) runFunc { return setupChat(f, true) },
}

func setupChat(f *flags, receiveOnly bool) runFunc {
	var o sessionOptions
	if !receiveOnly {
		f.bool(&receiveOnly, "only print messages, like `wormhole listen`", "listen", "receive-only")
	}
	o.register(f, rendezvous.DefaultAppID+"/chat")
	o.registerWords(f)
	o.registerZero(f)
	o.registerVerify(f)

	return func(ctx context.Context, a *app, args []string) (err error) {
		if err := o.setCode(args); err != nil {
			return err
		}
		var sess *rendezvous.Session
		if o.code != "" {
			sess, err = o.join(ctx, a)
		} else {
			sess, err = o.host(ctx, a, func(code string) string { return "wormhole chat " + code })
		}
		if err != nil {
			return err
		}
		defer func() { finish(ctx, sess, err) }()
		if err := o.establish(ctx, a, sess); err != nil {
			return err
		}
		return chat.Run(ctx, sess, chat.Options{
			In: a.in, Interactive: isTerminal(a.in), Out: a.out, Status: a.err, Silent: o.silent, ReceiveOnly: receiveOnly,
		})
	}
}
