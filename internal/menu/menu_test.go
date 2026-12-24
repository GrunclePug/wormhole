package menu

import (
	"testing"
)

func TestMenuNavigation(t *testing.T) {
	subMenu := &Menu{
		Title: "SubMenu",
		Items: []*MenuItem{
			{Title: "Sub Item 1"},
			{Title: "Sub Item 2"},
		},
	}

	rootMenu := &Menu{
		Title: "Main Menu",
		Items: []*MenuItem{
			{Title: "Item 1"},
			{Title: "Item 2", SubMenu: subMenu},
			{Title: "Item 3"},
		},
	}

	m := NewMenuController(rootMenu)
	if m.currentIndex() != 0 {
		t.Fatalf("expected initial index 0, got %d", m.currentIndex())
	}

	// Move down
	m.moveDown()
	if m.currentIndex() != 1 {
		t.Fatalf("expected index 1, got %d", m.currentIndex())
	}

	// Move down again
	m.moveDown()
	if m.currentIndex() != 2 {
		t.Fatalf("expected index 2, got %d", m.currentIndex())
	}

	// Move down at boundary - should stay at 2
	m.moveDown()
	if m.currentIndex() != 2 {
		t.Fatalf("expected index 2 at boundary, got %d", m.currentIndex())
	}

	// Move up
	m.moveUp()
	if m.currentIndex() != 1 {
		t.Fatalf("expected index 1, got %d", m.currentIndex())
	}

	// Select Item 2 (opens subMenu)
	if err := m.selectCurrent(); err != nil {
		t.Fatalf("failed to select submenu: %v", err)
	}

	if len(m.stack) != 2 {
		t.Fatalf("expected stack depth 2, got %d", len(m.stack))
	}
	if m.currentMenu().Title != "SubMenu" {
		t.Fatalf("expected active menu 'SubMenu', got %s", m.currentMenu().Title)
	}
	if m.currentIndex() != 0 {
		t.Fatalf("expected index 0 in submenu, got %d", m.currentIndex())
	}

	// Go back
	if exited := m.goBack(); exited {
		t.Fatal("expected goBack not to exit at depth 2")
	}

	if len(m.stack) != 1 {
		t.Fatalf("expected stack depth 1 after goBack, got %d", len(m.stack))
	}
	if m.currentMenu().Title != "Main Menu" {
		t.Fatalf("expected active menu 'Main Menu', got %s", m.currentMenu().Title)
	}

	// Go back at root
	if exited := m.goBack(); !exited {
		t.Fatal("expected goBack to exit at root menu")
	}
}

func TestTextWrapping(t *testing.T) {
	printWrapped("  ", "This is a simple test sentence that wraps nicely across lines.", 30)
}
