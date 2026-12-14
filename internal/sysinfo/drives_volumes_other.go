//go:build !windows && !darwin

package sysinfo

func platformVolumeDrives() []DriveEntry { return nil }
