package usbeject

import (
	"slices"
	"testing"

	"howett.net/plist"
)

func TestDarwinVolumesResolvesAPFSAndExcludesBootDisk(t *testing.T) {
	physical := diskutilDisk{DeviceIdentifier: "disk4", Partitions: []diskutilDisk{
		{DeviceIdentifier: "disk4s1", Content: "EFI"},
		{DeviceIdentifier: "disk4s2", Content: "Apple_APFS"},
	}}
	data, err := plist.Marshal(map[string]any{"Containers": []map[string]any{{
		"ContainerReference": "disk5",
		"PhysicalStores":     []diskutilDisk{{DeviceIdentifier: "disk4s2"}},
		"Volumes":            []diskutilDisk{{DeviceIdentifier: "disk5s1"}, {DeviceIdentifier: "disk5s2"}},
	}}}, plist.XMLFormat)
	if err != nil {
		t.Fatal(err)
	}
	var containers diskutilContainers
	if _, err := plist.Unmarshal(data, &containers); err != nil {
		t.Fatal(err)
	}
	mounts := map[string][]string{"disk5s1": {"/Volumes/USB"}, "disk5s2": {"/Volumes/Backup"}, "disk40s1": {"/Volumes/Unrelated"}}
	volumes, ok := darwinVolumes(physical, containers, mounts)
	want := []volume{{ID: "disk4s1"}, {ID: "disk4s2"}, {ID: "disk5s1", Path: "/Volumes/USB"}, {ID: "disk5s2", Path: "/Volumes/Backup"}}
	if !ok || !sameVolumes(volumes, want) {
		t.Fatalf("APFS volumes = %+v, eligible = %v", volumes, ok)
	}
	mounts["disk5s1s1"] = []string{"/"}
	if _, ok := darwinVolumes(physical, containers, mounts); ok {
		t.Fatal("accepted the boot disk behind an APFS snapshot")
	}
	delete(mounts, "disk5s1s1")
	container := &containers.Containers[0]
	container.PhysicalStores = slices.Concat(container.PhysicalStores, []diskutilDisk{{DeviceIdentifier: "disk9s2"}})
	if _, ok := darwinVolumes(physical, containers, mounts); ok {
		t.Fatal("accepted a disk with a split APFS container")
	}
}
