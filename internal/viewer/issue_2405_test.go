package viewer

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/unxed/f4/vfs"
	"github.com/unxed/vtinput"
	"github.com/unxed/vtui"
)

func TestIssue2405LogCanJumpToEnd(t *testing.T) {
	data, err := os.ReadFile("testdata/issue-2405-alternatives.log.1")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "alternatives.log.1")
	// #nosec G703 -- path is created inside this test's isolated temp directory.
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	scr := vtui.NewSilentScreenBuf()
	scr.AllocBuf(80, 9)
	vtui.FrameManager.Init(scr)
	backend, err := NewViewerBackend(context.Background(), vfs.NewOSVFS(t.TempDir()), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = backend.Close() }()

	const contentRows = 8
	view := &ViewerView{Backend: backend, WrapMode: false}
	view.SetPosition(0, 0, 79, contentRows)
	view.jumpToEnd()

	// The attached log has a trailing newline. End should show its final eight
	// text rows, not the empty row after that newline.
	end := len(data)
	if end > 0 && data[end-1] == '\n' {
		end--
	}
	wantOffset := int64(0)
	remaining := contentRows
	for i := end - 1; i >= 0; i-- {
		if data[i] == '\n' {
			remaining--
			if remaining == 0 {
				wantOffset = int64(i + 1)
				break
			}
		}
	}
	lastLine := bytes.TrimSuffix(data, []byte{'\n'})
	lastLine = lastLine[bytes.LastIndexByte(lastLine, '\n')+1:]
	if len(lastLine) > 24 {
		lastLine = lastLine[:24]
	}

	deadline := time.Now().Add(5 * time.Second)
	for view.Busy || view.TopOffset != wantOffset || !screenContains(scr, string(lastLine)) {
		view.renderText(scr, 80, contentRows)
		if !view.Busy && view.TopOffset == wantOffset && screenContains(scr, string(lastLine)) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("End did not show the fixture tail: offset=%d, want %d", view.TopOffset, wantOffset)
		}
		select {
		case task := <-vtui.FrameManager.TaskChan:
			task()
		case <-time.After(10 * time.Millisecond):
		}
	}

	// The reporter also observed that a single PgUp from EOF took several
	// PgDn presses to get back. Exercise the actual key path against the same
	// fixture, not only jumpToEnd directly.
	if !view.ProcessKey(&vtinput.InputEvent{KeyDown: true, VirtualKeyCode: vtinput.VK_PRIOR}) {
		t.Fatal("viewer did not handle PgUp")
	}
	deadline = time.Now().Add(5 * time.Second)
	for view.Busy {
		if time.Now().After(deadline) {
			t.Fatal("PgUp did not finish moving to the previous page")
		}
		select {
		case task := <-vtui.FrameManager.TaskChan:
			task()
		case <-time.After(10 * time.Millisecond):
		}
	}
	if view.TopOffset >= wantOffset {
		t.Fatalf("PgUp moved to %d, want an offset before EOF %d", view.TopOffset, wantOffset)
	}
	if !view.ProcessKey(&vtinput.InputEvent{KeyDown: true, VirtualKeyCode: vtinput.VK_NEXT}) {
		t.Fatal("viewer did not handle PgDn")
	}
	if view.TopOffset != wantOffset {
		t.Fatalf("one PgDn after PgUp moved to %d, want EOF offset %d", view.TopOffset, wantOffset)
	}
}
