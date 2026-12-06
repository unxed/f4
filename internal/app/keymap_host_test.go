package app

import (
	"github.com/unxed/f4/internal/keymap"
	"github.com/unxed/f4/internal/paneltest"
	"os"
	"path/filepath"
	"testing"

	"github.com/unxed/f4/internal/terminal"
	"github.com/unxed/vtui"
)

func TestHotkeyManager(t *testing.T) {
	tmpDir := t.TempDir()
	iniPath := filepath.Join(tmpDir, "hotkeys.ini")

	// Pre-populate INI file
	content := `[Shell]
F5=My.Custom.Copy
F9=Custom.Action
CtrlU=None
`
	if err := os.WriteFile(iniPath, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	hm := keymap.NewHotkeyManager(iniPath)

	// Test default existing
	if action := hm.GetAction("Shell", "F3"); action != "File.View" {
		t.Errorf("Expected F3 to be File.View, got %q", action)
	}

	// Test override
	if action := hm.GetAction("Shell", "F5"); action != "My.Custom.Copy" {
		t.Errorf("Expected F5 to be overridden as My.Custom.Copy, got %q", action)
	}

	// Test addition
	if action := hm.GetAction("Shell", "F9"); action != "Custom.Action" {
		t.Errorf("Expected F9 to be Custom.Action, got %q", action)
	}

	// Test removal
	if action := hm.GetAction("Shell", "CtrlU"); action != "None" {
		t.Errorf("Expected CtrlU to be None, got %q", action)
	}

	// Modify and save
	hm.Bind("Terminal", "AltF1", "Terminal.ShowMenu")
	hm.Save()

	// Load into a new manager
	hm2 := keymap.NewHotkeyManager(iniPath)
	if action := hm2.GetAction("Terminal", "AltF1"); action != "Terminal.ShowMenu" {
		t.Errorf("Expected saved action Terminal.ShowMenu, got %q", action)
	}
	if action := hm2.GetAction("Shell", "CtrlU"); action != "None" {
		t.Errorf("Expected CtrlU to still be None after reload, got %q", action)
	}
}

func TestHotkeyManager_CloneForEditIsTransactional(t *testing.T) {
	iniPath := filepath.Join(t.TempDir(), "hotkeys.ini")
	original := keymap.NewHotkeyManager(iniPath)
	draft := original.CloneForEdit()

	draft.Bind("Shell", "F8", "None")
	draft.Bind("Shell", "CtrlAltT", "Panel.Toggle")

	if got := original.GetAction("Shell", "F8"); got != "File.Delete" {
		t.Fatalf("editing the draft changed the runtime binding: got %q", got)
	}
	if got := original.GetAction("Shell", "CtrlAltT"); got != "" {
		t.Fatalf("editing the draft added a runtime binding: got %q", got)
	}
	if _, err := os.Stat(iniPath); !os.IsNotExist(err) {
		t.Fatalf("editing the draft persisted hotkeys before Save: stat error = %v", err)
	}

	original.ReplaceBindingsFrom(draft)
	original.Save()
	reloaded := keymap.NewHotkeyManager(iniPath)
	if got := reloaded.GetAction("Shell", "F8"); got != "None" {
		t.Errorf("committed removal = %q, want None", got)
	}
	if got := reloaded.GetAction("Shell", "CtrlAltT"); got != "Panel.Toggle" {
		t.Errorf("committed addition = %q, want Panel.Toggle", got)
	}
}

func TestHotkeyManager_GetActiveBindings(t *testing.T) {
	hm := keymap.NewHotkeyManager("")
	hm.InitDefaults()
	hm.Bindings = map[string]map[string]string{
		"Shell": {
			"F5":    "My.Copy",
			"CtrlO": "None", // Unbind default
		},
		"Editor": {
			"CtrlS": "File.Save",
		},
	}

	active := hm.GetActiveBindings()
	if active["Shell"]["F5"] != "My.Copy" {
		t.Errorf("Expected F5 to be My.Copy, got %v", active["Shell"]["F5"])
	}
	if _, ok := active["Shell"]["CtrlO"]; ok {
		t.Errorf("Expected CtrlO to be unbound in Shell")
	}
	if active["Editor"]["CtrlS"] != "File.Save" {
		t.Errorf("Expected Editor CtrlS to be File.Save")
	}
}

func TestFormatKeyForUI(t *testing.T) {
	tests := []struct {
		in  string
		out string
	}{
		{"F3", "F3"},
		{"CtrlO", "Ctrl+O"},
		{"ShiftF4", "Shift+F4"},
		{"CtrlShiftF5", "Ctrl+Shift+F5"},
		{"AltF12", "Alt+F12"},
		{"CtrlVK_C", "Ctrl+C"},
		{"CtrlVK_DB", "Ctrl+["},
		{"VK_C0", "`"},
		// The Right Ctrl spelling of EventToHotkeyString reads as the other
		// modifiers do (the numbered bookmark keys, the key inventory, a
		// link's global hot key, f4#2171).
		{"RCtrl3", "RCtrl+3"},
		{"RCtrlY", "RCtrl+Y"},
		{"RCtrlAltShiftF11", "RCtrl+Alt+Shift+F11"},
		{"RCtrl", "RCtrl"},
		{"", ""},
	}
	for _, tc := range tests {
		if got := keymap.FormatKeyForUI(tc.in); got != tc.out {
			t.Errorf("FormatKeyForUI(%q) = %q, expected %q", tc.in, got, tc.out)
		}
	}
}

func TestHotkeyManager_GetKeyForAction(t *testing.T) {
	hm := keymap.NewHotkeyManager("")
	hm.InitDefaults()
	hm.Bind("Shell", "CtrlT", "Panel.Test")

	if key := hm.GetKeyForAction("Shell", "Panel.Test"); key != "CtrlT" {
		t.Errorf("Expected CtrlT, got %q", key)
	}

	if key := hm.GetKeyForAction("Shell", "File.View"); key != "F3" {
		t.Errorf("Expected F3, got %q", key)
	}
}

func TestHotkeyManager_GetKeyForActionIsDeterministic(t *testing.T) {
	hm := keymap.NewHotkeyManager("")
	hm.Bindings["Shell"]["CtrlShiftLeft"] = "Panel.LeftDriveMenu"
	hm.Bindings["Shell"]["AltF1"] = "Panel.LeftDriveMenu"

	for i := 0; i < 20; i++ {
		if key := hm.GetKeyForAction("Shell", "Panel.LeftDriveMenu"); key != "AltF1" {
			t.Fatalf("iteration %d returned %q, want stable AltF1", i, key)
		}
	}
}

func TestPanelSelectionDefaultAliases(t *testing.T) {
	hm := keymap.NewHotkeyManager("")
	for _, tc := range []struct {
		action string
		keys   []string
	}{
		{action: "File.View", keys: []string{"F3", "Num5"}},
		{action: "Panel.SelectGroup", keys: []string{"Add", "CtrlShiftVK_BB"}},
		{action: "Panel.DeselectGroup", keys: []string{"Subtract", "CtrlShiftVK_BD"}},
		{action: "Panel.SelectAllFiles", keys: []string{"ShiftAdd"}},
		{action: "Panel.DeselectAllFiles", keys: []string{"ShiftSubtract"}},
		{action: "Panel.InvertSelection", keys: []string{"Multiply", "AltVK_BB", "CtrlShift8"}},
		{action: "Panel.InvertSelectionAll", keys: []string{"CtrlMultiply"}},
		{action: "Panel.SelectCurrentExtension", keys: []string{"CtrlAdd", "CtrlVK_BB"}},
		{action: "Panel.DeselectCurrentExtension", keys: []string{"CtrlSubtract", "CtrlVK_BD"}},
	} {
		for _, key := range tc.keys {
			if got := hm.GetAction("Shell", key); got != tc.action {
				t.Errorf("%s = %s, want %s", key, got, tc.action)
			}
		}
		if got := hm.GetKeyForAction("Shell", tc.action); got != tc.keys[0] {
			t.Errorf("primary %s key = %s, want %s", tc.action, got, tc.keys[0])
		}
		if len(tc.keys) < 2 {
			continue // one key only: nothing to fall back to
		}
		hm.Bind("Shell", tc.keys[0], "None")
		if got := hm.GetKeyForAction("Shell", tc.action); got != tc.keys[1] {
			t.Errorf("fallback %s key = %s, want %s", tc.action, got, tc.keys[1])
		}
	}
}

func TestPanelGoHomeDefaultKey(t *testing.T) {
	hm := keymap.NewHotkeyManager("")
	if got := hm.GetAction("Shell", "CtrlVK_C0"); got != "Panel.GoHome" {
		t.Fatalf("Ctrl+grave action = %q, want Panel.GoHome", got)
	}
}

func TestHotkeyManager_ShellDefaults_Issue289(t *testing.T) {
	hm := keymap.NewHotkeyManager("")
	hm.InitDefaults()

	cases := []struct {
		key      string
		expected string
	}{
		{"CtrlH", "Panel.ToggleHidden"},
		{"F8", "File.Delete"},
		{"ShiftDel", "File.DeletePermanent"},
		{"ShiftNumDel", "File.DeletePermanent"},
	}
	for _, tc := range cases {
		if got := hm.GetAction("Shell", tc.key); got != tc.expected {
			t.Errorf("Shell/%s: expected %q, got %q", tc.key, tc.expected, got)
		}
	}
	for _, key := range []string{"Del", "NumDel"} {
		if got := hm.Defaults["Shell"][key]; got != "Panel.Toggle:EscToggle" {
			t.Errorf("Shell/%s default: expected %q, got %q", key, "Panel.Toggle:EscToggle", got)
		}
	}
}

func TestHotkeyManager_Conditions(t *testing.T) {
	hm := keymap.NewHotkeyManager("")
	hm.InitDefaults()

	// Register a mock condition
	condValue := true
	keymap.SetCondition("testcond", func() bool { return condValue })

	hm.Bind("Shell", "F12", "Test.Action:TestCond")

	// Condition is true -> should return action
	if act := hm.GetAction("Shell", "F12"); act != "Test.Action" {
		t.Errorf("Expected Test.Action, got %q", act)
	}

	// Flip condition to false -> should return empty
	condValue = false
	if act := hm.GetAction("Shell", "F12"); act != "" {
		t.Errorf("Expected empty string when condition failed, got %q", act)
	}
}

// TestNoAltScreenApp_SimpleInline_IgnoresBackgroundTermView pins the bug from
// the Wine debug log: a second Ctrl+O while the Far-style console view was up
// did nothing at all, because the NoAltScreenApp condition consulted
// pf.termView.UseAltScreen — a leftover background object in this shell mode,
// unrelated to what's actually on screen — and treated it as a foreign
// full-screen app that should keep the key. terminal.ShellModeSimpleInline has no terminal.PTY
// and therefore no way for a foreign app to own the console view, so the
// condition must return true unconditionally once panels are hidden.
func TestNoAltScreenApp_SimpleInline_IgnoresBackgroundTermView(t *testing.T) {
	// The frame pushed below is never popped, so on the shared manager it
	// stays on top for the rest of the process -- and it is precisely the
	// state keyRemapSuspended() reads as "a foreign application owns the
	// keyboard": panels hidden, a terminal.PTY shell mode, UseAltScreen set. Every
	// later test that expects a key substitution to happen then silently
	// gets none. Take a manager of our own so the frame leaves with it.
	t.Cleanup(paneltest.SwapFrameManager(t))
	vtui.FrameManager.Init(vtui.NewSilentScreenBuf())
	pf := paneltest.SetupMockPanelsFrame(t)
	defer pf.Close()
	pf.ResizeConsole(80, 25)
	pf.ShellMode = terminal.ShellModeSimpleInline
	pf.ShowPanels = false
	pf.TermView.UseAltScreen = true // the stray flip seen in the wild
	vtui.FrameManager.Push(pf)

	if keymap.GlobalHotkeysMgr == nil {
		keymap.GlobalHotkeysMgr = keymap.NewHotkeyManager("")
	}
	if got := keymap.GlobalHotkeysMgr.GetAction("Terminal", "CtrlO"); got != "Panel.Toggle" {
		t.Errorf("Terminal CtrlO in SimpleInline with stray UseAltScreen=true: got %q, want Panel.Toggle", got)
	}

	// The same background flag must not swallow the other Terminal-area keys.
	if got := keymap.GlobalHotkeysMgr.GetAction("Terminal", "F10"); got != "App.Quit" {
		t.Errorf("Terminal F10 in SimpleInline with stray UseAltScreen=true: got %q, want term.App.Quit", got)
	}

	// terminal.ShellModeOwn keeps the original gating: a real AltScreen app must still
	// win the key.
	pf.ShellMode = terminal.ShellModeOwn
	if got := keymap.GlobalHotkeysMgr.GetAction("Terminal", "CtrlO"); got != "" {
		t.Errorf("Terminal CtrlO in term.ShellModeOwn with AltScreen app active: got %q, want empty (must fall through to app)", got)
	}
}

// TestTreeOpensOnAltF10_Issue1602: Far users reach the folder tree with
// Alt+F10, so it opens the tree as Ctrl+T does, and the menu still names Ctrl+T.
func TestTreeOpensOnAltF10_Issue1602(t *testing.T) {
	hm := keymap.NewHotkeyManager("")
	hm.InitDefaults()

	for _, key := range []string{"CtrlT", "AltF10"} {
		if got := hm.GetAction("Shell", key); got != "Panel.Tree" {
			t.Errorf("%s = %q, want Panel.Tree", key, got)
		}
	}
	if got := hm.GetKeyForAction("Shell", "Panel.Tree"); got != "CtrlT" {
		t.Errorf("menu key for Panel.Tree = %q, want CtrlT", got)
	}
}

// K-76 and K-78 of docs/FAR2L_COMPAT.md (unxed/f4#2141).
func TestPanelPathInsertDefaultKeys(t *testing.T) {
	hm := keymap.NewHotkeyManager("")
	for key, action := range map[string]string{
		"CtrlVK_BA":      "Panel.InsertPassivePath",
		"CtrlShiftVK_DB": "Panel.InsertActiveDirPath",
		"CtrlShiftVK_DD": "Panel.InsertPassiveDirPath",
		"CtrlVK_DB":      "Panel.InsertLeftPath",
		"CtrlVK_DD":      "Panel.InsertRightPath",
	} {
		if got := hm.GetAction("Shell", key); got != action {
			t.Errorf("%s = %q, want %q", key, got, action)
		}
	}
}
