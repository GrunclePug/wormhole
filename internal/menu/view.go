package menu

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	reset  = "\x1b[0m"
	bold   = "\x1b[1m"
	dim    = "\x1b[2m"
	red    = "\x1b[31m"
	green  = "\x1b[32m"
	yellow = "\x1b[33m"
	cyan   = "\x1b[36m"

	clearScreen = "\x1b[2J\x1b[H"
	hideCursor  = "\x1b[?25l"
	showCursor  = "\x1b[?25h"
)

const (
	maxWidth   = 90
	titleWidth = 26
)

// print writes to the terminal, which is in raw mode.
func (m *menu) print(s string) {
	fmt.Fprint(m.term.Out, strings.ReplaceAll(s, "\n", "\r\n"))
}

func (m *menu) draw() {
	width, height := m.term.Size()
	m.print(hideCursor + clearScreen + strings.Join(m.view(min(width, maxWidth), height), "\n"))
}

// span is a piece of a line in one style.
type span struct{ style, text string }

// line joins spans and cuts them off at width. The text must consist of
// characters that are one column wide.
func line(width int, spans ...span) string {
	var b strings.Builder
	for _, s := range spans {
		n := utf8.RuneCountInString(s.text)
		if n > width {
			s.text = string([]rune(s.text)[:width])
			n = width
		}
		width -= n
		if s.style == "" || s.text == "" {
			b.WriteString(s.text)
			continue
		}
		b.WriteString(s.style + s.text + reset)
	}
	return b.String()
}

func box(width int, style, title string) []string {
	inner := max(width-2, 0)
	pad := max(inner-utf8.RuneCountInString(title), 0)
	return []string{
		line(width, span{style, "╔" + strings.Repeat("═", inner) + "╗"}),
		line(width, span{style, "║" + strings.Repeat(" ", pad/2) + title + strings.Repeat(" ", pad-pad/2) + "║"}),
		line(width, span{style, "╚" + strings.Repeat("═", inner) + "╝"}),
	}
}

// view returns the lines of the screen, no more than height of them.
func (m *menu) view(width, height int) []string {
	if m.help {
		return m.viewHelp(width, height)
	}
	here := m.path[len(m.path)-1]
	var titles []string
	for _, l := range m.path {
		titles = append(titles, l.item.Title)
	}

	const others = 10 // lines that don't hold an item
	items := here.item.Items
	var lines []string
	if height >= others+len(items) {
		lines = append(box(width, bold+cyan, "✦  WORMHOLE  ✦"), "")
	}
	lines = append(lines,
		line(width, span{bold, " " + strings.Join(titles, " ▸ ")}),
		line(width, span{dim, " " + here.item.Summary}),
		"")
	// Without the box, there may still not be room for all of them.
	room := min(max(height-others+4, 1), len(items))
	first := min(max(here.index-room/2, 0), len(items)-room)
	for i := first; i < first+room; i++ {
		item := items[i]
		title := fmt.Sprintf("[%d] %s", i+1, item.Title)
		if item.Items != nil {
			title += " →"
		}
		title = fmt.Sprintf("%-*s ", titleWidth, title)
		if i == here.index {
			lines = append(lines, line(width, span{bold + cyan, "  ▸ " + title}, span{"", item.Summary}))
		} else {
			lines = append(lines, line(width, span{dim, "    " + title + item.Summary}))
		}
	}
	lines = append(lines, "",
		line(width, span{dim, strings.Repeat("─", width)}),
		line(width, span{bold, " ↑/↓"}, span{"", " Move  "}, span{bold, "Enter"}, span{"", " Select  "},
			span{bold, "?"}, span{"", " Help  "}, span{bold, "q"}, span{"", " Back"}))
	return lines[:min(len(lines), height)]
}

func (m *menu) viewHelp(width, height int) []string {
	here := m.path[len(m.path)-1]
	item := here.item.Items[here.index]
	text := wrap(item.Help, width)
	room := max(height-6, 1)
	m.scroll = min(m.scroll, max(len(text)-room, 0))
	shown := text[m.scroll:min(m.scroll+room, len(text))]

	lines := append(box(width, bold+yellow, item.Title), "")
	lines = append(lines, shown...)
	footer := []span{{bold, " Enter"}, {"", " Back"}}
	if len(text) > room {
		footer = append(footer, span{bold, "  ↑/↓"}, span{"", fmt.Sprintf(" Scroll (%d–%d of %d)", m.scroll+1, m.scroll+len(shown), len(text))})
	}
	lines = append(lines, "", line(width, footer...))
	return lines[:min(len(lines), height)]
}

// wrap breaks lines at spaces so that they fit. The rest of a broken line is
// indented like its start.
func wrap(text string, width int) []string {
	width = max(width, 10)
	var out []string
	for l := range strings.Lines(text) {
		l = strings.TrimRight(l, " \n")
		indent := l[:len(l)-len(strings.TrimLeft(l, " "))]
		for utf8.RuneCountInString(l) > width {
			r := []rune(l)
			cut := width
			for i := width; i > len(indent); i-- {
				if r[i] == ' ' {
					cut = i
					break
				}
			}
			out = append(out, strings.TrimRight(string(r[:cut]), " "))
			l = indent + strings.TrimLeft(string(r[cut:]), " ")
			if len(indent) >= width {
				l = strings.TrimLeft(l, " ")
				indent = ""
			}
		}
		out = append(out, l)
	}
	return out
}

func (m *menu) drawReady(command, note string) {
	width, _ := m.term.Size()
	width = min(width, maxWidth)
	lines := append(box(width, bold+green, "READY TO RUN"), "")
	for _, l := range wrap(command, width-2) {
		lines = append(lines, "  "+bold+l+reset)
	}
	lines = append(lines, "",
		line(width, span{bold + green, "  Enter"}, span{"", "  Run it now"}),
		line(width, span{bold + cyan, "  c"}, span{"", "      Copy it to the clipboard"}),
		line(width, span{bold, "  q"}, span{"", "      Go back"}),
		"")
	if note != "" {
		lines = append(lines, line(width, span{yellow, "  " + note}))
	}
	m.print(hideCursor + clearScreen + strings.Join(lines, "\n"))
}
