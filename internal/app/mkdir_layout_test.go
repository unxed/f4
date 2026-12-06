package app

import (
	"bytes"
	"strings"
	"testing"

	"github.com/unxed/f4/internal/dialog"
	"github.com/unxed/f4/internal/history"
	"github.com/unxed/f4/internal/panel"
	"github.com/unxed/f4/internal/testutil"
	"github.com/unxed/f4/internal/theme"
	"github.com/unxed/vtui"
)

func TestMkDirDialogLayoutFollowsScreenWidth(t *testing.T) {
	t.Cleanup(testutil.SwapFrameManager(t))
	screen := vtui.NewSilentScreenBuf()
	screen.AllocBuf(80, 25)
	vtui.FrameManager.Init(screen)
	theme.SetDefaultF4Palette()
	useStubHistory(t)

	pf := panel.NewPanelsFrame()
	defer pf.Close()
	pf.ResizeConsole(80, 25)
	actionMkDir(pf)
	dlg, ok := vtui.FrameManager.GetTopFrame().(*dialog.FileDialog)
	if !ok {
		t.Fatalf("F7 dialog = %T, want *dialog.FileDialog", vtui.FrameManager.GetTopFrame())
	}
	defer vtui.FrameManager.Pop()
	edit := findHistoryEdit(t, dlg, history.NewFolderHistoryID)
	if dlg.WheelHistory != edit || !edit.ShowHistoryButton {
		t.Fatal("resizing the F7 dialog must keep its history field wired")
	}

	for _, size := range [][2]int{{80, 25}, {120, 35}, {60, 25}, {80, 25}} {
		dlg.ResizeConsole(size[0], size[1])
		x1, y1, x2, y2 := dlg.GetPosition()
		width := max(40, size[0]/2)
		if width > size[0] {
			width = size[0]
		}
		if x2-x1+1 != width || x1 != (size[0]-width)/2 {
			t.Errorf("dialog at screen %dx%d is [%d..%d], want centered width %d", size[0], size[1], x1, x2, width)
		}
		if y2-y1+1 != 14 {
			t.Errorf("dialog height = %d, want height 14 to keep the mode popup above the buttons", y2-y1+1)
		}
		ex1, _, ex2, _ := edit.GetPosition()
		if ex1 != x1+2 || ex2 != x2-2 {
			t.Errorf("name field [%d..%d] does not fill dialog [%d..%d]", ex1, ex2, x1, x2)
		}
	}
}

func TestMkDirDialogMatchesCompactFileDialogLayout(t *testing.T) {
	t.Cleanup(testutil.SwapFrameManager(t))
	screen := vtui.NewSilentScreenBuf()
	screen.AllocBuf(80, 25)
	vtui.FrameManager.Init(screen)
	theme.SetDefaultF4Palette()
	useStubHistory(t)

	pf := panel.NewPanelsFrame()
	defer pf.Close()
	pf.ResizeConsole(80, 25)
	actionMkDir(pf)
	dlg, ok := vtui.FrameManager.GetTopFrame().(*dialog.FileDialog)
	if !ok {
		t.Fatalf("F7 dialog = %T, want *dialog.FileDialog", vtui.FrameManager.GetTopFrame())
	}
	t.Cleanup(func() { vtui.FrameManager.Pop() })
	dlg.Show(screen)
	var dump bytes.Buffer
	screen.Dump(&dump)
	lines := strings.Split(dump.String(), "\n")
	var rows []string
	for y := dlg.Y1; y <= dlg.Y2; y++ {
		cells := []rune(lines[2+y])
		rows = append(rows, string(cells[dlg.X1:dlg.X2+1]))
	}
	if !strings.Contains(rows[0], "Make folder") {
		t.Errorf("title row = %q, want Make folder", rows[0])
	}
	if !strings.Contains(rows[2], "Create the folder:") || !strings.Contains(rows[3], "↓") || !strings.Contains(rows[5], "Queue") {
		t.Errorf("prompt, name field, and mode should be compact and ordered:\n%s", strings.Join(rows, "\n"))
	}
	if strings.TrimSpace(strings.Trim(rows[4], "║")) != "" {
		t.Errorf("expected one blank row between the name and mode:\n%s", strings.Join(rows, "\n"))
	}
	if !isRuleRow(rows[6]) || !strings.Contains(rows[11], "Ok") || !strings.Contains(rows[11], "Cancel") {
		t.Errorf("rule should immediately follow the mode and buttons should sit on the bottom interior row:\n%s", strings.Join(rows, "\n"))
	}
}
