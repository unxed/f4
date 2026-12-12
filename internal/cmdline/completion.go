package cmdline

import (
	"github.com/unxed/vtinput"
	"github.com/unxed/vtui"
)

// CompletionMenu applies command-line shortcuts to the shared suggestion menu.
type CompletionMenu struct {
	*vtui.AutoCompleteMenu
}

func NewCompletionMenu(edit *vtui.Edit) *CompletionMenu {
	return &CompletionMenu{AutoCompleteMenu: vtui.NewAutoCompleteMenu(edit)}
}

func (menu *CompletionMenu) ProcessKey(event *vtinput.InputEvent) bool {
	if isCtrlY(event) {
		// The menu sits above the command line, so the line's own Ctrl+Y
		// never sees the key, and vtui's edit control has no Ctrl+Y to fall
		// back on. Far closes the list and clears the line in one press
		// (unxed/f4#2187).
		menu.Close()
		clearLine(menu.Edit)
		return true
	}
	return menu.AutoCompleteMenu.ProcessKey(event)
}

// AsCompletionMenu exposes the shared popup data for console overlay rendering.
func AsCompletionMenu(frame vtui.Frame) (*vtui.AutoCompleteMenu, bool) {
	switch menu := frame.(type) {
	case *CompletionMenu:
		return menu.AutoCompleteMenu, true
	case *vtui.AutoCompleteMenu:
		return menu, true
	default:
		return nil, false
	}
}
