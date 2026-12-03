package viewer

import (
	"context"
	"testing"

	"github.com/unxed/f4/internal/testutil"
	"github.com/unxed/f4/vfs"
	"github.com/unxed/vtinput"
)

func selectionTestViewer(data []byte) *ViewerView {
	ctx, cancel := context.WithCancel(context.Background())
	return &ViewerView{Backend: &ViewerBackend{
		File:      &vfs.MemoryReadAtCloser{Data: data},
		size:      int64(len(data)),
		cacheData: data,
		ctx:       ctx,
		cancelCtx: cancel,
	}, WrapMode: true}
}

func TestViewerSelectionStopsOnHoverAfterMouseRelease(t *testing.T) {
	t.Cleanup(testutil.SwapFrameManager(t))
	vv := selectionTestViewer([]byte("first\nsecond\nthird\n"))
	defer func() { _ = vv.Backend.Close() }()
	vv.SetPosition(0, 0, 8, 2)
	vv.lineOffsets = []int64{0, 6}
	vv.selectionActive = true
	vv.selectionDragging = true
	vv.selectionAnchor = 1
	vv.selectionCurrent = 2

	if !vv.ProcessMouse(&vtinput.InputEvent{
		Type:            vtinput.MouseEventType,
		MouseEventFlags: vtinput.MouseMoved,
		MouseX:          3,
		MouseY:          3,
	}) {
		t.Fatal("hover after release should be consumed while ending the drag")
	}
	if vv.selectionDragging {
		t.Fatal("hover after release left the mouse selection active")
	}
	if vv.TopOffset != 0 {
		t.Fatalf("hover after release autoscrolled to %d, want 0", vv.TopOffset)
	}
	if vv.selectionCurrent != 2 {
		t.Fatalf("hover after release moved selection endpoint to %d, want 2", vv.selectionCurrent)
	}
}

func TestViewerSelectionExtendsAndCopiesAcrossScrolledRows(t *testing.T) {
	data := []byte("0123456789\nabcdefghij\nklmnopqrst\n")
	vv := selectionTestViewer(data)
	defer func() { _ = vv.Backend.Close() }()
	vv.SetPosition(0, 0, 8, 2)
	vv.lineOffsets = []int64{0, 11}
	vv.selectionActive = true
	vv.selectionDragging = true
	vv.selectionAnchor = 1

	vv.updateMouseSelection(3, 3) // drag below the viewport
	if vv.TopOffset != 11 {
		t.Fatalf("autoscroll TopOffset = %d, want 11", vv.TopOffset)
	}
	if vv.selectionAnchor != 1 {
		t.Fatalf("drag changed anchor to %d, want 1", vv.selectionAnchor)
	}
	if got, want := vv.SelectedText(), "123456789\nabcd"; got != want {
		t.Fatalf("selected text = %q, want %q", got, want)
	}
}

func TestViewerSelectionStopsAtFileBounds(t *testing.T) {
	vv := selectionTestViewer([]byte("abc\n"))
	defer func() { _ = vv.Backend.Close() }()
	vv.selectionActive = true
	vv.selectionAnchor = 1
	vv.selectionCurrent = 100
	if got, want := vv.SelectedText(), "bc\n"; got != want {
		t.Fatalf("selected text at EOF = %q, want %q", got, want)
	}
}
