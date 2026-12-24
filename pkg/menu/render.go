package menu

import (
	"fmt"
	"strings"
)

// renderMenu draws the active menu view with header, breadcrumbs, items, and status footer
func (m *MenuController) renderMenu(width int) {
	// Breadcrumb trail
	var breadcrumbs []string
	for _, menu := range m.stack {
		breadcrumbs = append(breadcrumbs, menu.Title)
	}
	trail := strings.Join(breadcrumbs, " " + AnsiYellow + "▸" + AnsiReset + " ")

	// Banner
	bannerText := "✦  MAGIC WORMHOLE  ✦"
	padTotal := width - 4 - len(bannerText)
	padLeft := padTotal / 2
	padRight := padTotal - padLeft
	if padLeft < 0 {
		padLeft = 0
	}
	if padRight < 0 {
		padRight = 0
	}

	borderLine := strings.Repeat("═", width-2)
	fmt.Printf("%s%s╔%s╗%s\r\n", AnsiBold, AnsiCyan, borderLine, AnsiReset)
	fmt.Printf("%s%s║%s%s%s%s%s%s║%s\r\n", AnsiBold, AnsiCyan, strings.Repeat(" ", padLeft), AnsiWhite+AnsiBold, bannerText, AnsiReset, strings.Repeat(" ", padRight), AnsiBold+AnsiCyan, AnsiReset)
	fmt.Printf("%s%s╚%s╝%s\r\n\r\n", AnsiBold, AnsiCyan, borderLine, AnsiReset)

	// Breadcrumb & Menu Header
	fmt.Printf(" %sLocation:%s %s%s%s\r\n", AnsiDim, AnsiReset, AnsiBold, trail, AnsiReset)
	currMenu := m.currentMenu()
	if currMenu.Description != "" {
		fmt.Printf(" %s%s%s\r\n", AnsiDim, currMenu.Description, AnsiReset)
	}
	fmt.Print("\r\n")

	currIdx := m.currentIndex()

	// Menu items
	for i, item := range currMenu.Items {
		isHighlighted := (i == currIdx)
		prefix := "    "
		if isHighlighted {
			prefix = AnsiBold + AnsiCyan + "  ▸ " + AnsiReset
		}

		keyLabel := ""
		if item.Key != "" {
			keyLabel = fmt.Sprintf("[%s] ", item.Key)
		} else {
			keyLabel = fmt.Sprintf("[%d] ", i+1)
		}

		titleStr := item.Title
		if item.SubMenu != nil {
			titleStr += " →"
		}

		if isHighlighted {
			fmt.Printf("%s%s%s%-30s%s %s%s%s\r\n",
				prefix,
				AnsiBold+AnsiCyan,
				keyLabel,
				titleStr,
				AnsiReset,
				AnsiWhite,
				item.Summary,
				AnsiReset,
			)
		} else {
			fmt.Printf("%s%s%-30s%s %s%s%s\r\n",
				prefix,
				AnsiDim+keyLabel,
				titleStr,
				AnsiReset,
				AnsiDim,
				item.Summary,
				AnsiReset,
			)
		}
	}

	fmt.Print("\r\n")
	divLine := strings.Repeat("─", width)
	fmt.Printf("%s%s%s\r\n", AnsiDim, divLine, AnsiReset)

	// Contextual help preview for currently hovered item
	if currIdx >= 0 && currIdx < len(currMenu.Items) {
		selectedItem := currMenu.Items[currIdx]
		if selectedItem.Help.Command != "" {
			fmt.Printf(" %sCommand:%s  %s%s%s\r\n", AnsiDim, AnsiReset, AnsiGreen, selectedItem.Help.Command, AnsiReset)
		} else if selectedItem.Summary != "" {
			fmt.Printf(" %sSelected:%s %s\r\n", AnsiDim, AnsiReset, selectedItem.Summary)
		}
	}

	// Status / instruction footer
	fmt.Printf(" %sTip: Press %s[?]%s to view full help and options for the selected command%s\r\n\r\n", AnsiDim, AnsiBold+AnsiYellow, AnsiDim, AnsiReset)
	fmt.Printf(" %s[↑/↓]%s Navigate   %s[Enter]%s Select   %s[?]%s Help   %s[q/Esc]%s Back/Exit\r\n",
		AnsiBold, AnsiReset,
		AnsiBold, AnsiReset,
		AnsiBold+AnsiYellow, AnsiReset,
		AnsiBold, AnsiReset,
	)
}

// renderHelp draws the help screen modal for the selected menu item
func (m *MenuController) renderHelp(width int) {
	currMenu := m.currentMenu()
	currIdx := m.currentIndex()
	if currIdx < 0 || currIdx >= len(currMenu.Items) {
		m.inHelp = false
		m.renderMenu(width)
		return
	}

	item := currMenu.Items[currIdx]
	help := item.Help

	title := fmt.Sprintf("❓ HELP: %s", item.Title)
	if help.Title != "" {
		title = fmt.Sprintf("❓ HELP: %s", help.Title)
	}

	borderLine := strings.Repeat("═", width-2)
	divLine := strings.Repeat("─", width-2)

	fmt.Printf("%s%s╔%s╗%s\r\n", AnsiBold, AnsiYellow, borderLine, AnsiReset)
	fmt.Printf("%s%s║  %-*s║%s\r\n", AnsiBold, AnsiYellow, width-5, title, AnsiReset)
	fmt.Printf("%s%s╚%s╝%s\r\n\r\n", AnsiBold, AnsiYellow, borderLine, AnsiReset)

	// Description
	desc := help.Description
	if desc == "" {
		desc = item.Summary
	}
	fmt.Printf("%sDescription:%s\r\n", AnsiBold+AnsiYellow, AnsiReset)
	printWrapped("  ", desc, width)
	fmt.Print("\r\n")

	// CLI Command
	if help.Command != "" {
		fmt.Printf("%sCLI Syntax:%s\r\n", AnsiBold+AnsiYellow, AnsiReset)
		fmt.Printf("  %s%s%s\r\n\r\n", AnsiGreen, help.Command, AnsiReset)
	}

	// Options
	if len(help.Options) > 0 {
		fmt.Printf("%sAvailable Options & Flags:%s\r\n", AnsiBold+AnsiYellow, AnsiReset)
		for _, opt := range help.Options {
			fmt.Printf("  %s%-22s%s %s\r\n", AnsiCyan, opt.Flag, AnsiReset, opt.Description)
		}
		fmt.Print("\r\n")
	}

	// How to Use
	if help.HowToUse != "" {
		fmt.Printf("%sHow to Use:%s\r\n", AnsiBold+AnsiYellow, AnsiReset)
		lines := strings.Split(help.HowToUse, "\n")
		for _, l := range lines {
			fmt.Printf("  %s\r\n", l)
		}
		fmt.Print("\r\n")
	}

	// Examples
	if len(help.Examples) > 0 {
		fmt.Printf("%sExamples:%s\r\n", AnsiBold+AnsiYellow, AnsiReset)
		for _, ex := range help.Examples {
			fmt.Printf("  %s$ %s%s\r\n", AnsiDim, ex, AnsiReset)
		}
		fmt.Print("\r\n")
	}

	// Bottom bar
	fmt.Printf("%s%s%s\r\n", AnsiDim, divLine, AnsiReset)
	fmt.Printf(" %sPress %s[?]%s, %s[Esc]%s, or %s[Enter]%s to return to menu%s\r\n",
		AnsiBold,
		AnsiYellow, AnsiBold,
		AnsiYellow, AnsiBold,
		AnsiYellow, AnsiBold,
		AnsiReset,
	)
}

func printWrapped(prefix, text string, maxWidth int) {
	words := strings.Fields(text)
	if len(words) == 0 {
		return
	}

	curLine := prefix
	maxLineWidth := maxWidth - 2

	for _, w := range words {
		if len(curLine)+len(w)+1 > maxLineWidth {
			fmt.Printf("%s\r\n", curLine)
			curLine = prefix + w
		} else {
			if curLine == prefix {
				curLine += w
			} else {
				curLine += " " + w
			}
		}
	}
	if curLine != prefix {
		fmt.Printf("%s\r\n", curLine)
	}
}
