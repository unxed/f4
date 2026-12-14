package panel

import (
	"context"
	"testing"
	"time"

	"github.com/unxed/f4/internal/plughost"
	"github.com/unxed/f4/internal/sysinfo"
	"github.com/unxed/f4/vfs"
	"github.com/unxed/vtinput"
	"github.com/unxed/vtui"
	"github.com/unxed/vtui/vreactive"
)

func isolateUSBEjectFrames(t *testing.T) {
	t.Helper()
	previous := vtui.FrameManager
	queue, animation := vreactive.GlobalUpdateQueue, vreactive.GlobalAnimationManager
	manager := vtui.NewFrameManager()
	vtui.FrameManager = manager
	t.Cleanup(func() {
		manager.Shutdown()
		vtui.FrameManager = previous
		vreactive.GlobalUpdateQueue, vreactive.GlobalAnimationManager = queue, animation
	})
}

func TestUSBEjectPickerDeleteChoosesHighlightedDevice(t *testing.T) {
	isolateUSBEjectFrames(t)
	_, originalMenu, _ := driveMenuSectionsSetup(t, nil)
	originalMenu.Close()
	frames := vtui.FrameManager
	pf := NewPanelsFrame()
	t.Cleanup(pf.Close)
	pf.ResizeConsole(80, 25)

	for _, tc := range []struct {
		name string
		row  int
		key  string
		want bool
	}{
		{name: "Delete selects peripheral", row: 3, key: "Del", want: true},
		{name: "keypad Delete selects storage", row: 0, key: "NumDel", want: true},
		{name: "Enter still selects storage", row: 0, key: "Enter", want: true},
		{name: "registered action selects storage", row: 0, want: true},
		{name: "separator", row: 1, key: "Del"},
		{name: "disabled device", row: 2, key: "Del"},
		{name: "modified key", row: 0, key: "ShiftDel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chosen := -1
			pf.ShowUSBEjectMenu("USB Eject", []vtui.MenuItem{
				{Text: "USB disk"}, {Text: "Other USB devices", Separator: true},
				{Text: "Unavailable", Disabled: true}, {Text: "Camera"},
			}, 0, func(row int) { chosen = row })
			deadline := time.After(3 * time.Second)
			for {
				if menu, ok := frames.GetTopFrame().(*menuKeyLabelsFrame); ok && !menu.IsDone() {
					t.Cleanup(func() {
						menu.Close()
						frames.RemoveFrame(menu)
					})
					if IsPluginMenuFrame(menu) {
						t.Fatal("USB picker was mistaken for the F11 plugin list")
					}
					menu.SelectPos = tc.row
					if tc.key == "" {
						if !PressUSBEjectMenuDelete() {
							t.Fatal("registered Delete action did not run")
						}
					} else {
						menu.ProcessKey(nativeKeyEvent(tc.key))
					}
					if tc.want && chosen != tc.row || !tc.want && chosen != -1 {
						t.Fatalf("selected row %d with %q, want activation %v for row %d", chosen, tc.key, tc.want, tc.row)
					}
					return
				}
				select {
				case task := <-frames.TaskChan:
					task()
				case <-deadline:
					t.Fatal("USB eject picker did not open")
				}
			}
		})
	}
}

func TestUSBEjectConfirmationButtonOrderAndEscape(t *testing.T) {
	isolateUSBEjectFrames(t)
	pf, menu, _ := driveMenuSectionsSetup(t, nil)
	menu.Close()
	for _, key := range []string{"Esc", "Enter", "click"} {
		var confirmed, called bool
		pf.ConfirmUSBEject("USB Eject", "Eject USB disk?", func(result bool) { called, confirmed = true, result })
		deadline := time.After(3 * time.Second)
		var question *vtui.Window
		for question == nil {
			select {
			case task := <-vtui.FrameManager.TaskChan:
				task()
				if dlg, ok := vtui.FrameManager.GetTopFrame().(*vtui.Window); ok && !dlg.IsDone() {
					question = dlg
				}
			case <-deadline:
				t.Fatal("confirmation did not open")
			}
		}

		var buttons []*vtui.Button
		for _, child := range question.GetChildren() {
			if button, ok := child.(*vtui.Button); ok {
				buttons = append(buttons, button)
			}
		}
		ejectCaption, _, _ := vtui.ParseAmpersandString(vtui.Msg("USBEject.Eject"))
		cancelCaption, _, _ := vtui.ParseAmpersandString(vtui.Msg("vtui.Cancel"))
		if len(buttons) != 2 || buttons[0].GetCaption() != ejectCaption ||
			buttons[1].GetCaption() != cancelCaption || question.GetFocusedItem() != buttons[1] ||
			!buttons[1].IsEnterDefault() || buttons[0].IsEnterDefault() {
			t.Fatal("expected Eject then Cancel, with Cancel focused and default")
		}
		if key == "click" {
			buttons[0].OnClick()
		} else {
			question.ProcessKey(nativeKeyEvent(key))
		}
		for !called {
			select {
			case task := <-vtui.FrameManager.TaskChan:
				task()
			case <-deadline:
				t.Fatalf("confirmation did not complete after %s", key)
			}
		}
		if confirmed != (key == "click") {
			t.Fatalf("%s reported %v", key, confirmed)
		}
		vtui.FrameManager.RemoveFrame(question)
	}
}

func TestDriveMenuDeleteInvokesEjectForSelectedVolume(t *testing.T) {
	isolateUSBEjectFrames(t)
	first, second := t.TempDir(), t.TempDir()
	driveList := driveMenuPlatformDrives
	t.Cleanup(func() { driveMenuPlatformDrives = driveList })
	driveMenuPlatformDrives = func() []sysinfo.DriveEntry {
		return []sysinfo.DriveEntry{{Name: "Local disk"}, {Name: "First USB", InfoPath: first}, {Name: "Second USB", InfoPath: second}}
	}
	var calls []string
	var cancelled bool
	target := func(id string) vfs.DriveEjectTarget {
		return vfs.DriveEjectTarget{Identity: id, Eject: func(app vfs.App, _ func() func()) {
			calls = append(calls, id)
			app.(vfs.USBEjectMenuHost).ConfirmUSBEject("USB Eject", "Eject USB disk?", func(approved bool) {
				cancelled = !approved
			})
		}}
	}
	reg, err := plughost.RegisterDriveEjectProvider(func(context.Context) (map[string]vfs.DriveEjectTarget, error) {
		return map[string]vfs.DriveEjectTarget{first: target("first"), second: target("second")}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reg.Unregister)
	pf, menu, _ := driveMenuSectionsSetup(t, nil)
	frames := vtui.FrameManager
	menu.Close()
	frames.RemoveFrame(frames.GetTopFrame())
	frames.Push(pf)

	del := &vtinput.InputEvent{Type: vtinput.KeyEventType, KeyDown: true, VirtualKeyCode: vtinput.VK_DELETE}
	for side := range 2 {
		pf.ShowDriveMenu(side)
		frame := frames.GetTopFrame().(*DriveMenuFrame)
		menu := frame.VMenu
		menu.SetSelectPos(0)
		frame.ProcessKey(del)
		if len(calls) != side {
			t.Fatal("Del on a local disk called the eject provider")
		}
		row := 2 - side
		menu.SetSelectPos(row)
		cancelled = false
		deadline := time.Now().Add(3 * time.Second)
		for len(calls) == side && time.Now().Before(deadline) {
			drainDriveMenuTasks()
			frame.ProcessKey(del)
			if len(calls) == side {
				time.Sleep(time.Millisecond)
			}
		}
		if len(calls) != side+1 {
			t.Fatal("Del on a USB volume did not call the eject provider")
		}
		timeout := time.After(3 * time.Second)
		var question *vtui.Window
		for question == nil {
			select {
			case task := <-frames.TaskChan:
				task()
				question, _ = frames.GetTopFrame().(*vtui.Window)
			case <-timeout:
				t.Fatal("confirmation did not open")
			}
		}
		if menu.IsDone() || !hasDriveMenu(frames.GetActiveFrames(frames.ActiveIdx), menu) {
			t.Fatal("expected the confirmation above the original Drive menu")
		}
		question.ProcessKey(nativeKeyEvent("Esc"))
		frames.RemoveFrame(question)
		for !cancelled {
			select {
			case task := <-frames.TaskChan:
				task()
			case <-timeout:
				t.Fatal("Esc did not cancel confirmation")
			}
		}
		if frames.GetTopFrame() != frame || menu.IsDone() || menu.SelectPos != row {
			t.Fatalf("after Esc, top = %T, original menu = %t, closed = %t, row = %d, want %d",
				frames.GetTopFrame(), frames.GetTopFrame() == frame, menu.IsDone(), menu.SelectPos, row)
		}
		menu.Close()
		frames.RemoveFrame(frame)
	}
	if calls[0] != "second" || calls[1] != "first" {
		t.Fatalf("eject targets in order = %v", calls)
	}
}
