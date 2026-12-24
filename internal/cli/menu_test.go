package cli

import (
	"strings"
	"testing"

	"github.com/grunclepug/rig/flexflag"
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

func TestMenuNeedsATerminal(t *testing.T) {
	r := start(t, noInput, "", "menu")
	if code := r.wait(t); code != exitFailure || !strings.Contains(r.err.String(), "needs a terminal") {
		t.Fatalf("exit %d, %q", code, r.err.String())
	}
}
