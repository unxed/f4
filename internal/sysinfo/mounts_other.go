//go:build !linux && !windows

package sysinfo

// MountEntry describes a mounted filesystem.
type MountEntry struct {
	Device     string
	MountPoint string
	FSType     string
}

// UserMounts implements the Linux mount-manager hook on other systems.
// macOS exposes local volumes separately through DarwinMounts.
func UserMounts() []MountEntry { return nil }
