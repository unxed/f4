package usbeject

import (
	"encoding/binary"
	"slices"
	"testing"
)

func TestWindowsVolumeWithMultipleDiskExtents(t *testing.T) {
	data := make([]byte, 8+24*2)
	binary.LittleEndian.PutUint32(data, 2)
	binary.LittleEndian.PutUint32(data[8:], 5)
	binary.LittleEndian.PutUint32(data[32:], 9)
	got, err := parseDiskExtents(data)
	if err != nil || !slices.Equal(got, []uint32{5, 9}) {
		t.Fatalf("extents = %v, %v", got, err)
	}
	if _, err := parseDiskExtents(data[:40]); err == nil {
		t.Fatal("truncated extent data accepted")
	}
}

func TestUSBDeviceRootExcludesCompositeFunctions(t *testing.T) {
	for id, want := range map[string]bool{
		`USB\VID_1A40&PID_0101\1`:       true,
		`USB\VID_05AC&PID_12A8&MI_00\1`: false,
		`USBSTOR\Disk&Ven_Generic\1`:    false,
		`USB\ROOT_HUB30\1`:              false,
		`PCI\VEN_1&DEV_1\1`:             false,
	} {
		if got := isUSBDeviceRoot(id); got != want {
			t.Errorf("%s = %v, want %v", id, got, want)
		}
	}
}
