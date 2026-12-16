package dialog

import (
	"testing"
	"time"

	"github.com/unxed/f4/vfs"
	"github.com/unxed/vtinput"
	"github.com/unxed/vtui"
)

// findMTimeEdit returns the M-Time field whose text matches the dialog format.
func findMTimeEdit(t *testing.T, dlg vtui.UIElement, item vfs.VFSItem) *attributesTimeEdit {
	t.Helper()
	want := item.MTime.Format(attributesTimeFormat)
	var found *attributesTimeEdit
	walkUI(dlg, func(el vtui.UIElement) bool {
		if e, ok := el.(*attributesTimeEdit); ok && e.GetText() == want {
			found = e
		}
		return true
	})
	if found == nil {
		t.Fatal("could not find the M-Time edit field")
	}
	return found
}

func TestAttributesTimeEditDoesNotSelectWholeValueInitially(t *testing.T) {
	value := "04.03.2021 05:06:07"
	edit := newAttributesTimeEdit(value)

	if got := edit.CursorPos(); got != 0 {
		t.Fatalf("initial cursor position = %d, want 0", got)
	}
	edit.ProcessKey(&vtinput.InputEvent{Type: vtinput.KeyEventType, KeyDown: true, Char: '9'})
	if got, want := edit.GetText(), "94.03.2021 05:06:07"; got != want {
		t.Errorf("typing at the initial cursor produced %q, want %q", got, want)
	}
	if got, want := edit.CursorPos(), 1; got != want {
		t.Errorf("cursor after digit = %d, want %d", got, want)
	}
	edit.ProcessKey(&vtinput.InputEvent{Type: vtinput.KeyEventType, KeyDown: true, VirtualKeyCode: vtinput.VK_RIGHT})
	if got, want := edit.CursorPos(), 3; got != want {
		t.Errorf("right arrow cursor = %d, want next date segment at %d", got, want)
	}
}

// f4 #1404: an unparseable date/time used to be silently dropped instead of
// applied — the dialog closed as if the click had done something, and
// nothing explained why the file's mtime never changed.
func TestAttributesDialog_UnixInvalidMTimeIsRejected(t *testing.T) {
	fm := vtui.FrameManager
	fm.Init(vtui.NewSilentScreenBuf())

	var called bool
	mockVFS := &mockMetadataVFS{
		VFS: vfs.NewOSVFS(t.TempDir()),
		onSetAttrPath: func(string, vfs.VFSItem) {
			called = true
		},
	}
	item := vfs.VFSItem{Name: "a.txt", UnixMode: 0644, MTime: time.Now()}

	ShowAttributesUnix(nil, mockVFS, "a.txt", item)
	dlg := fm.GetTopFrame().(vtui.Container)
	editMTime := findMTimeEdit(t, dlg.(vtui.UIElement), item)
	editMTime.SetText("not a date")

	var setButton *vtui.Button
	walkUI(dlg.(vtui.UIElement), func(el vtui.UIElement) bool {
		if b, ok := el.(*vtui.Button); ok && b.IsDefault {
			setButton = b
		}
		return true
	})
	if setButton == nil {
		t.Fatal("could not find the Set button")
	}

	setButton.OnClick()

	if called {
		t.Error("an invalid date must not reach SetAttributes")
	}
	if got := editMTime.GetText(); got != item.MTime.Format(attributesTimeFormat) {
		t.Errorf("invalid date left in the field: %q, want previous value %q", got, item.MTime.Format(attributesTimeFormat))
	}
	if dlg.(vtui.Frame).IsDone() {
		t.Error("the dialog closed on an invalid date instead of reporting the error")
	}
	if top := fm.GetTopFrame(); any(top) == any(dlg) {
		t.Error("no error dialog appeared over the attributes dialog")
	}
}
