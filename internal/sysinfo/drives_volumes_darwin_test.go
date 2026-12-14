package sysinfo

import "testing"

func TestDarwinVolumeDrivesExposeMountedDisksForEject(t *testing.T) {
	drives := darwinVolumeDrives([]MountEntry{
		{Device: "/dev/disk1s2", MountPoint: "/"},
		{Device: "/dev/disk4s1", MountPoint: "/Volumes/USB disk"},
		{Device: "//server/share", MountPoint: "/Volumes/Network"},
		{Device: "/dev/disk5s1", MountPoint: "/Volumes/USB disk/nested"},
	})
	if len(drives) != 1 || drives[0].InfoPath != "/Volumes/USB disk" ||
		drives[0].UnmountDevice != "" || drives[0].Factory == nil {
		t.Fatalf("mounted disk rows = %+v", drives)
	}
}
