package usbeject

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"unsafe"

	"github.com/unxed/f4/vfs/hostmode"
	"golang.org/x/sys/windows"
)

type windowsBackend struct{}

func platformBackend() backend {
	if hostmode.Posix() {
		return nil
	}
	return windowsBackend{}
}

var (
	cfgmgr         = windows.NewLazySystemDLL("cfgmgr32.dll")
	cmParent       = cfgmgr.NewProc("CM_Get_Parent")
	cmProperty     = cfgmgr.NewProc("CM_Get_DevNode_PropertyW")
	cmLocate       = cfgmgr.NewProc("CM_Locate_DevNodeW")
	cmEject        = cfgmgr.NewProc("CM_Request_Device_EjectW")
	diskClass      = windows.GUID{Data1: 0x4d36e967, Data2: 0xe325, Data3: 0x11ce, Data4: [8]byte{0xbf, 0xc1, 0x08, 0x00, 0x2b, 0xe1, 0x03, 0x18}}
	diskInterface  = windows.GUID{Data1: 0x53f56307, Data2: 0xb6bf, Data3: 0x11d0, Data4: [8]byte{0x94, 0xf2, 0x00, 0xa0, 0xc9, 0x1e, 0xfb, 0x8b}}
	arrivalKey     = windows.DEVPROPKEY{FmtID: windows.DEVPROPGUID{Data1: 0x83da6326, Data2: 0x97a6, Data3: 0x4088, Data4: [8]byte{0x94, 0x53, 0xa1, 0x92, 0x3f, 0x57, 0x3b, 0x29}}, PID: 102}
	safeRemovalKey = windows.DEVPROPKEY{FmtID: windows.DEVPROPGUID{Data1: 0xafd97640, Data2: 0x86a3, Data3: 0x4210, Data4: [8]byte{0xb6, 0x7c, 0x28, 0x9c, 0x41, 0xaa, 0xbe, 0x55}}, PID: 2}
)

const (
	storageDeviceNumber = 0x2d1080
	volumeDiskExtents   = 0x560000
	fileDeviceDisk      = 7
	deviceRemovable     = 4
)

type usbNode struct {
	device
	requiresRemoval bool
	blocked         bool
}

type windowsInventory struct {
	nodes map[windows.DEVINST]*usbNode // nil entries delimit excluded USB devices
	disks map[uint32]*usbNode
}

func (windowsBackend) list(ctx context.Context, includeOther bool) ([]device, error) {
	info, err := windows.SetupDiGetClassDevsEx(nil, "", 0, windows.DIGCF_ALLCLASSES|windows.DIGCF_PRESENT, 0, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = info.Close() }()
	inventory := windowsInventory{nodes: make(map[windows.DEVINST]*usbNode), disks: make(map[uint32]*usbNode)}
	var diskNodes []*windows.DevInfoData
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry, err := info.EnumDeviceInfo(i)
		if errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
			break
		}
		if err != nil {
			return nil, err
		}
		if entry.ClassGUID == diskClass {
			diskNodes = append(diskNodes, entry)
		}
		id, err := info.DeviceInstanceID(entry)
		if err != nil || !isUSBDeviceRoot(id) {
			continue
		}
		inventory.nodes[entry.DevInst] = removableUSBNode(info, entry, id)
	}
	for _, entry := range diskNodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		root := inventory.diskRoot(entry.DevInst)
		if root == nil {
			continue
		}
		root.Storage = true
		id, err := info.DeviceInstanceID(entry)
		if err != nil {
			root.blocked = true
			continue
		}
		paths, err := windows.CM_Get_Device_Interface_List(id, &diskInterface, 0)
		if err != nil || len(paths) == 0 {
			root.blocked = true
			continue
		}
		for _, path := range paths {
			number, err := diskNumber(path)
			if err != nil {
				root.blocked = true
				continue
			}
			if previous := inventory.disks[number]; previous != nil && previous != root {
				previous.blocked = true
				root.blocked = true
			}
			inventory.disks[number] = root
		}
	}
	if len(inventory.disks) > 0 {
		if err := inventory.addVolumes(ctx); err != nil {
			return nil, err
		}
	}
	var devices []device
	for _, node := range inventory.nodes {
		if node != nil && !node.blocked && (node.Storage || includeOther && node.requiresRemoval) {
			devices = append(devices, node.device)
		}
	}
	return devices, nil
}

func isUSBDeviceRoot(id string) bool {
	parts := strings.SplitN(strings.ToUpper(id), "\\", 3)
	return len(parts) == 3 && parts[0] == "USB" &&
		strings.HasPrefix(parts[1], "VID_") && strings.Contains(parts[1], "&PID_") &&
		!strings.Contains(parts[1], "&MI_")
}

func removableUSBNode(info windows.DevInfo, entry *windows.DevInfoData, id string) *usbNode {
	caps, err := info.DeviceRegistryProperty(entry, windows.SPDRP_CAPABILITIES)
	flags, _ := caps.(uint32)
	if err != nil || flags&deviceRemovable == 0 {
		return nil
	}
	property, _ := info.DeviceRegistryProperty(entry, windows.SPDRP_SERVICE)
	service, _ := property.(string)
	if service == "" || strings.Contains(strings.ToLower(service), "usbhub") {
		return nil
	}
	property, err = info.DeviceRegistryProperty(entry, windows.SPDRP_COMPATIBLEIDS)
	compatible, ok := property.([]string)
	if err != nil || !ok {
		return nil
	}
	for _, value := range compatible {
		if strings.HasPrefix(strings.ToUpper(value), "USB\\CLASS_09") {
			return nil
		}
	}
	identity, err := instanceIdentity(entry.DevInst, id)
	if err != nil {
		return nil
	}
	nameProperty, _ := info.DeviceRegistryProperty(entry, windows.SPDRP_FRIENDLYNAME)
	name, _ := nameProperty.(string)
	if name == "" {
		nameProperty, _ = info.DeviceRegistryProperty(entry, windows.SPDRP_DEVICEDESC)
		name, _ = nameProperty.(string)
	}
	if name == "" {
		name = id
	}
	var safe [1]byte
	err = readDeviceProperty(entry.DevInst, &safeRemovalKey, 0x11, safe[:])
	return &usbNode{device: device{ID: identity, Name: name, Address: id}, requiresRemoval: err == nil && safe[0] == 0xff}
}

func (i windowsInventory) diskRoot(node windows.DEVINST) *usbNode {
	for depth := 0; depth < 64; depth++ {
		if root, boundary := i.nodes[node]; boundary {
			return root
		}
		var parent windows.DEVINST
		code, _, _ := cmParent.Call(uintptr(unsafe.Pointer(&parent)), uintptr(node), 0)
		if code != 0 {
			break
		}
		node = parent
	}
	return nil
}

func readDeviceProperty(node windows.DEVINST, key *windows.DEVPROPKEY, propertyType uint32, buffer []byte) error {
	if err := cmProperty.Find(); err != nil {
		return err
	}
	if len(buffer) != 1 && len(buffer) != 8 {
		return errors.New("unexpected Windows device property buffer size")
	}
	var kind uint32
	expectedSize := uint32(len(buffer)) // #nosec G115 -- only the one- and eight-byte properties are accepted.
	size := expectedSize
	code, _, _ := cmProperty.Call(uintptr(node), uintptr(unsafe.Pointer(key)),
		uintptr(unsafe.Pointer(&kind)), uintptr(unsafe.Pointer(&buffer[0])), uintptr(unsafe.Pointer(&size)), 0)
	if code != 0 {
		return configurationResult(code)
	}
	if kind != propertyType || size != expectedSize {
		return errors.New("unexpected Windows device property format")
	}
	return nil
}

func configurationResult(code uintptr) windows.CONFIGRET {
	// #nosec G115 -- Configuration Manager returns a 32-bit CONFIGRET through a pointer-sized syscall result.
	return windows.CONFIGRET(code)
}

func instanceIdentity(node windows.DEVINST, id string) (string, error) {
	var arrival [8]byte
	if err := readDeviceProperty(node, &arrivalKey, 0x10, arrival[:]); err != nil {
		return "", err
	}
	stamp := binary.LittleEndian.Uint64(arrival[:])
	if stamp == 0 {
		return "", errors.New("USB attachment time is unavailable")
	}
	return fmt.Sprintf("%s:%d", id, stamp), nil
}

func openDevice(path string) (windows.Handle, error) {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(ptr, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, 0, 0)
}

func diskNumber(path string) (uint32, error) {
	handle, err := openDevice(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	return queryDiskNumber(handle)
}

func queryDiskNumber(handle windows.Handle) (uint32, error) {
	var data [12]byte
	var size uint32
	if err := windows.DeviceIoControl(handle, storageDeviceNumber, nil, 0, &data[0], uint32(len(data)), &size, nil); err != nil {
		return 0, err
	}
	if size != 12 || binary.LittleEndian.Uint32(data[:4]) != fileDeviceDisk {
		return 0, windows.ERROR_NOT_SUPPORTED
	}
	return binary.LittleEndian.Uint32(data[4:8]), nil
}

func (windowsBackend) eject(ctx context.Context, d device) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	id, err := windows.UTF16PtrFromString(d.Address)
	if err != nil {
		return err
	}
	if err := cmLocate.Find(); err != nil {
		return err
	}
	if err := cmEject.Find(); err != nil {
		return err
	}
	var node windows.DEVINST
	code, _, _ := cmLocate.Call(uintptr(unsafe.Pointer(&node)), uintptr(unsafe.Pointer(id)), 0)
	if code != 0 {
		return errDeviceChanged
	}
	current, err := instanceIdentity(node, d.Address)
	if err != nil || current != d.ID {
		return errDeviceChanged
	}

	var veto uint32
	var name [windows.MAX_PATH]uint16
	code, _, _ = cmEject.Call(uintptr(node), uintptr(unsafe.Pointer(&veto)),
		uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)), 0)
	if code == 0 {
		return nil
	}
	reasons := [...]string{
		"unknown reason", "legacy device", "pending close", "Windows application",
		"Windows service", "open handle", "device", "driver", "illegal device request",
		"insufficient power", "device cannot be removed", "legacy driver",
		"insufficient privileges", "already removed",
	}
	if veto > 0 && veto < uint32(len(reasons)) {
		reason := reasons[veto]
		if detail := windows.UTF16ToString(name[:]); detail != "" {
			reason += " (" + displayText(detail) + ")"
		}
		return fmt.Errorf("%s: %w", reason, configurationResult(code))
	}
	return configurationResult(code)
}
