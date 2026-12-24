package cli

import (
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// flags declares the options of a command together with their help, so that the
// two can't drift apart.
type flags struct {
	set  *flag.FlagSet
	docs []flagDoc
}

type flagDoc struct {
	names string // for example "-o, --output-file <path>"
	help  string
	value string // the default, if worth mentioning
}

func newFlags(command string) *flags {
	set := flag.NewFlagSet(command, flag.ContinueOnError)
	set.SetOutput(io.Discard) // the caller reports errors and prints help
	return &flags{set: set}
}

func (f *flags) document(names []string, arg, help, value string) {
	dashed := make([]string, len(names))
	for i, n := range names {
		dashed[i] = "--" + n
		if len(n) == 1 {
			dashed[i] = "-" + n
		}
	}
	text := strings.Join(dashed, ", ")
	if arg != "" {
		text += " <" + arg + ">"
	}
	f.docs = append(f.docs, flagDoc{text, help, value})
}

func (f *flags) bool(p *bool, help string, names ...string) {
	for _, n := range names {
		f.set.BoolVar(p, n, false, help)
	}
	f.document(names, "", help, "")
}

func (f *flags) string(p *string, value, arg, help string, names ...string) {
	for _, n := range names {
		f.set.StringVar(p, n, value, help)
	}
	f.document(names, arg, help, value)
}

func (f *flags) int(p *int, value int, arg, help string, names ...string) {
	for _, n := range names {
		f.set.IntVar(p, n, value, help)
	}
	f.document(names, arg, help, strconv.Itoa(value))
}

func (f *flags) help() string {
	var b strings.Builder
	for _, d := range f.docs {
		fmt.Fprintf(&b, "  %-27s %s", d.names, d.help)
		if d.value != "" {
			sep := " "
			if len(d.help)+len(d.value) > 38 {
				sep = "\n" + strings.Repeat(" ", 30)
			}
			fmt.Fprintf(&b, "%s(default: %s)", sep, d.value)
		}
		b.WriteByte('\n')
	}
	return b.String()
}
