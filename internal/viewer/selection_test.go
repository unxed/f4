package viewer

import (
	"context"
	"testing"

	"github.com/unxed/f4/vfs"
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
