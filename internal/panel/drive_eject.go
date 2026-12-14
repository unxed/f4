package panel

import (
	"context"
	"maps"
	"sync/atomic"
	"time"

	"github.com/unxed/f4/internal/plughost"
	"github.com/unxed/f4/vfs"
	"github.com/unxed/vtui"
)

// ConfirmUSBEject shows the primary action first and makes Cancel the default.
func (pf *PanelsFrame) ConfirmUSBEject(title, message string, onResult func(bool)) {
	frames := vtui.FrameManager
	frames.PostTask(func() {
		dialog := vtui.ShowMessageOnEx(pf, title, message,
			[]string{vtui.Msg("USBEject.Eject"), vtui.Msg("vtui.Cancel")}, vtui.MessageInfo)
		children := dialog.GetChildren()
		if cancel, ok := children[len(children)-1].(*vtui.Button); ok {
			cancel.IsDefault = true
			dialog.SetFocusedItem(cancel)
		}
		dialog.OnResult = func(code int) {
			dialog.OnResult = nil
			frames.PostTask(func() { onResult(code == 0) })
		}
	})
}

func usbEjectMenuCanChoose(menu *vtui.VMenu) bool {
	row := menu.SelectPos
	if menu.IsDone() || row < 0 || row >= len(menu.Items) {
		return false
	}
	item := menu.Items[row]
	return !item.Separator && !item.Disabled
}

func usbEjectMenu() *menuKeyLabelsFrame {
	if vtui.FrameManager == nil {
		return nil
	}
	menu, _ := vtui.FrameManager.GetTopFrame().(*menuKeyLabelsFrame)
	if menu != nil && menu.usbEject && usbEjectMenuCanChoose(menu.VMenu) {
		return menu
	}
	return nil
}

// PressUSBEjectMenuDelete selects the highlighted device and opens confirmation.
func PressUSBEjectMenuDelete() bool {
	menu := usbEjectMenu()
	return menu != nil && menu.ProcessKey(nativeKeyEvent("Del"))
}

// Read eligibility off the UI goroutine and publish it only to the same menu.
func watchDriveEjectTargets(menu *vtui.VMenu, hasVolumeRows bool, publish func(map[string]vfs.DriveEjectTarget)) {
	frames := vtui.FrameManager
	provider := plughost.DriveEjectProvider()
	if frames == nil || provider == nil || !hasVolumeRows {
		return
	}
	var stopped atomic.Bool
	var previous map[string]vfs.DriveEjectTarget
	go func() {
		for !stopped.Load() && !frames.IsShutdown() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			targets, _ := provider(ctx)
			cancel()
			frames.PostTask(func() {
				if menu.IsDone() || !hasDriveMenu(frames.GetActiveFrames(frames.ActiveIdx), menu) {
					stopped.Store(true)
					return
				}
				changed := !maps.EqualFunc(previous, targets, func(a, b vfs.DriveEjectTarget) bool {
					return a.Identity == b.Identity
				})
				previous = targets
				publish(targets)
				if changed {
					frames.HardRefresh()
				}
			})
			time.Sleep(2 * time.Second)
		}
	}()
}

func hasDriveMenu(frames []vtui.Frame, menu *vtui.VMenu) bool {
	for _, frame := range frames {
		if drive, ok := frame.(*DriveMenuFrame); ok && drive.VMenu == menu {
			return true
		}
	}
	return false
}
