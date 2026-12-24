package menu

import "context"

// HelpDoc defines rich documentation displayed when pressing '?'
type HelpDoc struct {
	Title       string
	Description string
	Command     string
	Options     []OptionDoc
	HowToUse    string
	Examples    []string
}

// OptionDoc describes a specific flag or configurable option
type OptionDoc struct {
	Flag        string
	Description string
}

// MenuItem represents an entry in a menu
type MenuItem struct {
	Key     string     // Shortcut key, e.g. "1", "2"
	Title   string     // Short title, e.g. "Send File"
	Summary string     // Brief one-line summary
	Help    HelpDoc    // Documentation shown when '?' is pressed
	SubMenu *Menu      // Nested submenu (if any)
	Action  MenuAction // Action function executed when selected (if any)
}

// MenuAction is a function called when a menu item is executed
type MenuAction func(ctx context.Context, m *MenuController) error

// Menu represents a level of menu options
type Menu struct {
	Title       string
	Description string
	Items       []*MenuItem
}

// FieldConfig defines an input parameter requested from the user
type FieldConfig struct {
	Prompt       string // Prompt label displayed to user
	Description  string // Brief explanation of parameter
	DefaultValue string // Default value if user presses Enter
	Required     bool   // Whether input cannot be empty
	IsBool       bool   // True if y/n boolean choice
}
