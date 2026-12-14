package sysinfo

import (
	"fmt"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/unxed/f4/vfs"
	"golang.org/x/sys/unix"
)

// DarwinMounts returns a snapshot of the mounted filesystems on macOS.
func DarwinMounts() ([]MountEntry, error) {
	count, err := syscall.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return nil, err
	}
	for range 3 {
		stats := make([]syscall.Statfs_t, count+16)
		count, err = syscall.Getfsstat(stats, unix.MNT_NOWAIT)
		if err != nil {
			return nil, err
		}
		if count >= len(stats) {
			continue
		}
		mounts := make([]MountEntry, 0, count)
		for _, stat := range stats[:count] {
			mounts = append(mounts, MountEntry{
				Device:     int8SliceToString(stat.Mntfromname[:]),
				MountPoint: int8SliceToString(stat.Mntonname[:]),
				FSType:     int8SliceToString(stat.Fstypename[:]),
			})
		}
		return mounts, nil
	}
	return nil, fmt.Errorf("macOS mount list kept changing")
}

func platformVolumeDrives() []DriveEntry {
	mounts, _ := DarwinMounts()
	return darwinVolumeDrives(mounts)
}

func darwinVolumeDrives(mounts []MountEntry) []DriveEntry {
	var drives []DriveEntry
	for _, mount := range mounts {
		path := mount.MountPoint
		if filepath.Dir(path) != "/Volumes" || !strings.HasPrefix(mount.Device, "/dev/disk") {
			continue
		}
		drives = append(drives, DriveEntry{
			Name:     fmt.Sprintf("%s (%s)", filepath.Base(path), mount.Device),
			InfoPath: path,
			Factory:  func() vfs.VFS { return vfs.NewOSVFS(path) },
		})
	}
	return drives
}
