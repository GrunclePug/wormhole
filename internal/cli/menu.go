package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/grunclepug/wormhole/internal/clip"
	"github.com/grunclepug/wormhole/internal/menu"
)

func menuCommand() command {
	return command{
		name:     "menu",
		synopsis: []string{""},
		summary:  "Choose what to do from a menu",
		setup: func(*flags) runFunc {
			return func(ctx context.Context, a *app, args []string) error {
				if len(args) > 0 {
					return usagef("unexpected argument %q", args[0])
				}
				in, ok := a.in.(*os.File)
				if !ok || !isTerminal(a.in) || !isTerminal(a.out) {
					return errors.New("the menu needs a terminal")
				}
				return menu.Run(menuTree(), menu.NewTerminal(interruptible{ctx, a.in}, a.out, int(in.Fd())), menu.Actions{
					Program: "wormhole",
					Quote:   shellJoin,
					Run:     func(args []string) error { return a.runSelf(ctx, args) },
					Copy:    func(text string) error { return clip.Write(ctx, text) },
				})
			}
		},
	}
}

// argsVariable is the environment variable in which the menu passes a command
// line on to the wormhole that it starts. Other users can see the arguments of a
// program, and these may include a code.
const argsVariable = "WORMHOLE_MENU_ARGS"

// menuArgs returns the command line from the menu that started us, if one did.
func menuArgs() (args []string, ok bool) {
	v, ok := os.LookupEnv(argsVariable)
	if !ok {
		return nil, false
	}
	os.Unsetenv(argsVariable) // it isn't for the programs that we start
	err := json.Unmarshal([]byte(v), &args)
	return args, err == nil
}

// runSelf runs another wormhole. It gets Ctrl+C and the terminal to itself,
// so whatever it leaves behind doesn't affect the menu.
func (a *app) runSelf(ctx context.Context, args []string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	data, err := json.Marshal(args)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, self)
	cmd.Env = append(os.Environ(), argsVariable+"="+string(data))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.in, a.out, a.err
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	return cmd.Run()
}

func menuTree() *menu.Item {
	code := menu.Field{Label: "Wormhole code", Hint: "from the other side", Required: true}
	ownCode := menu.Field{Label: "Code of your own", Hint: "leave empty for a new one", Flag: "--code"}
	qr := menu.Field{Label: "Show a QR code?", Hint: "for phone apps", YesNo: true, Flag: "--qr"}

	root := &menu.Item{Title: "Menu", Summary: "What would you like to do?", Items: []*menu.Item{
		{Title: "Send", Summary: "Send something, or share a port", Items: []*menu.Item{
			{Title: "File or directory", Summary: "Send it from this machine", Args: []string{"send"}, Fields: []menu.Field{
				{Label: "Path", Required: true, Path: true}, ownCode, qr,
			}},
			{Title: "Text message", Summary: "Type a message and send it", Args: []string{"send", "--text", "-"}, Fields: []menu.Field{ownCode, qr}},
			{Title: "Clipboard", Summary: "Send the text on the clipboard", Args: []string{"clip", "send"}, Fields: []menu.Field{ownCode}},
			{Title: "Share a TCP port", Summary: "Let the other side connect to it", Args: []string{"tunnel"}, Fields: []menu.Field{
				{Label: "Port", Hint: "such as 8080", Required: true}, ownCode,
			}},
			{Title: "Share SSH", Summary: "Let the other side log in", Args: []string{"ssh", "--serve"}, Fields: []menu.Field{ownCode}},
		}},
		{Title: "Receive", Summary: "Receive something, or connect to a shared port", Items: []*menu.Item{
			{Title: "File or text", Summary: "Receive a file, directory or message", Args: []string{"receive"}, Fields: []menu.Field{
				code,
				{Label: "Where to store it", Hint: "leave empty for the current directory", Path: true, Flag: "--output-file"},
				{Label: "Resume an interrupted transfer?", YesNo: true, Flag: "--resume"},
				{Label: "Accept without asking?", YesNo: true, Flag: "--accept-file"},
			}},
			{Title: "Clipboard", Summary: "Receive text into the clipboard", Args: []string{"clip", "receive"}, Fields: []menu.Field{code}},
			{Title: "Shared TCP port", Summary: "Connect to a port of the other side", Args: []string{"tunnel"}, Fields: []menu.Field{
				code, {Label: "Port on this machine", Default: "8080", Flag: "--listen"},
			}},
			{Title: "SSH", Summary: "Log in to the other side", Args: []string{"ssh"}, Fields: []menu.Field{
				{Label: "Where to", Hint: "<user>@<code>, or only the code", Required: true},
			}},
		}},
		{Title: "Chat", Summary: "Exchange lines of text", Items: []*menu.Item{
			{Title: "Start a chat", Summary: "Get a code for the other side", Args: []string{"chat"}, Fields: []menu.Field{ownCode}},
			{Title: "Join a chat", Summary: "Use the code from the other side", Args: []string{"chat"}, Fields: []menu.Field{code}},
			{Title: "Listen", Summary: "Only print what the other side sends", Args: []string{"listen"}, Fields: []menu.Field{
				{Label: "Wormhole code", Hint: "leave empty for a new one"},
			}},
		}},
		{Title: "Run a relay", Summary: "Run a mailbox server and transit relay", Args: []string{"relay"}, Fields: []menu.Field{
			{Label: "Address", Hint: "0.0.0.0 for every interface", Default: "127.0.0.1", Flag: "--host"},
			{Label: "Mailbox port", Default: "4000", Flag: "--ws-port"},
			{Label: "Transit port", Default: "4001", Flag: "--transit-port"},
		}},
	}}
	addHelp(root)
	return root
}

// addHelp gives every command its --help text, and every submenu a list.
func addHelp(item *menu.Item) {
	if item.Items == nil {
		if c, ok := findCommand(item.Args[0]); ok {
			item.Help = c.help()
		}
		return
	}
	var b strings.Builder
	b.WriteString(item.Summary + ".\n\n")
	for _, sub := range item.Items {
		addHelp(sub)
		b.WriteString("  " + sub.Title + ": " + sub.Summary + "\n")
	}
	item.Help = b.String()
}
