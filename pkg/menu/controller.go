package menu

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"golang.org/x/term"
)

// ANSI Color and Styling constants
const (
	AnsiReset     = "\x1b[0m"
	AnsiBold      = "\x1b[1m"
	AnsiDim       = "\x1b[2m"
	AnsiUnderline = "\x1b[4m"
	AnsiReverse   = "\x1b[7m"

	AnsiRed     = "\x1b[31m"
	AnsiGreen   = "\x1b[32m"
	AnsiYellow  = "\x1b[33m"
	AnsiBlue    = "\x1b[34m"
	AnsiMagenta = "\x1b[35m"
	AnsiCyan    = "\x1b[36m"
	AnsiWhite   = "\x1b[37m"

	AnsiBgBlue = "\x1b[44m"
	AnsiBgCyan = "\x1b[46m"

	AnsiClearScreen = "\x1b[2J\x1b[H"
	AnsiHideCursor  = "\x1b[?25l"
	AnsiShowCursor  = "\x1b[?25h"
)

// MenuController handles terminal state, navigation, rendering, and action execution
type MenuController struct {
	rootMenu    *Menu
	stack       []*Menu
	indices     []int
	inHelp      bool
	terminalFd  int
	rawState    *term.State
	isRawActive bool
	isDone      bool
	ctx         context.Context
	cancel      context.CancelFunc
}

// NewMenuController creates a new menu controller with the specified root menu
func NewMenuController(root *Menu) *MenuController {
	return &MenuController{
		rootMenu:   root,
		stack:      []*Menu{root},
		indices:    []int{0},
		terminalFd: int(os.Stdin.Fd()),
	}
}

// Run starts the interactive menu event loop
func (m *MenuController) Run(ctx context.Context) error {
	if !term.IsTerminal(m.terminalFd) {
		return errors.New("wormhole menu requires an interactive terminal (TTY)")
	}

	m.ctx, m.cancel = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer m.cancel()

	// Enter raw mode
	if err := m.enterRawMode(); err != nil {
		return fmt.Errorf("failed to enter raw terminal mode: %w", err)
	}
	defer m.restoreTerminal()

	// Initial render
	m.render()

	buf := make([]byte, 16)
	for {
		select {
		case <-m.ctx.Done():
			return m.ctx.Err()
		default:
		}

		n, err := os.Stdin.Read(buf)
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}

		// Handle help screen dismissals
		if m.inHelp {
			if n > 0 {
				key := buf[0]
				// Escape, '?', Enter, Space, 'q', 'h' closes help
				if key == '?' || key == 27 || key == '\r' || key == '\n' || key == ' ' || key == 'q' || key == 'h' {
					m.inHelp = false
					m.render()
				}
			}
			continue
		}

		// Handle key combinations
		if n == 1 {
			b := buf[0]
			switch b {
			case 3: // Ctrl+C
				return errors.New("interrupted")
			case '?':
				m.inHelp = true
				m.render()
			case 'k': // Vim Up
				m.moveUp()
			case 'j': // Vim Down
				m.moveDown()
			case '\r', '\n', ' ': // Select
				if err := m.selectCurrent(); err != nil {
					return err
				}
				if m.isDone {
					return nil
				}
			case 'q', 27: // Back or quit
				if m.goBack() {
					return nil // exited top-level
				}
			default:
				// Quick jump by digit (1..9)
				if b >= '1' && b <= '9' {
					idx := int(b - '1')
					currMenu := m.currentMenu()
					if idx < len(currMenu.Items) {
						m.indices[len(m.indices)-1] = idx
						m.render()
					}
				}
			}
		} else if n >= 3 && buf[0] == 27 && buf[1] == 91 {
			switch buf[2] {
			case 'A': // UP arrow
				m.moveUp()
			case 'B': // DOWN arrow
				m.moveDown()
			case 'C': // RIGHT arrow -> select
				if err := m.selectCurrent(); err != nil {
					return err
				}
			case 'D': // LEFT arrow -> go back
				if m.goBack() {
					return nil
				}
			}
		}
	}
}

func (m *MenuController) moveUp() {
	currIdx := m.currentIndex()
	if currIdx > 0 {
		m.indices[len(m.indices)-1]--
		m.render()
	}
}

func (m *MenuController) moveDown() {
	currIdx := m.currentIndex()
	currMenu := m.currentMenu()
	if currIdx < len(currMenu.Items)-1 {
		m.indices[len(m.indices)-1]++
		m.render()
	}
}

func (m *MenuController) currentMenu() *Menu {
	return m.stack[len(m.stack)-1]
}

func (m *MenuController) currentIndex() int {
	return m.indices[len(m.indices)-1]
}

func (m *MenuController) goBack() bool {
	if len(m.stack) > 1 {
		m.stack = m.stack[:len(m.stack)-1]
		m.indices = m.indices[:len(m.indices)-1]
		m.render()
		return false
	}
	return true // at root menu: signal exit
}

func (m *MenuController) selectCurrent() error {
	currMenu := m.currentMenu()
	currIdx := m.currentIndex()
	if currIdx < 0 || currIdx >= len(currMenu.Items) {
		return nil
	}

	item := currMenu.Items[currIdx]

	// If it navigates to a submenu
	if item.SubMenu != nil {
		m.stack = append(m.stack, item.SubMenu)
		m.indices = append(m.indices, 0)
		m.render()
		return nil
	}

	// If it's a back action
	if item.Title == "← Back" || item.Key == "back" {
		m.goBack()
		return nil
	}

	// If it's a quit action
	if item.Key == "q" || strings.HasPrefix(item.Title, "Quit") {
		m.Quit()
		return nil
	}

	// If it executes an action
	if item.Action != nil {
		err := item.Action(m.ctx, m)
		if err != nil && !errors.Is(err, context.Canceled) {
			m.ShowError(err)
		}
		if m.isDone {
			return nil
		}
		m.render()
		return nil
	}

	return nil
}

// Quit requests termination of the menu controller
func (m *MenuController) Quit() {
	m.isDone = true
}

func (m *MenuController) enterRawMode() error {
	if m.isRawActive {
		return nil
	}
	state, err := term.MakeRaw(m.terminalFd)
	if err != nil {
		return err
	}
	m.rawState = state
	m.isRawActive = true
	fmt.Print(AnsiHideCursor)
	return nil
}

func (m *MenuController) restoreTerminal() {
	if m.isRawActive && m.rawState != nil {
		fmt.Print(AnsiShowCursor)
		_ = term.Restore(m.terminalFd, m.rawState)
		m.isRawActive = false
	}
}

// PauseAndRun temporarily restores terminal to cooked mode, executes fn, then re-enters raw mode
func (m *MenuController) PauseAndRun(fn func() error) error {
	m.restoreTerminal()
	fmt.Print(AnsiShowCursor)
	fmt.Print("\r\n")

	err := fn()

	// Wait for user to acknowledge before clearing screen
	fmt.Print("\r\n" + AnsiDim + "─────────────────────────────────────────────────────────────" + AnsiReset + "\r\n")
	fmt.Print(AnsiBold + "Press any key to return to menu..." + AnsiReset + " ")
	_ = m.enterRawMode()
	buf := make([]byte, 16)
	_, _ = os.Stdin.Read(buf)

	return err
}

// PromptFields temporarily switches out of raw mode to collect user inputs cleanly
func (m *MenuController) PromptFields(header string, fields []FieldConfig) (map[string]string, error) {
	m.restoreTerminal()
	fmt.Print(AnsiShowCursor)

	fmt.Print(AnsiClearScreen)
	fmt.Printf("%s%s╔════════════════════════════════════════════════════════════════════════════╗%s\r\n", AnsiBold, AnsiCyan, AnsiReset)
	fmt.Printf("%s%s║  %s%-74s%s%s║%s\r\n", AnsiBold, AnsiCyan, AnsiWhite, header, AnsiReset, AnsiBold+AnsiCyan, AnsiReset)
	fmt.Printf("%s%s╚════════════════════════════════════════════════════════════════════════════╝%s\r\n\r\n", AnsiBold, AnsiCyan, AnsiReset)
	fmt.Print(AnsiDim + "Press [Ctrl+C] to abort. Hit [Enter] to accept [defaults].\r\n\r\n" + AnsiReset)

	reader := bufio.NewReader(os.Stdin)
	results := make(map[string]string)

	for i, f := range fields {
		for {
			fmt.Printf("%s[%d/%d] %s%s%s", AnsiBold, i+1, len(fields), f.Prompt, AnsiReset, "\r\n")
			if f.Description != "" {
				fmt.Printf("    %s%s%s\r\n", AnsiDim, f.Description, AnsiReset)
			}

			if f.IsBool {
				defaultPrompt := "[y/N]"
				if strings.ToLower(f.DefaultValue) == "y" || strings.ToLower(f.DefaultValue) == "true" {
					defaultPrompt = "[Y/n]"
				}
				fmt.Printf("    %s%s: %s", AnsiYellow, defaultPrompt, AnsiReset)
			} else if f.DefaultValue != "" {
				fmt.Printf("    %s[Default: %s]%s: ", AnsiYellow, f.DefaultValue, AnsiReset)
			} else {
				fmt.Print("    > ")
			}

			line, err := reader.ReadString('\n')
			if err != nil {
				_ = m.enterRawMode()
				return nil, err
			}
			val := strings.TrimSpace(line)
			if val == "" {
				val = f.DefaultValue
			}

			if f.IsBool {
				lower := strings.ToLower(val)
				if lower == "y" || lower == "yes" || lower == "true" {
					results[f.Prompt] = "true"
					break
				} else {
					results[f.Prompt] = "false"
					break
				}
			}

			if f.Required && val == "" {
				fmt.Printf("    %sError: This field cannot be empty. Please enter a value.%s\r\n\r\n", AnsiRed, AnsiReset)
				continue
			}

			results[f.Prompt] = val
			fmt.Print("\r\n")
			break
		}
	}

	_ = m.enterRawMode()
	return results, nil
}

// ShowError displays an error message modal in raw mode
func (m *MenuController) ShowError(err error) {
	fmt.Print(AnsiClearScreen)
	fmt.Printf("%s%s╔════════════════════════════════════════════════════════════════════════════╗%s\r\n", AnsiBold, AnsiRed, AnsiReset)
	fmt.Printf("%s%s║  ERROR: %-67s║%s\r\n", AnsiBold, AnsiRed, err.Error(), AnsiReset)
	fmt.Printf("%s%s╚════════════════════════════════════════════════════════════════════════════╝%s\r\n\r\n", AnsiBold, AnsiRed, AnsiReset)
	fmt.Print("Press any key to return to menu...")
	buf := make([]byte, 16)
	_, _ = os.Stdin.Read(buf)
}

// render renders the active menu or help view
func (m *MenuController) render() {
	termWidth, _ := m.terminalSize()
	if termWidth < 70 {
		termWidth = 78
	} else if termWidth > 90 {
		termWidth = 90
	}

	fmt.Print(AnsiClearScreen)

	if m.inHelp {
		m.renderHelp(termWidth)
		return
	}

	m.renderMenu(termWidth)
}

func (m *MenuController) terminalSize() (int, int) {
	w, h, err := term.GetSize(m.terminalFd)
	if err != nil || w <= 0 {
		return 80, 24
	}
	return w, h
}
