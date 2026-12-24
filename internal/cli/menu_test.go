package cli

import (
	"strings"
	"testing"

	"github.com/grunclepug/rig/flexflag"
	"github.com/grunclepug/rig/teststub"
	"github.com/grunclepug/wormhole/internal/menu"
)

// TestMenuMatchesCommands checks that every option the menu uses exists.
func TestMenuMatchesCommands(t *testing.T) {
	var walk func(item *menu.Item)
	walk = func(item *menu.Item) {
		if item.Help == "" {
			t.Errorf("%s has no help", item.Title)
		}
		for _, sub := range item.Items {
			walk(sub)
		}
		if item.Items != nil {
			return
		}
		c, ok := findCommand(item.Args[0])
		if !ok {
			t.Fatalf("%s runs %q", item.Title, item.Args)
		}
		args := append([]string(nil), item.Args[1:]...)
		for _, f := range item.Fields {
			switch {
			case f.YesNo:
				args = append(args, f.Flag)
			case f.Flag == "":
				args = append(args, "7-a-b")
			default:
				args = append(args, f.Flag, "1")
			}
		}
		f := newFlags(c.name)
		c.setup(f)
		if _, err := flexflag.Parse(f.set, args); err != nil {
			t.Errorf("%s: wormhole %s %s: %v", item.Title, c.name, strings.Join(args, " "), err)
		}
	}
	walk(menuTree())
}

// TestMenuHidesArguments: other users can see the arguments of a program, and
// these may include a code.
func TestMenuHidesArguments(t *testing.T) {
	t.Setenv("WORMHOLE_TEST_AS_PROGRAM", "1")
	var out, errs buffer
	a := &app{in: noInput, out: &out, err: &errs}
	// The first command shows its own arguments, and the environment it leaves.
	env := teststub.New(t)
	env.Write("ssh", `tr '\0' ' ' < /proc/$PPID/cmdline; echo; env`)
	env.PrependPATH()
	if err := a.runSelf(t.Context(), []string{"ssh", "7-secret code"}); err == nil {
		t.Error("no error for a bad code")
	}
	if err := a.runSelf(t.Context(), []string{"ssh", "7-secret-code"}); err != nil {
		t.Fatal(err, errs.String())
	}
	shown, rest, _ := strings.Cut(out.String(), "\n")
	if shown == "" || strings.Contains(shown, "secret") || strings.Contains(rest, argsVariable) {
		t.Errorf("the arguments are %q, and then %s", shown, rest)
	}
}

func TestMenuNeedsATerminal(t *testing.T) {
	r := start(t, noInput, "", "menu")
	if code := r.wait(t); code != exitFailure || !strings.Contains(r.err.String(), "needs a terminal") {
		t.Fatalf("exit %d, %q", code, r.err.String())
	}
}
