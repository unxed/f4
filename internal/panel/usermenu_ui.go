package panel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/unxed/f4/internal/config"
	"github.com/unxed/f4/internal/dialog"
	"github.com/unxed/f4/internal/editor"
	"github.com/unxed/f4/internal/history"
	"github.com/unxed/f4/internal/i18n"
	"github.com/unxed/f4/internal/piecetable"
	"github.com/unxed/f4/vfs"
	"github.com/unxed/vtinput"
	"github.com/unxed/vtui"
)

// User menu UI: F2 opens a vertical menu loaded from FarMenu.ini in the
// current directory (walking up to the root), or from FarMenu.ini next
// to the executable, or from ~/.config/f4/settings/main_menu.ini.
// Shift+F2 cycles the source as far2l does.

// MenuMode picks where the menu items come from.
type MenuMode int

const (
	MenuModeLocal MenuMode = iota // FarMenu.ini in cwd or any parent
	MenuModeFar                   // FarMenu.ini next to the f4 binary
	MenuModeMain                  // main_menu.ini in user config
)

const FarMenuFileName = "FarMenu.ini"

// submenuMarker is the right-aligned glyph that flags an item as opening
// a nested submenu, matching far2l's choice (vmenu.cpp:1980).
const submenuMarker = "►" // ►

// userMenuBottomHint is the keybinding cheat-sheet drawn on the bottom
// border of every user-menu level. Far Manager has had a hint like this
// since the original Roshal release (usermenu.cpp:535 sets it via
// SetBottomTitle); listing only the chords f4 actually responds to.
const userMenuBottomHint = " Del Ins Ctrl+F4 Ctrl+Up/Down "

// userMenuFrame wraps a vtui.VMenu so the user menu can draw a hotkey
// hint on its bottom border without extending vtui itself (the library
// ships as a submodule and would be its own PR). All Frame interface
// methods are promoted from the embedded VMenu; we only override Show
// to paint the hint over the bottom border line.
type UserMenuFrame struct {
	*vtui.VMenu
	bottomHint string
}

func (u *UserMenuFrame) Show(scr *vtui.ScreenBuf) {
	u.VMenu.Show(scr)
	if u.bottomHint == "" {
		return
	}
	x1, _, x2, y2 := u.GetPosition()
	vtui.NewPainter(scr).DrawTitle(x1, y2, x2, u.bottomHint, vtui.Palette[vtui.ColMenuTitle])
}

// MainMenuFilePath returns the user-config location for the persistent
// main menu. The filename matches far2l so the same file can be shared
// between ~/.config/far2l/settings/user_menu.ini and the f4 directory
// without renaming.
func MainMenuFilePath() string {
	// In portable mode (UseSystemProfiles=0) write under <exeDir>/Profile;
	// otherwise use the system %AppData%/f4/settings path as before, matching
	// the other config INIs that resolve through config.GetF4ConfigDir.
	return filepath.Join(config.GetF4ConfigDir(), "settings", "user_menu.ini")
}

// FindLocalFarMenu walks startDir upward looking for FarMenu.ini. It goes
// through a bare OSVFS's own Stat rather than a raw os.Stat, so a directory
// that needs the sudo helper to even be looked at is still resolved through
// the same elevation fallback #1261 already gave OSVFS.Stat/Open, instead of
// the caller silently treating a permission refusal as "nothing here" (or,
// worse, a later Open on the same path surfacing that refusal as a bare
// "permission denied" once it stops being silent -- f4#1255). A plain
// os.Getwd()-derived or near-binary startDir never needs elevation, so this
// costs those callers nothing beyond the one extra permission check.
func FindLocalFarMenu(startDir string) (path string, found bool) {
	return FindLocalFarMenuVFS(context.Background(), farMenuLookupVFS, startDir)
}

// farMenuLookupVFS is a bare, pathless OSVFS: Stat and Open take an already
// absolute path and never consult v's own current directory, so one shared,
// stateless instance is fine for every FindLocalFarMenu/LoadFarMenuFile
// caller that has no panel VFS of its own to pass to the *VFS variant below.
var farMenuLookupVFS = vfs.NewOSVFS("")

// FindLocalFarMenuVFS is FindLocalFarMenu resolved through v.Stat instead of
// a raw os.Stat, for a caller that has the panel's own VFS on hand (the
// MenuModeLocal lookup does, since the folder that needs sudo is exactly the
// one the active panel is sitting in).
func FindLocalFarMenuVFS(ctx context.Context, v vfs.VFS, startDir string) (path string, found bool) {
	dir := startDir
	for {
		candidate := filepath.Join(dir, FarMenuFileName)
		if item, err := v.Stat(ctx, candidate); err == nil && !item.IsDir {
			return candidate, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// findFarMenuNearBinary looks for FarMenu.ini next to the running executable.
func findFarMenuNearBinary() (path string, found bool) {
	exe, err := os.Executable()
	if err != nil {
		return "", false
	}
	candidate := filepath.Join(filepath.Dir(exe), FarMenuFileName)
	if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
		return candidate, true
	}
	return "", false
}

// LoadFarMenuFile reads a FarMenu.ini (text format) into a slice. See
// FindLocalFarMenu for why this goes through a bare OSVFS's Open rather than
// a raw os.Open (f4#1255).
func LoadFarMenuFile(path string) ([]UserMenuItem, error) {
	return LoadFarMenuFileVFS(context.Background(), farMenuLookupVFS, path)
}

// LoadFarMenuFileVFS is LoadFarMenuFile resolved through v.Open instead of a
// raw os.Open, for a caller that has the panel's own VFS on hand.
func LoadFarMenuFileVFS(ctx context.Context, v vfs.VFS, path string) ([]UserMenuItem, error) {
	f, err := v.Open(ctx, path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return ParseFarMenu(contextReader{ctx: ctx, reader: f})
}

// saveFarMenuFile writes a FarMenu.ini text-format file atomically.
func saveFarMenuFile(path string, items []UserMenuItem) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	var buf bytes.Buffer
	if err := WriteFarMenu(&buf, items); err != nil {
		return err
	}
	return config.WriteUserFileAtomically(path, buf.Bytes(), 0o600)
}

// loadRootForMode reads the current root menu from disk based on the
// source mode and path. Missing files are not an error — they yield an
// empty slice so a fresh menu can be authored.
func loadRootForMode(mode MenuMode, path string) []UserMenuItem {
	switch mode {
	case MenuModeMain:
		items, _ := LoadMainMenu(path)
		return items
	default:
		items, err := LoadFarMenuFile(path)
		if err != nil {
			return nil
		}
		return items
	}
}

// SaveRootForMode writes items back to the source file using whichever
// on-disk format that source uses (flat INI for the main menu, FarMenu.ini
// text for the per-directory and near-binary files).
func SaveRootForMode(mode MenuMode, path string, items []UserMenuItem) error {
	if err := backupMenuFile(path); err != nil {
		return err
	}
	switch mode {
	case MenuModeMain:
		return SaveMainMenu(path, items)
	default:
		return saveFarMenuFile(path, items)
	}
}

// SaveRootForModeVFS is the VFS-aware counterpart used by Settings Center
// when the local menu lives in a directory that needs sudo. Create carries
// the same elevation fallback as the rest of the local file operations.
func SaveRootForModeVFS(ctx context.Context, fs vfs.VFS, mode MenuMode, path string, items []UserMenuItem) error {
	if mode == MenuModeMain || fs == nil {
		return SaveRootForMode(mode, path, items)
	}
	var buf bytes.Buffer
	if err := WriteFarMenu(&buf, items); err != nil {
		return err
	}
	if err := backupMenuFileVFS(ctx, fs, path); err != nil {
		return err
	}
	f, err := fs.Create(ctx, path)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, &buf); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// menuBackupSuffix names the copy a menu file is kept as before f4 writes
// over it: one version back, next to the file, so a change made from the
// menu can be undone by hand (f4#2036).
const menuBackupSuffix = ".bak"

// backupMenuFile copies the menu file about to be replaced to its backup.
// A file that does not exist yet has nothing to keep.
func backupMenuFile(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return config.WriteUserFileAtomically(path+menuBackupSuffix, data, 0o600)
}

// backupMenuFileVFS is backupMenuFile through fs, for a menu file that
// needs elevation to be written.
func backupMenuFileVFS(ctx context.Context, fs vfs.VFS, path string) error {
	if _, err := fs.Stat(ctx, path); err != nil {
		return nil
	}
	r, err := fs.Open(ctx, path)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(contextReader{ctx: ctx, reader: r})
	_ = r.Close()
	if err != nil {
		return err
	}
	w, err := fs.Create(ctx, path+menuBackupSuffix)
	if err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return err
	}
	return w.Close()
}

// defaultSavePath returns the path Ctrl+F4 should open in the editor
// for a given mode when no menu file exists yet, so the user can
// author one from scratch and save it where the loader will find it.
func defaultSavePath(pf *PanelsFrame, mode MenuMode) string {
	switch mode {
	case MenuModeLocal:
		if fsp, ok := pf.Panels[pf.ActiveIdx].(*FileSystemPanel); ok && fsp != nil && fsp.Vfs != nil {
			return filepath.Join(fsp.Vfs.GetPath(), FarMenuFileName)
		}
		return ""
	case MenuModeFar:
		if exe, err := os.Executable(); err == nil {
			return filepath.Join(filepath.Dir(exe), FarMenuFileName)
		}
		return ""
	case MenuModeMain:
		return MainMenuFilePath()
	}
	return ""
}

// LoadMenuForMode returns (items, title, sourcePath, ok). ok=false means
// this mode has no data — caller may want to try the next mode.
func LoadMenuForMode(pf *PanelsFrame, mode MenuMode) (items []UserMenuItem, title, source string, ok bool) {
	switch mode {
	case MenuModeLocal:
		fsp, _ := pf.Panels[pf.ActiveIdx].(*FileSystemPanel)
		if fsp == nil {
			return nil, i18n.Msg("UserMenu.LocalMenuTitle"), "", false
		}
		// Go through the panel's own VFS (not the bare one FindLocalFarMenu
		// otherwise defaults to): it is the VFS that may need sudo to look
		// at this exact directory (f4#1255).
		path, found := FindLocalFarMenuVFS(context.Background(), fsp.Vfs, fsp.Vfs.GetPath())
		if !found {
			return nil, i18n.Msg("UserMenu.LocalMenuTitle"), "", false
		}
		loaded, err := LoadFarMenuFileVFS(context.Background(), fsp.Vfs, path)
		if err != nil {
			return nil, i18n.Msg("UserMenu.LocalMenuTitle"), path, false
		}
		return loaded, i18n.Msg("UserMenu.LocalMenuTitle"), path, true
	case MenuModeFar:
		path, found := findFarMenuNearBinary()
		if !found {
			return nil, fmt.Sprintf("%s (%s)", i18n.Msg("UserMenu.MainMenuTitle"), i18n.Msg("UserMenu.MainMenuFAR")), "", false
		}
		loaded, err := LoadFarMenuFile(path)
		if err != nil {
			return nil, fmt.Sprintf("%s (%s)", i18n.Msg("UserMenu.MainMenuTitle"), i18n.Msg("UserMenu.MainMenuFAR")), path, false
		}
		return loaded, fmt.Sprintf("%s (%s)", i18n.Msg("UserMenu.MainMenuTitle"), i18n.Msg("UserMenu.MainMenuFAR")), path, true
	case MenuModeMain:
		path := MainMenuFilePath()
		loaded, err := LoadMainMenu(path)
		if err != nil {
			return nil, i18n.Msg("UserMenu.MainMenuTitle"), path, false
		}
		return loaded, i18n.Msg("UserMenu.MainMenuTitle"), path, len(loaded) > 0
	}
	return nil, "", "", false
}

// resolveMenuStart finds the first non-empty mode at or after initial,
// returning items/title/source and the mode actually used.
func resolveMenuStart(pf *PanelsFrame, initial MenuMode) (items []UserMenuItem, title string, mode MenuMode, source string) {
	for offset := 0; offset < 3; offset++ {
		m := MenuMode((int(initial) + offset) % 3)
		if loaded, t, src, ok := LoadMenuForMode(pf, m); ok {
			return loaded, t, m, src
		}
	}
	// Nothing found anywhere — fall back to main with an empty list so
	// the user still sees the menu chrome and can press Shift+F2 / Esc.
	_, t, _, _ := LoadMenuForMode(pf, MenuModeMain)
	return nil, t, MenuModeMain, defaultSavePath(pf, MenuModeMain)
}

// userMenuState owns the full menu tree as loaded from disk plus the
// path from the root to the level currently on screen. In-place edits
// (Del, Ctrl+up/down) walk the same tree to find the slice to mutate,
// save the root, and re-render at the same path. far2l shows only one
// menu at a time: ProcessSingleMenu recreates the parent VMenu with
// the saved MenuPos on EC_CLOSE_LEVEL (usermenu.cpp:738-744). We do
// the same — `selStack` is one entry per ancestor.
type userMenuState struct {
	Pf         *PanelsFrame
	mode       MenuMode
	SourcePath string // file Ctrl+F4 opens and edits save back to
	rootTitle  string // base title; submenu titles append " -> child"
	rootItems  []UserMenuItem
	path       []int // indices from root to the current level
	selStack   []int // saved cursor position at each ancestor level
}

// ShowUserMenu is the entry point. It loads the user menu starting from
// the local (cwd-relative) mode and pushes a modal VMenu.
func ShowUserMenu(pf *PanelsFrame) {
	items, title, mode, source := resolveMenuStart(pf, MenuModeLocal)
	if source == "" {
		source = defaultSavePath(pf, mode)
	}
	s := &userMenuState{
		Pf:         pf,
		mode:       mode,
		SourcePath: source,
		rootTitle:  title,
		rootItems:  items,
	}
	s.openCurrent(0)
}

// currentItems returns the items slice at the level the user is viewing.
func (s *userMenuState) currentItems() []UserMenuItem {
	items := s.rootItems
	for _, idx := range s.path {
		if idx < 0 || idx >= len(items) || !items[idx].IsSubmenu() {
			return nil
		}
		items = items[idx].Submenu
	}
	return items
}

// currentTitle builds the title with " -> " breadcrumbs for each
// submenu the user descended through.
func (s *userMenuState) currentTitle() string {
	items := s.rootItems
	t := s.rootTitle
	for _, idx := range s.path {
		if idx < 0 || idx >= len(items) {
			return t
		}
		t = t + " -> " + stripAmpersand(items[idx].Label)
		items = items[idx].Submenu
	}
	return t
}

// replaceCurrentItems swaps the slice at the current path. Needed when
// a mutation (delete, insert) changes the slice length.
func (s *userMenuState) replaceCurrentItems(newItems []UserMenuItem) {
	if len(s.path) == 0 {
		s.rootItems = newItems
		return
	}
	items := s.rootItems
	for i := 0; i < len(s.path)-1; i++ {
		items = items[s.path[i]].Submenu
	}
	items[s.path[len(s.path)-1]].Submenu = newItems
}

// openCurrent pushes the menu for the current path with the given cursor.
func (s *userMenuState) openCurrent(selected int) {
	s.pushLevel(s.currentItems(), s.currentTitle(), selected)
}

// saveRoot persists rootItems to the source file in its native format.
// Errors are surfaced as a modal message so the user knows.
func (s *userMenuState) saveRoot() bool {
	if s.SourcePath == "" {
		return false
	}
	if err := SaveRootForMode(s.mode, s.SourcePath, s.rootItems); err != nil {
		vtui.ShowMessage(" User menu ",
			fmt.Sprintf("Failed to save menu:\n%v", err),
			[]string{"&Ok"})
		return false
	}
	return true
}

// shownItems is items with their labels as the menu shows them: the
// metasymbols expanded for the panels as they are now. Editing and running
// keep working on items, so a label is saved as it was written.
func (s *userMenuState) shownItems(items []UserMenuItem) []UserMenuItem {
	if s.Pf == nil {
		return items
	}
	ctx := &SubstContext{Active: snapshotPanel(s.Pf, s.Pf.ActiveIdx), Passive: snapshotPanel(s.Pf, 1-s.Pf.ActiveIdx)}
	shown := append([]UserMenuItem(nil), items...)
	for i := range shown {
		if !shown[i].IsSeparator() {
			shown[i].Label = SubstMenuLabel(shown[i].Label, ctx)
		}
	}
	return shown
}

func (s *userMenuState) pushLevel(items []UserMenuItem, title string, initialSelect int) {
	menu := vtui.NewVMenu(" " + title + " ")
	history.MarkUserMenu(menu)

	// Map F1..F24 hotkeys to item indices for fast lookup in OnKeyDown.
	// vtui already handles single-char (&-prefixed) hotkeys natively.
	fnKeyTarget := map[uint32]int{}

	shown := s.shownItems(items)
	hasSubmenus := false
	for i, it := range shown {
		if it.IsSeparator() {
			// Carry UserData so Del / Ctrl+up/down can find the items
			// index from the UI index uniformly across all entries.
			menu.AddItem(vtui.MenuItem{Separator: true, UserData: i})
			continue
		}
		if fn := parseFunctionKey(it.HotKey); fn > 0 {
			fnKeyTarget[fn] = i
		}
		mi := vtui.MenuItem{
			Text:     formatMenuItemText(it),
			UserData: i,
		}
		if it.IsSubmenu() {
			// far2l uses U+25BA as the submenu marker (vmenu.cpp:1980);
			// the right-aligned Shortcut slot is the closest analogue.
			mi.Shortcut = submenuMarker
			hasSubmenus = true
		}
		menu.AddItem(mi)
	}

	w, h := menuSize(s.Pf, menu.GetItemCount(), shown, hasSubmenus)
	x := (s.Pf.LastW - w) / 2
	y := (s.Pf.LastH - h) / 2
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	menu.SetPosition(x, y, x+w-1, y+h-1)
	if initialSelect > 0 && initialSelect < menu.GetItemCount() {
		menu.SetSelectPos(initialSelect)
	}

	menu.OnKeyDown = func(e *vtinput.InputEvent) bool {
		if !e.KeyDown {
			return false
		}
		shift := e.ControlKeyState&vtinput.ShiftPressed != 0
		ctrl := e.ControlKeyState&(vtinput.LeftCtrlPressed|vtinput.RightCtrlPressed) != 0
		alt := e.ControlKeyState&(vtinput.LeftAltPressed|vtinput.RightAltPressed) != 0

		// Shift+F2 cycles the menu source mode. Drop the path so the
		// fresh root doesn't try to "return" to the previous mode's chain.
		if e.VirtualKeyCode == vtinput.VK_F2 && shift && !ctrl && !alt {
			s.path = nil
			s.selStack = nil
			menu.Close()
			next := MenuMode((int(s.mode) + 1) % 3)
			vtui.FrameManager.PostTask(func() {
				newItems, newTitle, newMode, newSrc := resolveMenuStart(s.Pf, next)
				s.mode = newMode
				if newSrc == "" {
					newSrc = defaultSavePath(s.Pf, newMode)
				}
				s.SourcePath = newSrc
				s.rootTitle = newTitle
				s.rootItems = newItems
				s.openCurrent(0)
			})
			return true
		}
		openInExternalEditor := func() {
			sourcePath := s.SourcePath
			if sourcePath == "" {
				sourcePath = defaultSavePath(s.Pf, s.mode)
			}
			if sourcePath == "" {
				return
			}
			pf := s.Pf
			mode := s.mode
			s.path = nil
			s.selStack = nil
			menu.Close()
			vtui.FrameManager.PostTask(func() {
				editCurrentMenuInExternalEditor(pf, mode, sourcePath)
			})
		}

		// F4 on a menu item: edit in-place using dialogs.
		if e.VirtualKeyCode == vtinput.VK_F4 && !ctrl && !shift && !alt {
			pos := menu.SelectPos
			if pos >= 0 && pos < len(menu.Items) {
				if idx, ok := menu.Items[pos].UserData.(int); ok && idx >= 0 && idx < len(items) {
					it := items[idx]
					menu.Close()
					vtui.FrameManager.PostTask(func() {
						showEditItemDialog(s, menu, items, idx, false, it.IsSubmenu())
					})
					return true
				}
			}
			return true
		}
		// Ctrl+F4 edits the menu via a temp file in the text editor.
		if e.VirtualKeyCode == vtinput.VK_F4 && ctrl && !shift && !alt {
			openInExternalEditor()
			return true
		}
		// Insert or Ctrl+N: show dialog to add a command or submenu.
		if (e.VirtualKeyCode == vtinput.VK_INSERT || (e.VirtualKeyCode == vtinput.VK_N && ctrl)) && !shift && !alt {
			pos := menu.SelectPos
			insertIdx := 0
			if pos >= 0 && pos < len(menu.Items) {
				if idx, ok := menu.Items[pos].UserData.(int); ok {
					insertIdx = idx
				}
			}
			dlg := vtui.ShowMessage(" User menu ", "Add to menu:", []string{"&Command", "&Submenu", "Cancel"})
			dlg.OnResult = func(code int) {
				switch code {
				case 0: // Command
					showEditItemDialog(s, menu, items, insertIdx, true, false)
				case 1: // Submenu
					showEditItemDialog(s, menu, items, insertIdx, true, true)
				}
			}
			return true
		}
		// Del: confirm and remove the item under the cursor.
		if e.VirtualKeyCode == vtinput.VK_DELETE && !ctrl && !shift && !alt {
			s.deleteAt(menu, items)
			return true
		}
		// Ctrl+Up / Ctrl+Down: move the current item up/down within
		// this level, no wrap (matches usermenu.cpp:603-617).
		if e.VirtualKeyCode == vtinput.VK_UP && ctrl && !shift && !alt {
			s.swapWithNeighbor(menu, items, -1)
			return true
		}
		if e.VirtualKeyCode == vtinput.VK_DOWN && ctrl && !shift && !alt {
			s.swapWithNeighbor(menu, items, +1)
			return true
		}
		// Shift+F10 quits the entire menu chain (usermenu.cpp:685).
		if e.VirtualKeyCode == vtinput.VK_F10 && shift && !ctrl && !alt {
			s.path = nil
			s.selStack = nil
			menu.Close()
			return true
		}
		// Esc and F10: back one level, or close at the root.
		if !shift && !ctrl && !alt &&
			(e.VirtualKeyCode == vtinput.VK_ESCAPE || e.VirtualKeyCode == vtinput.VK_F10) {
			s.goBack(menu)
			return true
		}
		// F1..F12: jump to the item whose HotKey is "F<n>" and activate it.
		// Any F-key not bound to a menu item is swallowed so it doesn't
		// fall through to the panel-level handler underneath (F3=View,
		// F5=Copy, etc. would be very surprising while the menu is open).
		if !shift && !ctrl && !alt && e.VirtualKeyCode >= vtinput.VK_F1 && e.VirtualKeyCode <= vtinput.VK_F12 {
			fn := uint32(e.VirtualKeyCode-vtinput.VK_F1) + 1
			target, Mapped := fnKeyTarget[fn]
			if !Mapped {
				return true
			}
			uiIdx, ok := findMenuItemByUserData(menu, target)
			if !ok {
				return true
			}
			menu.SetSelectPos(uiIdx)
			if target >= 0 && target < len(items) && items[target].IsSubmenu() {
				s.enterSubmenu(menu, target)
				return true
			}
			// Leaf: simulate Enter so vtui's default OnAction fires.
			menu.ProcessKey(&vtinput.InputEvent{
				Type: vtinput.KeyEventType, KeyDown: true,
				VirtualKeyCode: vtinput.VK_RETURN,
			})
			return true
		}
		// Enter / Right on a submenu item: descend into the child.
		if !shift && !ctrl && !alt &&
			(e.VirtualKeyCode == vtinput.VK_RETURN || e.VirtualKeyCode == vtinput.VK_RIGHT) {
			pos := menu.SelectPos
			if pos >= 0 && pos < len(menu.Items) {
				if idx, ok := menu.Items[pos].UserData.(int); ok && idx >= 0 && idx < len(items) {
					if items[idx].IsSubmenu() {
						s.enterSubmenu(menu, idx)
						return true
					}
				}
			}
			// Right on a leaf is a no-op; Enter on a leaf falls through to
			// vtui's default RETURN handler so OnAction runs.
			if e.VirtualKeyCode == vtinput.VK_RIGHT {
				return true
			}
			return false
		}
		// Left arrow → back to the parent menu, no-op at the root.
		if !shift && !ctrl && !alt && e.VirtualKeyCode == vtinput.VK_LEFT {
			s.goBack(menu)
			return true
		}
		return false
	}

	menu.OnAction = func(uiIdx int) {
		if uiIdx < 0 || uiIdx >= len(menu.Items) {
			return
		}
		idx, ok := menu.Items[uiIdx].UserData.(int)
		if !ok || idx < 0 || idx >= len(items) {
			return
		}
		chosen := items[idx]
		if chosen.IsSubmenu() {
			// Submenus are handled by OnKeyDown for the keyboard paths.
			// We only land here on mouse click; do the same thing.
			s.enterSubmenu(menu, idx)
			return
		}
		// Leaf item: vtui will pop this menu on its own after we return.
		// Drop the path so we don't try to reopen a parent on the way
		// out, then dispatch the commands once the frame stack has settled.
		cmds := chosen.Commands
		s.path = nil
		s.selStack = nil
		vtui.FrameManager.PostTask(func() {
			executeMenuCommands(s.Pf, cmds)
		})
	}

	vtui.FrameManager.Push(&UserMenuFrame{VMenu: menu, bottomHint: userMenuBottomHint})
}

// enterSubmenu records the current cursor, descends into items[subIdx],
// and renders the child level.
func (s *userMenuState) enterSubmenu(current *vtui.VMenu, subIdx int) {
	s.selStack = append(s.selStack, current.SelectPos)
	s.path = append(s.path, subIdx)
	current.Close()
	vtui.FrameManager.PostTask(func() {
		s.openCurrent(0)
	})
}

// itemIndexAtUI returns the items[] index for the menu's UI row at pos,
// or -1 if pos is out of bounds or the UserData is missing.
func itemIndexAtUI(menu *vtui.VMenu, pos int) int {
	if pos < 0 || pos >= len(menu.Items) {
		return -1
	}
	idx, ok := menu.Items[pos].UserData.(int)
	if !ok {
		return -1
	}
	return idx
}

// deleteAt removes the item at the cursor with a confirmation dialog
// (none for separators — those are visual-only). On success the root
// is saved and the menu is rerendered with the cursor clamped.
func (s *userMenuState) deleteAt(current *vtui.VMenu, items []UserMenuItem) {
	idx := itemIndexAtUI(current, current.SelectPos)
	if idx < 0 || idx >= len(items) {
		return
	}
	chosen := items[idx]

	apply := func() {
		newItems := make([]UserMenuItem, 0, len(items)-1)
		newItems = append(newItems, items[:idx]...)
		newItems = append(newItems, items[idx+1:]...)
		s.replaceCurrentItems(newItems)
		if !s.saveRoot() {
			return
		}
		newPos := idx
		if newPos >= len(newItems) {
			newPos = len(newItems) - 1
		}
		if newPos < 0 {
			newPos = 0
		}
		current.Close()
		vtui.FrameManager.PostTask(func() {
			s.openCurrent(newPos)
		})
	}

	if chosen.IsSeparator() {
		apply()
		return
	}
	label := stripAmpersand(chosen.Label)
	if label == "" {
		label = chosen.HotKey
	}
	dlg := vtui.ShowMessage(" User menu ",
		fmt.Sprintf("Delete menu item:\n\n  %s", label),
		[]string{"&Delete", "Cancel"})
	// Destructive — render on the WarnDialog palette (see #379).
	dlg.IsWarning = true
	dlg.OnResult = func(code int) {
		if code == 0 {
			apply()
		}
	}
}

// swapWithNeighbor moves the cursor item by `delta` positions (±1)
// within the current level, in place. Separators participate in the
// swap so users can reorder them too.
func (s *userMenuState) swapWithNeighbor(current *vtui.VMenu, items []UserMenuItem, delta int) {
	a := itemIndexAtUI(current, current.SelectPos)
	if a < 0 || a >= len(items) {
		return
	}
	b := a + delta
	if b < 0 || b >= len(items) {
		return
	}
	items[a], items[b] = items[b], items[a]
	if !s.saveRoot() {
		items[a], items[b] = items[b], items[a]
		return
	}
	current.Close()
	vtui.FrameManager.PostTask(func() {
		s.openCurrent(b)
	})
}

// goBack closes the current menu. If there's an ancestor level it is
// reopened with the cursor position that was active when the user
// descended; otherwise the user lands back on the panels.
func (s *userMenuState) goBack(current *vtui.VMenu) {
	current.Close()
	if len(s.path) == 0 {
		return
	}
	s.path = s.path[:len(s.path)-1]
	sel := 0
	if len(s.selStack) > 0 {
		sel = s.selStack[len(s.selStack)-1]
		s.selStack = s.selStack[:len(s.selStack)-1]
	}
	vtui.FrameManager.PostTask(func() {
		s.openCurrent(sel)
	})
}

type userMenuItemDialog struct {
	*vtui.Window
	buttonRow   *vtui.HBoxLayout
	labelEdit   *vtui.Edit
	commandEdit *vtui.MultiLineEdit
	separators  []*vtui.Separator
}

func (d *userMenuItemDialog) layoutControls() {
	if d.buttonRow == nil {
		return
	}
	// Reflow against the visible frame, including modal viewport resizes which
	// do not apply child grow modes in vtui.
	d.labelEdit.SetPosition(d.X1+2, d.Y1+4, d.X2-2, d.Y1+4)
	for i, sep := range d.separators {
		y := d.Y1 + 5
		if i == len(d.separators)-1 {
			y = d.Y2 - 2
		}
		sep.SetPosition(d.X1, y, d.X2, y)
	}
	if d.commandEdit != nil {
		d.commandEdit.SetPosition(d.X1+2, d.Y1+7, d.X2-2, d.Y2-3)
	}
	d.buttonRow.SetPosition(d.X1+2, d.Y2-1, d.X2-2, d.Y2-1)
}

func (d *userMenuItemDialog) ResizeConsole(w, h int) {
	d.Window.ResizeConsole(w, h)
	d.layoutControls()
}

func (d *userMenuItemDialog) ChangeSize(w, h int) {
	d.Window.ChangeSize(w, h)
	d.layoutControls()
}

func (d *userMenuItemDialog) ProcessMouse(e *vtinput.InputEvent) bool {
	handled := d.Window.ProcessMouse(e)
	d.layoutControls()
	return handled
}

func (d *userMenuItemDialog) Show(scr *vtui.ScreenBuf) {
	d.layoutControls()
	d.Window.Show(scr)
}

func showEditItemDialog(s *userMenuState, current *vtui.VMenu, items []UserMenuItem, idx int, isCreate bool, isSubmenu bool) {
	title := i18n.Msg("UserMenu.EditTitle")
	if isCreate {
		if isSubmenu {
			title = i18n.Msg("UserMenu.CreateSubmenuTitle")
		} else {
			title = i18n.Msg("UserMenu.CreateTitle")
		}
	} else {
		if isSubmenu {
			title = i18n.Msg("UserMenu.EditSubmenuTitle")
		}
	}

	hotkey := ""
	label := ""
	var cmdLines []string
	if !isCreate && idx >= 0 && idx < len(items) {
		it := items[idx]
		hotkey = it.HotKey
		label = it.Label
		if !isSubmenu {
			cmdLines = append([]string(nil), it.Commands...)
		}
	}

	// Match Far's stacked menu-item editor: two labelled fields, a command
	// section with six visible lines, and a separate button row.
	const cmdRowsVisible = 6
	width := 70
	height := 8
	if !isSubmenu {
		height += cmdRowsVisible + 2
	}

	dlg := &userMenuItemDialog{Window: vtui.NewCenteredDialog(width, height, title)}
	dlg.ShowClose = true

	editHotkey := vtui.NewEdit(0, 0, 3, hotkey)
	editLabel := vtui.NewEdit(0, 0, width-4, label)
	editLabel.SetGrowMode(vtui.GrowHiX)
	dlg.labelEdit = editLabel
	var editCommand *vtui.MultiLineEdit
	if !isSubmenu {
		editCommand = vtui.NewMultiLineEdit(0, 0, width-4, cmdRowsVisible, "")
		editCommand.SetLines(cmdLines)
		editCommand.SetGrowMode(vtui.GrowHiX | vtui.GrowHiY)
		dlg.commandEdit = editCommand
	}

	vbox := vtui.NewVBoxLayout(dlg.X1+2, dlg.Y1+1, width-4, height-2)
	addField := func(labelText string, edit vtui.UIElement, align vtui.Alignment) {
		l := vtui.NewLabel(0, 0, labelText, edit)
		dlg.AddItem(l)
		dlg.AddItem(edit)
		vbox.Add(l, vtui.Margins{}, vtui.AlignLeft)
		vbox.Add(edit, vtui.Margins{}, align)
	}
	addSeparator := func() {
		sep := vtui.NewSeparator(0, 0, width, true, true)
		sep.SetGrowMode(vtui.GrowHiX)
		dlg.separators = append(dlg.separators, sep)
		dlg.AddItem(sep)
		vbox.Add(sep, vtui.Margins{Left: -2, Right: -2}, vtui.AlignFill)
	}
	addField(i18n.Msg("UserMenu.LabelHotkey"), editHotkey, vtui.AlignLeft)
	addField(i18n.Msg("UserMenu.LabelLabel"), editLabel, vtui.AlignFill)
	if !isSubmenu {
		addSeparator()
		addField(i18n.Msg("UserMenu.LabelCommand"), editCommand, vtui.AlignFill)
	}
	addSeparator()
	dlg.separators[len(dlg.separators)-1].SetGrowMode(vtui.GrowHiX | vtui.GrowLoY | vtui.GrowHiY)

	btnOk := vtui.NewButton(0, 0, i18n.Msg("vtui.Save"))
	btnCancel := vtui.NewButton(0, 0, i18n.Msg("vtui.Cancel"))
	btnOk.IsDefault = true
	btnOk.SetGrowMode(vtui.GrowLoY | vtui.GrowHiY)
	btnCancel.SetGrowMode(vtui.GrowLoY | vtui.GrowHiY)

	btnHbox := vtui.NewHBoxLayout(0, 0, width-4, 1)
	btnHbox.HorizontalAlign = vtui.AlignCenter
	btnHbox.Spacing = 2
	dlg.AddItem(btnOk)
	dlg.AddItem(btnCancel)
	btnHbox.Add(btnOk, vtui.Margins{}, vtui.AlignTop)
	btnHbox.Add(btnCancel, vtui.Margins{}, vtui.AlignTop)

	vbox.Add(btnHbox, vtui.Margins{}, vtui.AlignFill)
	vbox.Apply()
	dlg.buttonRow = btnHbox
	dlg.layoutControls()
	dlg.MinW = 40
	dlg.MinH = 8
	if !isSubmenu {
		dlg.MinH = 11
	}

	btnCancel.OnClick = func() { dlg.Close() }
	btnOk.OnClick = func() {
		hkey := editHotkey.GetText()
		lbl := editLabel.GetText()
		if lbl == "" {
			vtui.ShowMessageOn(dlg, " Error ", "Label cannot be empty", []string{"&Ok"})
			return
		}

		var cmds []string
		if !isSubmenu && editCommand != nil {
			for _, ln := range editCommand.GetLines() {
				ln = strings.TrimRight(ln, " \t\r")
				// Drop leading/trailing blank rows but keep interior ones,
				// because a blank line inside a script can still be
				// intentional (visual grouping in a shell block).
				if ln == "" && len(cmds) == 0 {
					continue
				}
				cmds = append(cmds, ln)
			}
			// Drop trailing blank lines.
			for len(cmds) > 0 && strings.TrimSpace(cmds[len(cmds)-1]) == "" {
				cmds = cmds[:len(cmds)-1]
			}
		}

		var newItem UserMenuItem
		if isSubmenu {
			sub := []UserMenuItem{}
			if !isCreate && idx >= 0 && idx < len(items) && items[idx].Submenu != nil {
				// The editor shows a group's hotkey and label only, so
				// what is in the group stays as it was (f4#2036).
				sub = items[idx].Submenu
			}
			newItem = UserMenuItem{
				HotKey:  hkey,
				Label:   lbl,
				Submenu: sub,
			}
		} else {
			newItem = UserMenuItem{
				HotKey:   hkey,
				Label:    lbl,
				Commands: cmds,
			}
		}

		newItems := make([]UserMenuItem, 0, len(items)+1)
		if isCreate {
			insertIdx := idx
			if insertIdx < 0 {
				insertIdx = 0
			}
			if insertIdx > len(items) {
				insertIdx = len(items)
			}
			newItems = append(newItems, items[:insertIdx]...)
			newItems = append(newItems, newItem)
			newItems = append(newItems, items[insertIdx:]...)
		} else {
			newItems = append(newItems, items...)
			if idx >= 0 && idx < len(newItems) {
				newItems[idx] = newItem
			}
		}

		s.replaceCurrentItems(newItems)
		if s.saveRoot() {
			dlg.Close()
			current.Close()
			targetIdx := idx
			vtui.FrameManager.PostTask(func() {
				s.openCurrent(targetIdx)
			})
		}
	}

	dlg.SetFocusedItem(editLabel)
	vtui.FrameManager.Push(dlg)
}

// editCurrentMenuInExternalEditor implements the Ctrl+F4 flow modelled
// after far2l (usermenu.cpp:619-678): write the current root tree to a
// temp file as FarMenu.ini text, open the editor on the temp file, and
// on close re-parse the file and persist it back to the source path
// using that source's native format. The original source is left
// untouched if the user made no changes or if parsing fails.
func editCurrentMenuInExternalEditor(pf *PanelsFrame, mode MenuMode, sourcePath string) {
	items := loadRootForMode(mode, sourcePath)

	// The temp file is what the user actually edits, so write it as
	// plain UTF-8 even though the on-disk FarMenu.ini we ultimately
	// save back uses the platform's wide encoding. Editors are far
	// happier with UTF-8 and the parser accepts both on the way back.
	initBytes := []byte(RenderFarMenuText(items))
	tmp, err := os.CreateTemp("", "f4-usermenu-*.ini")
	if err != nil {
		vtui.ShowMessage(" User menu ", fmt.Sprintf("Cannot create temp file:\n%v", err), []string{"&Ok"})
		return
	}
	tmpPath := tmp.Name()
	if _, werr := tmp.Write(initBytes); werr != nil {
		tmp.Close()
		os.Remove(tmpPath)
		vtui.ShowMessage(" User menu ", fmt.Sprintf("Cannot write temp file:\n%v", werr), []string{"&Ok"})
		return
	}
	if cerr := tmp.Close(); cerr != nil {
		os.Remove(tmpPath)
		vtui.ShowMessage(" User menu ", fmt.Sprintf("Cannot close temp file:\n%v", cerr), []string{"&Ok"})
		return
	}

	onClose := func() {
		defer os.Remove(tmpPath)
		// Always reopen the menu after the editor closes so the user
		// sees their edits applied immediately (matches far2l: control
		// returns to the menu loop after FrameManager->ExecuteModalEV).
		defer vtui.FrameManager.PostTask(func() { ShowUserMenu(pf) })

		// Compare bytes (not mtime): editor.EditorView.SaveToFile restores the
		// original mtime/perms after an atomic rename to preserve file
		// ownership semantics, so size+mtime equal can't tell us whether
		// the user actually edited anything.
		finalBytes, readErr := os.ReadFile(tmpPath)
		if readErr != nil {
			return
		}
		if bytes.Equal(initBytes, finalBytes) {
			return
		}
		parsed, parseErr := ParseFarMenu(bytes.NewReader(finalBytes))
		if parseErr != nil {
			vtui.FrameManager.PostTask(func() {
				vtui.ShowMessage(" User menu ",
					fmt.Sprintf("Failed to parse edited menu:\n%v\n\nOriginal kept.", parseErr),
					[]string{"&Ok"})
			})
			return
		}
		if saveErr := SaveRootForMode(mode, sourcePath, parsed); saveErr != nil {
			vtui.FrameManager.PostTask(func() {
				vtui.ShowMessage(" User menu ",
					fmt.Sprintf("Failed to save menu:\n%v", saveErr),
					[]string{"&Ok"})
			})
		}
	}

	openTempInEditor(pf, tmpPath, onClose)
}

// openTempInEditor creates an editor.EditorView on the given path with an
// OnClose hook. It mirrors OpenEditor's setup but reads
// synchronously since user-menu temp files are tiny.
func openTempInEditor(pf *PanelsFrame, path string, onClose func()) {
	dir := filepath.Dir(path)
	v := vfs.NewOSVFS(dir)

	data, _ := os.ReadFile(path)
	Pt := piecetable.New(data)

	editor := editor.NewEditorView(Pt, v, path)
	editor.OnClose = onClose
	editor.ResizeConsole(pf.LastW, pf.LastH)
	editor.StartIndexing()
	vtui.FrameManager.AddScreen(editor)
}

// formatMenuItemText builds the displayed string for an item:
//
//	"&a    label"   – single-char hotkey, vtui underlines via the '&'
//	"F3    label"   – function key (vtui has no special handling needed)
//	"      label"   – no hotkey
func formatMenuItemText(it UserMenuItem) string {
	const labelCol = 6
	label := dialog.EscapeAmpersand(it.Label)
	if fn := parseFunctionKey(it.HotKey); fn > 0 {
		return fmt.Sprintf("%-*s%s", labelCol, it.HotKey, label)
	}
	if it.HotKey == "" {
		return strings.Repeat(" ", labelCol) + label
	}
	// Single char (printable) — let vtui wire up the hotkey.
	return fmt.Sprintf("&%s%s%s", it.HotKey, strings.Repeat(" ", labelCol-1-len(it.HotKey)), label)
}

func stripAmpersand(s string) string {
	// Drop a single (non-doubled) '&' for display in breadcrumbs.
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '&' {
			if i+1 < len(s) && s[i+1] == '&' {
				b.WriteByte('&')
				i++
				continue
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// parseFunctionKey returns 1..24 for "F1".."F24", or 0 otherwise.
func parseFunctionKey(hk string) uint32 {
	if len(hk) < 2 || (hk[0] != 'F' && hk[0] != 'f') {
		return 0
	}
	n := 0
	for _, c := range hk[1:] {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
		if n > 24 {
			return 0
		}
	}
	if n < 1 || n > 24 {
		return 0
	}
	return uint32(n)
}

// findMenuItemByUserData returns the UI index of the item whose UserData
// matches itemIdx.
func findMenuItemByUserData(menu *vtui.VMenu, itemIdx int) (int, bool) {
	for i, it := range menu.Items {
		if v, ok := it.UserData.(int); ok && v == itemIdx {
			return i, true
		}
	}
	return -1, false
}

// menuSize returns suggested width/height for a menu given its content.
// hasSubmenus reserves space for the right-aligned ► marker.
func menuSize(pf *PanelsFrame, itemCount int, items []UserMenuItem, hasSubmenus bool) (int, int) {
	maxLabel := 20
	for _, it := range items {
		if it.IsSeparator() {
			continue
		}
		w := len(it.Label) + 8 // hotkey + spacing
		if w > maxLabel {
			maxLabel = w
		}
	}
	w := maxLabel + 4
	if hasSubmenus {
		w += 2 // reserve room for the trailing "► "
	}
	// Reserve room for the bottom hotkey hint plus two box corners.
	if minForHint := len(userMenuBottomHint) + 2; w < minForHint {
		w = minForHint
	}
	if pf.LastW > 0 && w > pf.LastW-4 {
		w = pf.LastW - 4
	}
	if w < 24 {
		w = 24
	}
	h := itemCount + 2
	maxH := pf.LastH - 6
	if maxH < 5 {
		maxH = 5
	}
	if h > maxH {
		h = maxH
	}
	if h < 3 {
		h = 3
	}
	return w, h
}

// executeMenuCommands resolves substitutions on a list of commands taken
// from a single menu item and dispatches the result through the command
// line as if the user had typed it and pressed Enter.
func executeMenuCommands(pf *PanelsFrame, commands []string) {
	ExecuteMenuCommandsWithResult(pf, commands)
}

// ExecuteMenuCommandsWithResult is the command-palette variant of
// executeMenuCommands. It reports whether at least one expanded command was
// actually handed to the command line, so MRU does not record cancelled or
// comment-only menu entries.
func ExecuteMenuCommandsWithResult(pf *PanelsFrame, commands []string) bool {
	if len(commands) == 0 || pf.CmdLine == nil {
		return false
	}

	active := snapshotPanel(pf, pf.ActiveIdx)
	passive := snapshotPanel(pf, 1-pf.ActiveIdx)
	ctx := &SubstContext{Active: active, Passive: passive}

	var lines []string
	var prompts []userMenuPrompt
	interpreter, scriptStart := userMenuInterpreter(commands)
	for i, raw := range commands {
		if scriptStart && i == 0 {
			continue
		}

		if !scriptStart {
			t := strings.TrimSpace(raw)
			if t == "" {
				continue
			}
			// Skip REM-style comments (case-insensitive, with separator) and ::.
			if IsMenuComment(t) {
				continue
			}
			// "@" silent prefix isn't supported yet (would need to suppress
			// panel show/hide). Strip it so the command at least runs.
			raw = strings.TrimPrefix(t, "@")
		}

		raw, foundPrompts := replaceUserMenuPromptTokens(raw, len(prompts))
		prompts = append(prompts, foundPrompts...)
		res := SubstFileName(raw, ctx)
		if res.Cancelled {
			return false
		}
		if scriptStart || res.Command != "" {
			lines = append(lines, res.Command)
		}
	}
	if len(lines) == 0 {
		return false
	}

	if scriptStart {
		command, err := buildUserMenuScriptCommand(interpreter, strings.Join(lines, "\n"), userMenuCommandDialect(pf))
		if err != nil {
			vtui.ShowMessage(" User menu ", fmt.Sprintf("Cannot run script:\n%v", err), []string{"&Ok"})
			return false
		}
		lines = []string{command}
	}
	if len(prompts) > 0 {
		askUserMenuPrompts(pf, lines, prompts, 0)
		return true
	}

	// far2l feeds every line of a menu item through the command line one
	// after another, so a "cd" line moves the panel and the lines after it
	// run in the new directory (issue #893). f4 keeps that behaviour while
	// still running the ordinary shell lines as one joined command: the
	// item is split into steps at each directory change, and the steps are
	// dispatched sequentially, each one waiting for the previous shell
	// command to finish.
	pf.runMenuCommandSteps(splitMenuCommandSteps(lines, menuCommandSeparator()))
	return true
}

type userMenuPrompt struct {
	marker  string
	title   string
	initial string
}

// replaceUserMenuPromptTokens extracts input prompts before ordinary menu
// substitution. InputBox is asynchronous, so prompt values are inserted after
// the user confirms each dialog and before the command is sent to the shell.
func replaceUserMenuPromptTokens(command string, firstIndex int) (string, []userMenuPrompt) {
	var out strings.Builder
	var prompts []userMenuPrompt
	for i := 0; i < len(command); {
		start := strings.Index(command[i:], "!?")
		if start < 0 {
			out.WriteString(command[i:])
			break
		}
		start += i
		out.WriteString(command[i:start])
		body, consumed, ok := parsePromptToken(command[start:])
		if !ok {
			out.WriteString(command[start : start+2])
			i = start + 2
			continue
		}
		title, initial, _ := splitPromptBody(body)
		marker := fmt.Sprintf("\x01f4usermenuinput%d\x02", firstIndex+len(prompts))
		prompts = append(prompts, userMenuPrompt{marker: marker, title: title, initial: initial})
		out.WriteString(marker)
		i = start + consumed
	}
	return out.String(), prompts
}

func askUserMenuPrompts(pf *PanelsFrame, lines []string, prompts []userMenuPrompt, index int) {
	if index >= len(prompts) {
		pf.runMenuCommandSteps(splitMenuCommandSteps(lines, menuCommandSeparator()))
		return
	}
	prompt := prompts[index]
	vtui.InputBox(" User menu ", prompt.title, prompt.initial, func(value string) {
		for i := range lines {
			lines[i] = strings.ReplaceAll(lines[i], prompt.marker, value)
		}
		askUserMenuPrompts(pf, lines, prompts, index+1)
	})
}

// menuCommandSeparator joins the shell lines of one step so that they run
// sequentially in a single shell invocation.
func menuCommandSeparator() string {
	if runtime.GOOS == "windows" {
		return " & "
	}
	return "; "
}

// splitMenuCommandSteps groups the expanded lines of a menu item into the
// strings that will be typed on the command line. Consecutive shell lines
// are joined with separator; a directory-change line (as recognized by the
// command line itself) becomes a step of its own so that the panel follows
// it and the remaining lines run in the new directory.
func splitMenuCommandSteps(lines []string, separator string) []string {
	var steps []string
	var shell []string
	flush := func() {
		if len(shell) > 0 {
			steps = append(steps, strings.Join(shell, separator))
			shell = nil
		}
	}
	for _, line := range lines {
		if _, isDirChange := parseDirChangeCommand(strings.TrimSpace(line)); isDirChange {
			flush()
			steps = append(steps, line)
			continue
		}
		shell = append(shell, line)
	}
	flush()
	return steps
}

// runMenuCommandSteps types the steps on the command line one by one, as
// if the user had entered them and pressed Enter. A step that starts a
// command in the terminal leaves the rest of the chain pending until that
// command reports completion (endExecution); a step that completes
// synchronously, such as a panel directory change, continues at once.
func (pf *PanelsFrame) runMenuCommandSteps(steps []string) {
	for i, step := range steps {
		if pf.CmdLine == nil {
			return
		}
		pf.CmdLine.Edit.SetText(step)
		// The injected Enter executes this command, regardless of which
		// surface Search first currently routes user input to.
		if pf.SearchFirstMode() && pf.ShowPanels && !pf.CommandLineFocused {
			pf.SetCommandLineFocus(true)
		}
		pf.ProcessKey(&vtinput.InputEvent{
			Type: vtinput.KeyEventType, KeyDown: true,
			VirtualKeyCode: vtinput.VK_RETURN,
		})
		if rest := steps[i+1:]; len(rest) > 0 && pf.IsPtyBusy() {
			pf.afterExecution = func() { pf.runMenuCommandSteps(rest) }
			return
		}
	}
}

// IsMenuComment reports whether a trimmed menu command line is a comment:
// "::" and REM (cmd style) or "#" (shell style, as in far2l menus). The
// lines are joined into one command, so an unskipped "#..." line would turn
// the rest of the item into a shell comment (f4#2037). A "#!" shebang is
// handled before this check by userMenuInterpreter.
func IsMenuComment(line string) bool {
	if strings.HasPrefix(line, "::") || strings.HasPrefix(line, "#") {
		return true
	}
	if len(line) < 3 {
		return false
	}
	if !strings.EqualFold(line[:3], "REM") {
		return false
	}
	if len(line) == 3 {
		return true
	}
	c := line[3]
	return c == ' ' || c == '\t'
}

// snapshotPanel captures the panel state SubstContext needs. Returns a
// zero-value snapshot when the slot isn't a file system panel.
func snapshotPanel(pf *PanelsFrame, idx int) PanelSnapshot {
	if idx < 0 || idx >= len(pf.Panels) {
		return PanelSnapshot{}
	}
	fsp, ok := pf.Panels[idx].(*FileSystemPanel)
	if !ok || fsp == nil || fsp.Vfs == nil {
		return PanelSnapshot{}
	}
	snap := PanelSnapshot{
		CurDir: fsp.Vfs.GetPath(),
	}
	if cur := fsp.GetRawSelectedName(); cur != "" && cur != ".." {
		snap.CurrentFile = cur
	}
	for _, name := range fsp.GetSelectedNames() {
		if name == ".." {
			continue
		}
		snap.Marked = append(snap.Marked, name)
	}
	return snap
}
