package app

import (
	"testing"

	"github.com/unxed/f4/internal/terminal"
	"github.com/unxed/vtui"
)

// The race detector failed this package's tests on a clipboard worker that an
// earlier test had started, an editor's copy, still reading vtui.FrameManager
// while a later test replaced it: TestRPCPluginCommandsRegister... assigns the
// manager itself, TestEditorView_WorkspaceCloseActionConfirmsUnsavedChanges
// swaps it with testutil.SwapFrameManager, and neither waits for anybody's
// workers. In this test binary a clipboard write runs on the caller's
// goroutine (installTestSeams), so no worker outlives the call that started
// it, whatever a later test does to the manager.
func TestClipboardWriteLeavesNoWorkerBehind(t *testing.T) {
	const text = "written before the call returns"
	old := vtui.FrameManager
	t.Cleanup(func() { vtui.FrameManager = old })

	terminal.SetClipboardAsync(text)

	// What a later test does to the manager, waiting for nothing.
	fresh := vtui.NewFrameManager()
	vtui.FrameManager = fresh
	vtui.FrameManager = old
	fresh.Shutdown()

	if got := vtui.GetClipboard(); got != text {
		t.Errorf("right after the write returned the clipboard holds %q, want %q", got, text)
	}
	terminal.WaitForAsyncClipboard()
}
