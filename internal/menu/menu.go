// Package menu is a full-screen terminal menu that helps to put together a
// command line. It runs the result as a separate program.
package menu

import (
	"errors"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// Item is an entry: either a submenu with Items, or a command.
type Item struct {
	Title   string
	Summary string
	Help    string

	Items []*Item

	Args   []string // the start of the command line
	Fields []Field  // what to ask the user for the rest of it
}

// Field is a question whose answer becomes part of the command line.
type Field struct {
	Label    string
	Hint     string
	Default  string // for a yes-or-no question, "y" or "n"
	Required bool
	YesNo    bool
	Path     bool   // a leading ~/ means the home directory
	Flag     string // the option it sets; if empty, it is an argument
}

// Terminal is what the menu runs on. In must give up when the program is told
// to end.
type Terminal struct {
	In   io.Reader
	Out  io.Writer
	Size func() (width, height int)
	// Raw switches the terminal to raw mode until restore is called.
	Raw func() (restore func(), err error)
}

// NewTerminal returns the Terminal behind the file descriptor fd.
func NewTerminal(in io.Reader, out io.Writer, fd int) Terminal {
	// The state from before the menu. A command may leave behind another one.
	var original *term.State
	return Terminal{
		In:  in,
		Out: out,
		Size: func() (int, int) {
			w, h, err := term.GetSize(fd)
			if err != nil || w <= 0 || h <= 0 {
				return 80, 24
			}
			return w, h
		},
		Raw: func() (func(), error) {
			state, err := term.MakeRaw(fd)
			if err != nil {
				return nil, err
			}
			if original == nil {
				original = state
			}
			return func() { _ = term.Restore(fd, original) }, nil
		},
	}
}

// Actions are what the menu can do with a finished command line.
type Actions struct {
	Program string                     // its name, for display
	Quote   func(args []string) string // renders it for a shell
	Run     func(args []string) error
	Copy    func(text string) error
}

// Run shows the menu until the user leaves it.
func Run(root *Item, t Terminal, actions Actions) error {
	m := &menu{path: []level{{item: root}}, term: t, actions: actions}
	restore, err := t.Raw()
	if err != nil {
		return err
	}
	m.restore = restore
	defer func() {
		m.print(showCursor + clearScreen)
		m.restore()
	}()
	return m.loop()
}

type level struct {
	item  *Item
	index int
}

type menu struct {
	path    []level // from the root to the submenu on display
	help    bool
	scroll  int // of the help
	term    Terminal
	actions Actions
	restore func()
}

type key int

const (
	keyOther key = iota
	keyUp
	keyDown
	keySelect
	keyBack
	keyHelp
	keyCopy
	keyInterrupt
	keyDigit // keyDigit+n is the digit n
)

// parseKeys splits what one read returned into key presses.
func parseKeys(b []byte) []key {
	var keys []key
	for len(b) > 0 {
		if len(b) >= 3 && b[0] == 0x1b && (b[1] == '[' || b[1] == 'O') {
			k := keyOther
			switch b[2] {
			case 'A':
				k = keyUp
			case 'B':
				k = keyDown
			case 'C':
				k = keySelect
			case 'D':
				k = keyBack
			}
			keys = append(keys, k)
			b = b[3:]
			if k == keyOther {
				return keys // a longer sequence, which has no use here
			}
			continue
		}
		k := keyOther
		switch c := b[0]; {
		case c == 3:
			k = keyInterrupt
		case c == 'k':
			k = keyUp
		case c == 'j':
			k = keyDown
		case c == '\r' || c == '\n' || c == ' ':
			k = keySelect
		case c == 'q' || c == 'b' || c == 0x1b:
			k = keyBack
		case c == '?' || c == 'h':
			k = keyHelp
		case c == 'c':
			k = keyCopy
		case c >= '1' && c <= '9':
			k = keyDigit + key(c-'0')
		}
		keys = append(keys, k)
		b = b[1:]
	}
	return keys
}

// update handles a key press. It returns the command that was chosen, if any,
// and whether the user is done with the menu.
func (m *menu) update(k key) (chosen *Item, done bool) {
	here := &m.path[len(m.path)-1]
	if m.help {
		switch k {
		case keyUp:
			m.scroll = max(m.scroll-1, 0)
		case keyDown:
			m.scroll++ // view limits it
		case keyInterrupt:
			return nil, true
		default:
			m.help = false
		}
		return nil, false
	}
	switch {
	case k == keyUp:
		here.index = max(here.index-1, 0)
	case k == keyDown:
		here.index = min(here.index+1, len(here.item.Items)-1)
	case k == keyHelp:
		m.help, m.scroll = true, 0
	case k == keyInterrupt:
		return nil, true
	case k == keyBack:
		if len(m.path) == 1 {
			return nil, true
		}
		m.path = m.path[:len(m.path)-1]
	case k == keySelect:
		item := here.item.Items[here.index]
		if item.Items == nil {
			return item, false
		}
		m.path = append(m.path, level{item: item})
	case k > keyDigit:
		if i := int(k-keyDigit) - 1; i < len(here.item.Items) {
			here.index = i
		}
	}
	return nil, false
}

func (m *menu) loop() error {
	buf := make([]byte, 64)
	for {
		m.draw()
		n, err := m.term.In.Read(buf)
		if err != nil {
			return ignoreEOF(err)
		}
		for _, k := range parseKeys(buf[:n]) {
			chosen, done := m.update(k)
			if done {
				return nil
			}
			if chosen != nil {
				if err := m.launch(chosen); err != nil {
					return ignoreEOF(err)
				}
				break // the rest was typed at another screen
			}
		}
	}
}

func ignoreEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

var errCancelled = errors.New("cancelled")

// launch asks for what item needs and runs it. An error means the terminal is
// gone.
func (m *menu) launch(item *Item) error {
	args, err := m.form(item)
	if errors.Is(err, errCancelled) {
		return nil
	}
	if err != nil {
		return err
	}
	line := m.actions.Program + " " + m.actions.Quote(args)
	note := ""
	buf := make([]byte, 64)
	for {
		m.drawReady(line, note)
		n, err := m.term.In.Read(buf)
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		switch parseKeys(buf[:n])[0] {
		case keySelect:
			return m.run(line, args)
		case keyCopy:
			if err := m.actions.Copy(line); err != nil {
				note = "Could not copy it: " + err.Error()
			} else {
				note = "Copied to the clipboard."
			}
		case keyBack, keyInterrupt:
			return nil
		}
	}
}

// run hands the terminal over to the command.
func (m *menu) run(line string, args []string) error {
	m.print(clearScreen + showCursor + green + "$ " + line + reset + "\n\n")
	m.restore()
	runErr := m.actions.Run(args)
	restore, err := m.term.Raw()
	if err != nil {
		return err
	}
	m.restore = restore
	result := "Done."
	if runErr != nil {
		result = "It ended with an error: " + runErr.Error() + "."
	}
	m.print("\n" + dim + result + " Press any key to return to the menu." + reset)
	_, err = m.term.In.Read(make([]byte, 64))
	return err
}

// form asks the item's questions and returns the command line.
func (m *menu) form(item *Item) ([]string, error) {
	args := append([]string(nil), item.Args...)
	if len(item.Fields) == 0 {
		return args, nil
	}
	width, height := m.term.Size()
	m.print(clearScreen + showCursor + bold + cyan + item.Title + reset + "\n" +
		dim + "Press Enter to accept a default, or Ctrl+C to go back." + reset + "\n\n")

	t := term.NewTerminal(struct {
		io.Reader
		io.Writer
	}{m.term.In, m.term.Out}, "  > ")
	_ = t.SetSize(width, height)

	var positional []string
	for _, f := range item.Fields {
		answer, err := m.askField(t, f)
		if errors.Is(err, io.EOF) { // which stands for Ctrl+C here
			return nil, errCancelled
		}
		if err != nil {
			return nil, err
		}
		switch {
		case f.YesNo:
			if answer == "y" {
				args = append(args, f.Flag)
			}
		case answer == "":
		case f.Flag == "":
			positional = append(positional, answer)
		case strings.HasPrefix(answer, "-"):
			args = append(args, f.Flag+"="+answer)
		default:
			args = append(args, f.Flag, answer)
		}
	}
	for _, p := range positional {
		if strings.HasPrefix(p, "-") {
			args = append(args, "--")
			break
		}
	}
	return append(args, positional...), nil
}

func (m *menu) askField(t *term.Terminal, f Field) (string, error) {
	prompt := bold + f.Label + reset
	if f.Hint != "" {
		prompt += dim + " – " + f.Hint + reset
	}
	switch {
	case f.YesNo && f.Default == "y":
		prompt += yellow + " [Y/n]" + reset
	case f.YesNo:
		prompt += yellow + " [y/N]" + reset
	case f.Default != "":
		prompt += yellow + " [" + f.Default + "]" + reset
	}
	for {
		m.print(prompt + "\n")
		line, err := t.ReadLine()
		if err != nil && !errors.Is(err, term.ErrPasteIndicator) {
			return "", err
		}
		answer := strings.TrimSpace(line)
		if answer == "" {
			answer = f.Default
		}
		if f.YesNo {
			switch strings.ToLower(answer) {
			case "y", "yes":
				return "y", nil
			case "n", "no", "":
				return "n", nil
			}
			m.print(red + "  Please answer y or n." + reset + "\n")
			continue
		}
		if answer == "" && f.Required {
			m.print(red + "  This one is needed." + reset + "\n")
			continue
		}
		if f.Path {
			answer = expandHome(answer)
		}
		return answer, nil
	}
}

// expandHome does what a shell would do with a leading ~/.
func expandHome(path string) string {
	rest, ok := strings.CutPrefix(path, "~")
	if !ok || rest != "" && rest[0] != '/' {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	return home + rest // Join would take link/.. for the directory that link is in
}
