package usbeject

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/windows"
)

func windowsSystemVolume() (string, error) {
	dir, err := windows.GetWindowsDirectory()
	if err != nil {
		return "", err
	}
	ptr, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return "", err
	}
	var root, name [windows.MAX_PATH]uint16
	if err := windows.GetVolumePathName(ptr, &root[0], uint32(len(root))); err != nil {
		return "", err
	}
	if err := windows.GetVolumeNameForVolumeMountPoint(&root[0], &name[0], uint32(len(name))); err != nil {
		return "", err
	}
	return windows.UTF16ToString(name[:]), nil
}

func (i windowsInventory) addVolumes(ctx context.Context) error {
	system, err := windowsSystemVolume()
	if err != nil {
		return fmt.Errorf("identify Windows system volume: %w", err)
	}
	var name [windows.MAX_PATH]uint16
	handle, err := windows.FindFirstVolume(&name[0], uint32(len(name)))
	if err != nil {
		return err
	}
	defer func() { _ = windows.FindVolumeClose(handle) }()
	foundSystem := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		id := windows.UTF16ToString(name[:])
		isSystem := strings.EqualFold(id, system)
		if err := i.addVolume(id, isSystem); err != nil {
			return err
		}
		foundSystem = foundSystem || isSystem
		err := windows.FindNextVolume(handle, &name[0], uint32(len(name)))
		if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
			break
		}
		if err != nil {
			return err
		}
	}
	if !foundSystem {
		return errors.New("Windows system volume changed during enumeration")
	}
	return nil
}

func (i windowsInventory) addVolume(id string, system bool) error {
	disks, err := volumeDisks(strings.TrimSuffix(id, "\\"))
	if err != nil {
		if !system && (errors.Is(err, windows.ERROR_NOT_READY) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) ||
			errors.Is(err, windows.ERROR_INVALID_FUNCTION)) {
			return nil // No disk media (for example an empty optical drive).
		}
		return fmt.Errorf("map volume %s to its disks: %w", id, err)
	}
	root := i.disks[disks[0]]
	for _, disk := range disks {
		node := i.disks[disk]
		if node != nil && (system || node != root) {
			node.blocked = true
		}
		if node != root && root != nil {
			root.blocked = true
		}
	}
	if root == nil || root.blocked {
		return nil
	}
	paths, err := volumePaths(id)
	if err != nil {
		root.blocked = true
		return nil
	}
	if len(paths) == 0 {
		paths = []string{""}
	}
	for _, path := range paths {
		root.Volumes = append(root.Volumes, volume{ID: id, Path: path})
	}
	return nil
}

func volumeDisks(path string) ([]uint32, error) {
	handle, err := openDevice(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	capacity := uint32(16)
	data := make([]byte, 8+24*capacity)
	for {
		var size uint32
		err := windows.DeviceIoControl(handle, volumeDiskExtents, nil, 0, &data[0], 8+24*capacity, &size, nil)
		switch {
		case err == nil:
			if size > 8+24*capacity {
				return nil, errors.New("invalid Windows disk extent length")
			}
			return parseDiskExtents(data[:size])
		case errors.Is(err, windows.ERROR_MORE_DATA):
			count := binary.LittleEndian.Uint32(data[:4])
			if count <= capacity || count > 4096 {
				return nil, err
			}
			capacity = count
			data = make([]byte, 8+24*capacity)
		case errors.Is(err, windows.ERROR_INVALID_FUNCTION), errors.Is(err, windows.ERROR_NOT_SUPPORTED):
			number, err := queryDiskNumber(handle)
			if err != nil {
				return nil, err
			}
			return []uint32{number}, nil
		default:
			return nil, err
		}
	}
}

func parseDiskExtents(data []byte) ([]uint32, error) {
	// In the Win32 ABI DISK_EXTENT starts with a DWORD and aligns its two
	// LARGE_INTEGER fields to eight bytes, including in 32-bit callers.
	if len(data) < 8 {
		return nil, errors.New("short Windows disk extent data")
	}
	count := binary.LittleEndian.Uint32(data[:4])
	if count == 0 || uint64(count) > uint64((len(data)-8)/24) {
		return nil, errors.New("invalid Windows disk extent count")
	}
	disks := make([]uint32, 0, count)
	for j := range count {
		disks = append(disks, binary.LittleEndian.Uint32(data[8+uint64(j)*24:]))
	}
	return disks, nil
}

func volumePaths(id string) ([]string, error) {
	ptr, err := windows.UTF16PtrFromString(id)
	if err != nil {
		return nil, err
	}
	capacity := uint32(512)
	buffer := make([]uint16, capacity)
	var size uint32
	for {
		err = windows.GetVolumePathNamesForVolumeName(ptr, &buffer[0], capacity, &size)
		if errors.Is(err, windows.ERROR_MORE_DATA) && size > capacity && size <= 1<<20 {
			capacity = size
			buffer = make([]uint16, capacity)
			continue
		}
		break
	}
	if err != nil {
		return nil, err
	}
	var paths []string
	for first := 0; first < len(buffer) && buffer[first] != 0; {
		last := first
		for last < len(buffer) && buffer[last] != 0 {
			last++
		}
		path := windows.UTF16ToString(buffer[first:last])
		// The native Drive menu spells drive letters in uppercase.
		if len(path) == 3 && path[1:] == ":\\" {
			path = strings.ToUpper(path)
		}
		paths = append(paths, path)
		first = last + 1
	}
	return paths, nil
}
