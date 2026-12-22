//go:build windows

package wpd

import (
	"context"
	"fmt"
	"syscall"
	"unsafe"

	"github.com/zzl/go-win32api/v2/win32"
	"golang.org/x/sys/windows"
)

var (
	clsidPortableDeviceManager = syscall.GUID{
		Data1: 0x0AF10CEC,
		Data2: 0x2ECD,
		Data3: 0x4B92,
		Data4: [8]byte{0x95, 0x81, 0x34, 0xF6, 0xAE, 0x06, 0x37, 0xF3},
	}
	iidPortableDeviceManager = syscall.GUID{
		Data1: 0xA1567595,
		Data2: 0x4C2F,
		Data3: 0x4574,
		Data4: [8]byte{0xA6, 0xFA, 0xEC, 0xEF, 0x91, 0x7B, 0x9A, 0x40},
	}
)

// DeviceInfo describes one connected Windows Portable Device.
type DeviceInfo struct {
	ID   string
	Name string
}

type deviceManager interface {
	deviceIDs() ([]string, error)
	friendlyName(id string) (string, error)
}

type portableDeviceManager struct {
	vtbl *portableDeviceManagerVtbl
}

type portableDeviceManagerVtbl struct {
	_               [2]uintptr // IUnknown methods; retained for COM vtable offsets.
	release         uintptr
	getDevices      uintptr
	_               uintptr // RefreshDeviceList; retained for COM vtable offsets.
	getFriendlyName uintptr
}

func (m *portableDeviceManager) Release() {
	_, _, _ = syscall.SyscallN(m.vtbl.release, uintptr(unsafe.Pointer(m)))
}

func (m *portableDeviceManager) getDevices(ids **uint16, count *uint32) win32.HRESULT {
	hr, _, _ := syscall.SyscallN(
		m.vtbl.getDevices,
		uintptr(unsafe.Pointer(m)),
		uintptr(unsafe.Pointer(ids)),
		uintptr(unsafe.Pointer(count)),
	)
	// #nosec G115 -- HRESULT is a signed 32-bit COM status in the low bits.
	return win32.HRESULT(int32(hr))
}

func (m *portableDeviceManager) getFriendlyName(id *uint16, name *uint16, chars *uint32) win32.HRESULT {
	hr, _, _ := syscall.SyscallN(
		m.vtbl.getFriendlyName,
		uintptr(unsafe.Pointer(m)),
		uintptr(unsafe.Pointer(id)),
		uintptr(unsafe.Pointer(name)),
		uintptr(unsafe.Pointer(chars)),
	)
	// #nosec G115 -- HRESULT is a signed 32-bit COM status in the low bits.
	return win32.HRESULT(int32(hr))
}

// EnumerateDevices returns connected WPD devices and their friendly names.
func EnumerateDevices(ctx context.Context) ([]DeviceInfo, error) {
	var devices []DeviceInfo
	err := withCOMApartment(ctx, "enumerate WPD devices", func() error {
		var manager *portableDeviceManager
		hr := win32.CoCreateInstance(
			&clsidPortableDeviceManager,
			nil,
			win32.CLSCTX_INPROC_SERVER,
			&iidPortableDeviceManager,
			unsafe.Pointer(&manager),
		)
		if win32.FAILED(hr) {
			return fmt.Errorf("create WPD device manager: %s", win32.HRESULT_ToString(hr))
		}
		defer manager.Release()
		var err error
		devices, err = enumerateDeviceInfo(ctx, manager)
		return err
	})
	if err != nil {
		return nil, err
	}
	return devices, nil
}

func enumerateDeviceInfo(ctx context.Context, manager deviceManager) ([]DeviceInfo, error) {
	ids, err := manager.deviceIDs()
	if err != nil {
		return nil, err
	}
	devices := make([]DeviceInfo, 0, len(ids))
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name, err := manager.friendlyName(id)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		devices = append(devices, DeviceInfo{ID: id, Name: name})
	}
	return devices, nil
}

func (m *portableDeviceManager) deviceIDs() ([]string, error) {
	var count uint32
	hr := m.getDevices(nil, &count)
	if win32.FAILED(hr) {
		return nil, fmt.Errorf("count WPD devices: %s", win32.HRESULT_ToString(hr))
	}
	if count == 0 {
		return nil, nil
	}
	ids := make([]*uint16, count)
	defer func() {
		for _, id := range ids {
			if id != nil {
				win32.CoTaskMemFree(unsafe.Pointer(id))
			}
		}
	}()
	hr = m.getDevices(&ids[0], &count)
	if win32.FAILED(hr) {
		return nil, fmt.Errorf("list WPD devices: %s", win32.HRESULT_ToString(hr))
	}
	if uint64(count) > uint64(len(ids)) {
		return nil, fmt.Errorf("WPD device count changed while enumerating: got %d, allocated %d", count, len(ids))
	}
	result := make([]string, 0, count)
	for _, id := range ids[:count] {
		if id != nil {
			result = append(result, windows.UTF16PtrToString(id))
		}
	}
	return result, nil
}

func (m *portableDeviceManager) friendlyName(deviceID string) (string, error) {
	id, err := syscall.UTF16PtrFromString(deviceID)
	if err != nil {
		return "", err
	}
	var chars uint32
	hr := m.getFriendlyName(id, nil, &chars)
	if win32.FAILED(hr) {
		return "", fmt.Errorf("query WPD device name: %s", win32.HRESULT_ToString(hr))
	}
	if chars == 0 {
		return "", nil
	}
	name := make([]uint16, chars)
	hr = m.getFriendlyName(id, &name[0], &chars)
	if win32.FAILED(hr) {
		return "", fmt.Errorf("read WPD device name: %s", win32.HRESULT_ToString(hr))
	}
	return syscall.UTF16ToString(name), nil
}
