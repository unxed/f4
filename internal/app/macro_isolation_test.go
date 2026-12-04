package app

import (
	"testing"

	"github.com/unxed/f4/internal/keymap"
	"github.com/unxed/f4/internal/macro"
	"github.com/unxed/f4/internal/paneltest"
	"github.com/unxed/vtinput"
	"github.com/unxed/vtui"
)

// isolateMacroFilter gives a test of macroFilter a frame manager of its own
// and the key router's other globals at rest, and puts them back when the
// test ends.
//
// macroFilter reads the top frame of vtui.FrameManager, the key remap and
// whether a paste is in progress. On the shared manager a frame that an
// earlier test left there decided the outcome: panels with an open quick
// search keep F2 to themselves, so TestMacroPlaybackLogic's F2 macro did not
// play and the test failed in CI on 2026-12-01 (linux, Race) and 12-02
// (windows/amd64) -- in an order that never came up on macOS.
func isolateMacroFilter(t *testing.T) {
	t.Helper()
	t.Cleanup(paneltest.SwapFrameManager(t))
	vtui.FrameManager.Init(vtui.NewSilentScreenBuf())
	oldRemap, oldPasting := keymap.GlobalKeyRemap, macroPasting
	keymap.GlobalKeyRemap, macroPasting = nil, false
	t.Cleanup(func() { keymap.GlobalKeyRemap, macroPasting = oldRemap, oldPasting })
}

// What an earlier test leaves on the shared frame manager does not decide a
// macroFilter test that isolates itself.
func TestIsolateMacroFilterIgnoresWhatEarlierTestsLeft(t *testing.T) {
	// Panels with an open quick search on the shared manager, as an earlier
	// test may leave them.
	pf, left, _ := newSearchFirstTestFrame(t)
	vtui.FrameManager.Push(pf)
	t.Cleanup(func() {
		pf.Close()
		vtui.FrameManager.Init(vtui.NewSilentScreenBuf())
	})
	left.FastFindMode = true
	left.FastFindStr = "a"

	mgr := macro.NewMacroManager("unused.ini")
	f2Key := keymap.EventToFarString(&vtinput.InputEvent{VirtualKeyCode: vtinput.VK_F2})
	mgr.Macros["Common"] = map[string][]*vtinput.InputEvent{
		f2Key: {{Type: vtinput.KeyEventType, KeyDown: true, Char: 'h', VirtualKeyCode: vtinput.VK_H}},
	}
	f2 := func() *vtinput.InputEvent {
		return &vtinput.InputEvent{Type: vtinput.KeyEventType, KeyDown: true, VirtualKeyCode: vtinput.VK_F2}
	}

	if macroFilter(mgr, f2()) {
		t.Fatal("the quick search left on the shared manager no longer keeps F2; this test no longer shows the hazard it guards against")
	}
	isolateMacroFilter(t)
	if !macroFilter(mgr, f2()) {
		t.Error("on a frame manager of the test's own the F2 macro did not play")
	}
}
