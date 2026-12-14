package vfs

import (
	"context"

	"github.com/unxed/vtui"
)

// DriveEjectTarget binds an eligible local mount path to the device discovered
// there. Eject must revalidate that device before asking the OS to remove it.
// BeforeEject runs only after confirmation and may return a completion hook.
type DriveEjectTarget struct {
	Identity string
	Eject    func(app App, beforeEject func() (afterEject func()))
}

type DriveEjectProvider func(context.Context) (map[string]DriveEjectTarget, error)

type DriveEjectContributionHost interface {
	RegisterDriveEjectProvider(DriveEjectProvider) (Registration, error)
}

// USBEjectMenuHost opens a device picker where Del selects the highlighted device.
type USBEjectMenuHost interface {
	ShowUSBEjectMenu(title string, items []vtui.MenuItem, selected int, onChoose func(int))
	ConfirmUSBEject(title, message string, onResult func(bool))
}
