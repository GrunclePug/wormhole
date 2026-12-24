package cli

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transfer"
	"github.com/grunclepug/wormhole/internal/transit"
)

// sessionOptions are the options that decide how two sides meet.
type sessionOptions struct {
	relayURL string
	appID    string
	transit  string
	code     string
	zero     bool
	words    int
	silent   bool
	verify   bool

	// allowZero is set for commands that work with the public code.
	allowZero bool
	// usualAppID is what the command uses unless the user says otherwise.
	usualAppID string
}

// register declares the options that every command has.
func (o *sessionOptions) register(f *flags, appID string) {
	o.usualAppID = appID
	f.string(&o.code, "", "code", "use this code, such as 4-purple-sausages", "c", "code")
	f.string(&o.relayURL, rendezvous.DefaultRelayURL, "url", "mailbox server, the same on both sides", "relay-url")
	f.string(&o.appID, appID, "id", "application ID, the same on both sides", "appid")
	f.bool(&o.silent, "print only what matters to a script", "s", "silent")
}

func (o *sessionOptions) registerTransit(f *flags) {
	f.string(&o.transit, transit.DefaultRelay, "address", "transit relay for when there is no direct route", "transit-helper")
}

func (o *sessionOptions) registerWords(f *flags) {
	f.int(&o.words, 2, "number", "words in a new code", "code-length")
}

func (o *sessionOptions) registerZero(f *flags) {
	o.allowZero = true
	f.bool(&o.zero, "use the public code 0-, which protects nothing", "0", "zeromode")
}

func (o *sessionOptions) registerVerify(f *flags) {
	f.bool(&o.verify, "show a verification string to compare with the other side", "verify")
}

func (o *sessionOptions) transitOptions(a *app) transit.Options {
	return transit.Options{Relay: o.transit, Listen: a.listen}
}

// status returns where to write messages that --silent leaves out.
func (o *sessionOptions) status(a *app) io.Writer {
	if o.silent {
		return io.Discard
	}
	return a.err
}

// setCode takes the code from at most one of the places it can come from, and
// checks it and the other options.
func (o *sessionOptions) setCode(args []string) error {
	if o.transit != "" {
		if err := transit.CheckRelay(o.transit); err != nil {
			return usageError{err}
		}
	}
	given := len(args)
	if o.code != "" {
		given++
	}
	if o.zero {
		given++
	}
	switch {
	case len(args) > 1:
		return usagef("unexpected argument %q", args[1])
	case given > 1:
		return usagef("more than one code given")
	case len(args) == 1:
		o.code = args[0]
	case o.zero:
		o.code = rendezvous.ZeroCode
	}
	if o.code == "" {
		return nil
	}
	return o.checkCode()
}

func (o *sessionOptions) checkCode() error {
	if _, err := rendezvous.ParseCode(o.code); err != nil {
		return usageError{err}
	}
	if o.code == rendezvous.ZeroCode && !o.allowZero {
		return usagef("the code %s is public, so anyone could connect; choose another", rendezvous.ZeroCode)
	}
	return nil
}

// needCode asks for the code if none was given.
func (o *sessionOptions) needCode(ctx context.Context, a *app) (err error) {
	if o.code != "" {
		return nil
	}
	if o.code, err = a.askCode(ctx); err != nil {
		return err
	}
	return o.checkCode()
}

// join starts a session with a code from the other side.
func (o *sessionOptions) join(ctx context.Context, a *app) (*rendezvous.Session, error) {
	if err := o.needCode(ctx, a); err != nil {
		return nil, err
	}
	o.warnZero(a)
	sess, err := rendezvous.NewSessionWithCode(ctx, o.relayURL, o.appID, o.code)
	if err != nil {
		return nil, err
	}
	fmt.Fprintln(o.status(a), "Waiting for the other side...")
	return sess, nil
}

// host starts a session, with a new code unless there is one already, and
// tells the user what to run on the other side.
func (o *sessionOptions) host(ctx context.Context, a *app, onOtherSide func(code string) string) (*rendezvous.Session, error) {
	var sess *rendezvous.Session
	var err error
	generated := o.code == ""
	if generated {
		if o.words < 1 {
			return nil, usagef("--code-length must be at least 1")
		}
		sess, o.code, err = rendezvous.NewSession(ctx, o.relayURL, o.appID, o.words)
	} else {
		o.warnZero(a)
		sess, err = rendezvous.NewSessionWithCode(ctx, o.relayURL, o.appID, o.code)
	}
	if err != nil {
		return nil, err
	}
	switch {
	case !o.silent:
		fmt.Fprintf(a.err, "Wormhole code is: %s\nOn the other computer, please run:\n\n    %s%s\n\n", o.code, onOtherSide(shellQuote(o.code)), o.forOtherSide())
	case generated:
		fmt.Fprintln(a.err, o.code)
	}
	return sess, nil
}

// forOtherSide returns those of our options that the other side needs as well.
func (o *sessionOptions) forOtherSide() string {
	var args []string
	if o.relayURL != rendezvous.DefaultRelayURL {
		args = append(args, "--relay-url", o.relayURL)
	}
	if o.transit != "" && o.transit != transit.DefaultRelay {
		args = append(args, "--transit-helper", o.transit)
	}
	if o.appID != o.usualAppID {
		args = append(args, "--appid", o.appID)
	}
	if o.verify {
		args = append(args, "--verify")
	}
	if args == nil {
		return ""
	}
	return " " + shellJoin(args)
}

func (o *sessionOptions) warnZero(a *app) {
	if o.code == rendezvous.ZeroCode {
		fmt.Fprintf(o.status(a), "Warning: the code %s is public. Anyone on the same relay can take the other side's place.\n", rendezvous.ZeroCode)
	}
}

// establish waits for the other side and, with --verify, has the user check
// that it is the right one.
func (o *sessionOptions) establish(ctx context.Context, a *app, sess *rendezvous.Session) error {
	verifier, err := sess.EstablishKey(ctx)
	if err != nil || !o.verify {
		return err
	}
	fmt.Fprintf(a.err, "Verifier: %s\n", hex.EncodeToString(verifier))
	ok, err := a.askTerminal(ctx, "Does the other side show the same verifier?")
	if err != nil {
		return err
	}
	if !ok {
		return errVerifier
	}
	return nil
}

var errVerifier = errors.New("the verifiers don't match, so this isn't the right computer")

// finish closes sess. If it was cut short by err, it tells the other side, which
// would otherwise keep waiting.
func finish(ctx context.Context, sess *rendezvous.Session, err error) {
	if err == nil {
		sess.Close(ctx, rendezvous.MoodHappy)
		return
	}
	mood, reason := rendezvous.MoodErrory, "something went wrong"
	switch {
	case errors.Is(err, errVerifier):
		mood, reason = rendezvous.MoodScary, "the verifiers don't match"
	case errors.Is(err, transfer.ErrRejected):
		reason = transfer.ErrRejected.Error()
	case ctx.Err() != nil:
		reason = "cancelled"
	}
	transfer.Refuse(ctx, sess, reason)
	sess.Close(ctx, mood)
}
