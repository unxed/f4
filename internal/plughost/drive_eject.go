package plughost

import (
	"errors"
	"sync"

	"github.com/unxed/f4/vfs"
)

var driveEject struct {
	sync.Mutex
	current *driveEjectRegistration
}

type driveEjectRegistration struct {
	provider vfs.DriveEjectProvider
}

func RegisterDriveEjectProvider(provider vfs.DriveEjectProvider) (vfs.Registration, error) {
	driveEject.Lock()
	defer driveEject.Unlock()
	if provider == nil || driveEject.current != nil {
		return nil, errors.New("invalid or duplicate drive eject provider")
	}
	entry := &driveEjectRegistration{provider: provider}
	driveEject.current = entry
	return entry, nil
}

func (entry *driveEjectRegistration) Unregister() {
	driveEject.Lock()
	defer driveEject.Unlock()
	if driveEject.current == entry {
		driveEject.current = nil
	}
}

func DriveEjectProvider() vfs.DriveEjectProvider {
	driveEject.Lock()
	defer driveEject.Unlock()
	if driveEject.current == nil {
		return nil
	}
	return driveEject.current.provider
}
