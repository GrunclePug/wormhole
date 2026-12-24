package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"

	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/safe"
	"github.com/grunclepug/wormhole/internal/transfer"
	"github.com/skip2/go-qrcode"
)

var sendCommand = command{
	name:     "send",
	synopsis: []string{"[options] <file or directory>", "[options] -", "[options] --text <message>", "[options] --text -"},
	summary:  "Send a file, a directory, standard input or a text message",
	about: `
With -, it sends its standard input, as a file or as a text message. The other
side can be this program or any other Magic Wormhole client.`,
	setup: func(f *flags) runFunc {
		var o sessionOptions
		var text string
		var qr, quiet bool
		f.string(&text, "", "message", "send this text; - reads it from standard input", "text")
		o.register(f, rendezvous.DefaultAppID)
		o.registerWords(f)
		o.registerZero(f)
		f.bool(&qr, "also show the code as a QR code, for phone apps", "qr")
		o.registerVerify(f)
		f.bool(&quiet, "show no progress bar", "q", "hide-progress")
		o.registerTransit(f)

		return func(ctx context.Context, a *app, args []string) error {
			switch {
			case len(args) > 1:
				return usagef("unexpected argument %q", args[1])
			case len(args) == 1 && args[0] == "":
				return usagef("the name of the file to send is empty")
			case len(args) == 1 && text != "":
				return usagef("give either --text or a file, not both")
			case len(args) == 0 && text == "":
				return usagef("nothing to send: name a file or directory, - for standard input, or --text <message>")
			}
			if err := o.setCode(nil); err != nil {
				return err
			}
			if text == "" {
				return o.send(ctx, a, args[0], "", qr, quiet)
			}
			if text == "-" {
				var err error
				if text, err = o.readText(ctx, a); err != nil {
					return err
				}
			}
			if err := transfer.CheckText(text); err != nil {
				return err
			}
			return o.send(ctx, a, "", text, qr, quiet)
		}
	},
}

func (o *sessionOptions) readText(ctx context.Context, a *app) (string, error) {
	if isTerminal(a.in) {
		fmt.Fprintln(o.status(a), "Type the message, and press Ctrl+D on an empty line to finish.")
	}
	text, err := io.ReadAll(io.LimitReader(interruptible{ctx, a.in}, rendezvous.MaxMessage+1))
	if err != nil {
		return "", err
	}
	if len(text) == 0 {
		return "", errors.New("the message is empty")
	}
	return string(text), nil
}

// send sends the text or, if that is empty, the target.
func (o *sessionOptions) send(ctx context.Context, a *app, target, text string, qr, quiet bool) (err error) {
	// Find out what can't be sent before anyone gets a code.
	var src *transfer.Source
	typed := target == "-" && isTerminal(a.in)
	switch {
	case typed:
		fmt.Fprintln(o.status(a), "Type what to send, and press Ctrl+D on an empty line to finish.")
		src, err = transfer.Spool(interruptible{ctx, a.in}, "stdin")
	case target != "" && target != "-":
		src, err = transfer.OpenPath(ctx, target)
	}
	if err != nil {
		return err
	}
	if src != nil {
		defer src.Close()
		fmt.Fprintf(o.status(a), "Sending %s.\n", src)
	}

	sess, err := o.host(ctx, a, func(code string) string {
		if target == "-" {
			return "wormhole receive - " + code
		}
		return "wormhole receive " + code
	})
	if err != nil {
		return err
	}
	defer func() { finish(ctx, sess, err) }()
	if qr {
		if err := printQR(a.err, o.code, o.relayURL); err != nil {
			return err
		}
	}

	// A pipe may take a while, so read it while waiting for the other side.
	type spooled struct {
		src *transfer.Source
		err error
	}
	input := make(chan spooled, 1)
	if target == "-" && !typed {
		go func() {
			src, err := transfer.Spool(interruptible{ctx, a.in}, "stdin")
			input <- spooled{src, err}
		}()
	}

	if err := o.establish(ctx, a, sess); err != nil {
		return err
	}
	if text != "" {
		err = transfer.SendText(ctx, sess, text)
	} else {
		if src == nil {
			s := <-input
			if s.err != nil {
				return fmt.Errorf("reading standard input: %w", s.err)
			}
			src = s.src
			defer src.Close()
		}
		err = transfer.Send(ctx, sess, src, transfer.SendOptions{
			Transit:  o.transitOptions(a),
			Status:   o.status(a),
			Progress: o.progress(a, quiet),
		})
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(o.status(a), "Sent. The other side has confirmed it.")
	return nil
}

// progress returns where to draw a progress bar, if anywhere.
func (o *sessionOptions) progress(a *app, quiet bool) io.Writer {
	if o.silent || quiet || !isTerminal(a.err) {
		return nil
	}
	return a.err
}

// codeURI is how phone apps expect a code in a QR code.
func codeURI(code, relayURL string) string {
	uri := "wormhole-transfer:" + url.PathEscape(code)
	if relayURL != rendezvous.DefaultRelayURL {
		uri += "?rendezvous=" + url.QueryEscape(relayURL)
	}
	return uri
}

func printQR(w io.Writer, code, relayURL string) error {
	qr, err := qrcode.New(codeURI(code, relayURL), qrcode.Medium)
	if err != nil {
		return fmt.Errorf("drawing the QR code: %w", err)
	}
	fmt.Fprintln(w, qr.ToSmallString(false))
	return nil
}

var receiveCommand = command{
	name:     "receive",
	synopsis: []string{"[options] [code]", "[options] - [code]"},
	summary:  "Receive a file, a directory or a text message",
	about: `
With -, it writes a file to its standard output, or a directory as a zip file.
Without a code, it takes the one in the environment variable ` + codeVariable + `,
or asks for it.`,
	setup: func(f *flags) runFunc {
		var o sessionOptions
		var output string
		var accept, resume, quiet bool
		f.string(&output, "", "path", "where to store it: a new name, or a directory", "o", "output-file")
		f.bool(&accept, "don't ask; existing and hidden names still need -o", "y", "accept-file")
		f.bool(&resume, "continue an interrupted transfer of the same file", "r", "resume")
		o.register(f, rendezvous.DefaultAppID)
		o.registerZero(f)
		o.registerVerify(f)
		f.bool(&quiet, "show no progress bar", "q", "hide-progress")
		o.registerTransit(f)

		return func(ctx context.Context, a *app, args []string) (err error) {
			var stdout io.Writer
			if len(args) > 0 && args[0] == "-" {
				stdout = a.out
				if isTerminal(a.out) {
					stdout = &safe.Writer{W: a.out}
				}
				args = args[1:]
			}
			if err := o.setCode(args); err != nil {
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
			return transfer.Receive(ctx, sess, transfer.ReceiveOptions{
				Transit:  o.transitOptions(a),
				Status:   o.status(a),
				Progress: o.progress(a, quiet),
				Text:     a.printMessage,
				Stdout:   stdout,
				Output:   output,
				Accept:   accept,
				Resume:   resume,
				Confirm: func(ctx context.Context, question string, byDefault bool) (bool, error) {
					return a.ask(ctx, a.in, question, byDefault)
				},
			})
		}
	},
}

// printMessage prints a text message from the other side.
func (a *app) printMessage(text string) error {
	if isTerminal(a.out) {
		text = safe.Text(text)
	}
	_, err := fmt.Fprintln(a.out, text)
	return err
}
