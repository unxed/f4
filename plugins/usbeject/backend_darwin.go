package usbeject

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"howett.net/plist"
)

type darwinBackend struct{}

func platformBackend() backend { return darwinBackend{} }

var wholeDiskID = regexp.MustCompile("^disk[0-9]+$")
var partitionID = regexp.MustCompile("^disk[0-9]+(s[0-9]+)*$")

type diskutilDisk struct {
	DeviceIdentifier string
	Content          string
	Partitions       []diskutilDisk
}

type diskutilInventory struct {
	AllDisksAndPartitions []diskutilDisk
}

type diskutilContainers struct {
	Containers []struct {
		ContainerReference string
		PhysicalStores     []diskutilDisk
		Volumes            []diskutilDisk
	}
}

type diskutilInfo struct {
	DeviceIdentifier string
	MediaName        string
	BusProtocol      string
	Internal         *bool
	Whole            bool
}

func readDiskutil(ctx context.Context, result any, args ...string) error {
	output, err := exec.CommandContext(ctx, "/usr/sbin/diskutil", args...).Output()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("diskutil %s: %w", strings.Join(args, " "), err)
	}
	if _, err := plist.Unmarshal(output, result); err != nil {
		return fmt.Errorf("decode diskutil %s: %w", args[0], err)
	}
	return nil
}

func (darwinBackend) list(ctx context.Context, _ bool) ([]device, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var physical diskutilInventory
	if err := readDiskutil(ctx, &physical, "list", "-plist", "external", "physical"); err != nil {
		return nil, err
	}
	if len(physical.AllDisksAndPartitions) == 0 {
		return nil, nil
	}

	api, err := diskArbitration()
	if err != nil {
		return nil, err
	}
	type candidate struct {
		disk diskutilDisk
		info diskutilInfo
		id   string
	}
	var candidates []candidate
	for _, disk := range physical.AllDisksAndPartitions {
		if !wholeDiskID.MatchString(disk.DeviceIdentifier) {
			continue
		}
		identity := api.identity(disk.DeviceIdentifier)
		if identity == "" {
			continue
		}
		var info diskutilInfo
		if err := readDiskutil(ctx, &info, "info", "-plist", disk.DeviceIdentifier); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue // Disk may have been unplugged during discovery.
		}
		if info.Internal == nil || *info.Internal || !info.Whole || info.DeviceIdentifier != disk.DeviceIdentifier ||
			!strings.EqualFold(info.BusProtocol, "USB") {
			continue
		}
		candidates = append(candidates, candidate{disk: disk, info: info, id: identity})
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	var containers diskutilContainers
	if err := readDiskutil(ctx, &containers, "apfs", "list", "-plist"); err != nil {
		return nil, err
	}
	mounts, err := darwinMountPaths()
	if err != nil {
		return nil, err
	}

	var devices []device
	for _, candidate := range candidates {
		volumes, ok := darwinVolumes(candidate.disk, containers, mounts)
		if !ok || api.identity(candidate.disk.DeviceIdentifier) != candidate.id {
			continue
		}
		devices = append(devices, device{
			ID: candidate.id, Address: candidate.disk.DeviceIdentifier, Name: candidate.info.MediaName,
			Storage: true, Volumes: volumes,
		})
	}
	return devices, nil
}

// darwinVolumes accepts ordinary partitions and APFS containers backed by a
// single physical store. A split container spans multiple eject targets.
func darwinVolumes(disk diskutilDisk, apfs diskutilContainers, mounts map[string][]string) ([]volume, bool) {
	ids := map[string]bool{disk.DeviceIdentifier: true}
	unresolvedAPFS := make(map[string]bool)
	for _, entry := range append([]diskutilDisk{disk}, disk.Partitions...) {
		if !belongsToDisk(entry.DeviceIdentifier, disk.DeviceIdentifier) {
			return nil, false
		}
		switch entry.Content {
		case "Apple_APFS":
			unresolvedAPFS[entry.DeviceIdentifier] = true
		case "Apple_CoreStorage", "Apple_RAID", "Apple_RAID_Offline":
			return nil, false
		}
		ids[entry.DeviceIdentifier] = true
	}

	roots := []string{disk.DeviceIdentifier}
	for _, container := range apfs.Containers {
		onDisk := slices.ContainsFunc(container.PhysicalStores, func(store diskutilDisk) bool {
			return belongsToDisk(store.DeviceIdentifier, disk.DeviceIdentifier)
		})
		if !onDisk {
			continue
		}
		if len(container.PhysicalStores) != 1 || !wholeDiskID.MatchString(container.ContainerReference) {
			return nil, false
		}
		root := container.ContainerReference
		roots = append(roots, root)
		delete(unresolvedAPFS, container.PhysicalStores[0].DeviceIdentifier)
		for _, v := range container.Volumes {
			if !belongsToDisk(v.DeviceIdentifier, root) {
				return nil, false
			}
			ids[v.DeviceIdentifier] = true
		}
	}
	if len(unresolvedAPFS) != 0 {
		return nil, false
	}

	var volumes []volume
	for id, paths := range mounts {
		if !slices.ContainsFunc(roots, func(root string) bool { return belongsToDisk(id, root) }) {
			continue
		}
		for _, path := range paths {
			if path == "/" || path == "/System/Volumes/Data" {
				return nil, false
			}
			volumes = append(volumes, volume{ID: id, Path: path})
		}
		delete(ids, id)
	}
	for id := range ids {
		// The whole-disk ID already identifies a device without mounted volumes.
		if id != disk.DeviceIdentifier {
			volumes = append(volumes, volume{ID: id})
		}
	}
	return volumes, true
}

func belongsToDisk(candidate, disk string) bool {
	return partitionID.MatchString(candidate) && (candidate == disk || strings.HasPrefix(candidate, disk+"s"))
}

func darwinMountPaths() (map[string][]string, error) {
	count, err := syscall.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 3; attempt++ {
		stats := make([]syscall.Statfs_t, count+16)
		count, err = syscall.Getfsstat(stats, unix.MNT_NOWAIT)
		if err != nil {
			return nil, err
		}
		if count >= len(stats) {
			continue
		}
		mounts := make(map[string][]string)
		for _, entry := range stats[:count] {
			source := darwinCString(entry.Mntfromname[:])
			id, ok := strings.CutPrefix(source, "/dev/")
			if ok && partitionID.MatchString(id) {
				mounts[id] = append(mounts[id], darwinCString(entry.Mntonname[:]))
			}
		}
		return mounts, nil
	}
	return nil, fmt.Errorf("macOS mount list kept changing")
}

func darwinCString(values []int8) string {
	str := make([]byte, 0, len(values))
	for _, v := range values {
		if v == 0 {
			break
		}
		str = append(str, byte(v)) // #nosec G115 -- preserve raw bytes of the C char buffer.
	}
	return string(str)
}

func (b darwinBackend) eject(ctx context.Context, d device) error {
	api, err := diskArbitration()
	if err != nil {
		return err
	}
	return api.eject(ctx, b, d)
}
