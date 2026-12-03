package terminal

import (
	"testing"
	"time"
)

// swapClipboardWriter replaces what SetClipboardAsync runs and puts the
// writer and the inline switch back when the test ends.
func swapClipboardWriter(t *testing.T, writer func(string)) {
	t.Helper()
	oldWriter, oldInline := writeClipboard, clipboardWritesInline.Load()
	writeClipboard = writer
	t.Cleanup(func() {
		WaitForAsyncClipboard()
		writeClipboard = oldWriter
		clipboardWritesInline.Store(oldInline)
	})
}

// Inline, the write is done when SetClipboardAsync returns, on the caller's
// goroutine: a test binary that asks for it has no clipboard worker left to
// race with a later test's FrameManager swap.
func TestSetClipboardAsync_InlineWritesBeforeReturning(t *testing.T) {
	var written string // no lock: only the caller's goroutine may touch it
	swapClipboardWriter(t, func(text string) { written = text })
	WriteClipboardInline(true)

	SetClipboardAsync("copied")

	if written != "copied" {
		t.Fatalf("after SetClipboardAsync returned the writer had %q, want %q", written, "copied")
	}
}

// Without it the write stays off the caller's goroutine, which in f4 is the
// UI thread: a slow clipboard must not freeze the screen.
func TestSetClipboardAsync_WritesOffTheCallersGoroutine(t *testing.T) {
	release := make(chan struct{})
	written := make(chan string, 1)
	swapClipboardWriter(t, func(text string) {
		<-release
		written <- text
	})
	WriteClipboardInline(false)

	returned := make(chan struct{})
	go func() {
		SetClipboardAsync("copied")
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("SetClipboardAsync waited for the clipboard writer")
	}
	close(release)
	if got := <-written; got != "copied" {
		t.Errorf("the writer got %q, want %q", got, "copied")
	}
}
