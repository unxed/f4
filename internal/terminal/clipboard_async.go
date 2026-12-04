package terminal

import (
	"sync"
	"sync/atomic"
)

var (
	asyncClipboardMu sync.Mutex
	asyncClipboardWG sync.WaitGroup

	// clipboardWritesInline is WriteClipboardInline's switch.
	clipboardWritesInline atomic.Bool
	// writeClipboard is what SetClipboardAsync runs; a test of the inline
	// switch replaces it.
	writeClipboard = SetF4Clipboard
)

// SetClipboardAsync keeps the UI responsive while making the lifetime of the
// clipboard worker observable to tests. SetF4Clipboard may read the global
// FrameManager while it negotiates with far2l, so tests must not replace that
// manager until these workers have finished -- or, in a test binary that has
// called WriteClipboardInline, there is no worker to wait for.
func SetClipboardAsync(text string) {
	if clipboardWritesInline.Load() {
		writeClipboard(text)
		return
	}
	asyncClipboardMu.Lock()
	asyncClipboardWG.Add(1)
	asyncClipboardMu.Unlock()
	go func() {
		defer asyncClipboardWG.Done()
		writeClipboard(text)
	}()
}

// WriteClipboardInline makes SetClipboardAsync write on the caller's goroutine
// and return when the clipboard holds the text. It is for test binaries, set
// once from TestMain: there the clipboard is vtui's process-local buffer
// (testutil.Main), so a write is as quick as a function call. A worker that
// outlived the test which started it, an editor's copy for one, went on
// reading vtui.FrameManager while a later test replaced it, and the race
// detector failed whichever test that was; a test that replaces the manager
// by assignment, or through testutil.SwapFrameManager without
// WaitForAsyncClipboard among its drains, waits for nothing. Inline, nothing
// is left running to race.
func WriteClipboardInline(inline bool) { clipboardWritesInline.Store(inline) }

// WaitForAsyncClipboard blocks until all clipboard workers started so far
// have finished. The mutex prevents a new worker from being added while the
// wait is in progress.
func WaitForAsyncClipboard() {
	asyncClipboardMu.Lock()
	defer asyncClipboardMu.Unlock()
	asyncClipboardWG.Wait()
}

// TrackClipboardRead registers a clipboard reader before starting its worker.
// The returned function releases it after its UI completion has been posted.
func TrackClipboardRead() func() {
	asyncClipboardMu.Lock()
	asyncClipboardWG.Add(1)
	asyncClipboardMu.Unlock()
	return asyncClipboardWG.Done
}
