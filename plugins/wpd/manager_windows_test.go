//go:build windows

package wpd

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type fakeDeviceManager struct {
	ids     []string
	names   map[string]string
	err     error
	nameErr error
	reads   []string
}

func (m *fakeDeviceManager) deviceIDs() ([]string, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.ids, nil
}

func (m *fakeDeviceManager) friendlyName(id string) (string, error) {
	m.reads = append(m.reads, id)
	if m.nameErr != nil {
		return "", m.nameErr
	}
	return m.names[id], nil
}

func TestEnumerateDeviceInfo(t *testing.T) {
	manager := &fakeDeviceManager{
		ids:   []string{"device-a", "device-b"},
		names: map[string]string{"device-a": "Phone", "device-b": "Camera"},
	}

	got, err := enumerateDeviceInfo(context.Background(), manager)
	if err != nil {
		t.Fatalf("enumerateDeviceInfo() error = %v", err)
	}
	want := []DeviceInfo{{ID: "device-a", Name: "Phone"}, {ID: "device-b", Name: "Camera"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("enumerateDeviceInfo() = %#v, want %#v", got, want)
	}
	if !reflect.DeepEqual(manager.reads, []string{"device-a", "device-b"}) {
		t.Fatalf("friendly-name lookups = %#v", manager.reads)
	}
}

func TestEnumerateDeviceInfoPropagatesEnumerationError(t *testing.T) {
	want := errors.New("device enumeration failed")
	manager := &fakeDeviceManager{err: want}
	if _, err := enumerateDeviceInfo(context.Background(), manager); !errors.Is(err, want) {
		t.Fatalf("enumerateDeviceInfo() error = %v, want %v", err, want)
	}
	if len(manager.reads) != 0 {
		t.Fatalf("friendly-name lookups after enumeration error = %#v", manager.reads)
	}
}

func TestEnumerateDeviceInfoStopsAfterFriendlyNameError(t *testing.T) {
	want := errors.New("friendly-name lookup failed")
	manager := &fakeDeviceManager{
		ids:     []string{"device-a", "device-b"},
		nameErr: want,
	}

	got, err := enumerateDeviceInfo(context.Background(), manager)
	if !errors.Is(err, want) {
		t.Fatalf("enumerateDeviceInfo() error = %v, want %v", err, want)
	}
	if got != nil {
		t.Fatalf("enumerateDeviceInfo() returned partial devices after error: %#v", got)
	}
	if !reflect.DeepEqual(manager.reads, []string{"device-a"}) {
		t.Fatalf("friendly-name lookups after error = %#v", manager.reads)
	}
}

func TestEnumerateDeviceInfoHonorsCancellationBetweenDevices(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	manager := &fakeDeviceManager{
		ids:   []string{"device-a"},
		names: map[string]string{"device-a": "Phone", "device-b": "Camera"},
	}

	// Cancel after the first lookup to ensure a long device list stops before
	// issuing more COM calls.
	managerAfterFirst := &cancelAfterFirstNameLookup{fakeDeviceManager: manager, cancel: cancel}
	if _, err := enumerateDeviceInfo(ctx, managerAfterFirst); !errors.Is(err, context.Canceled) {
		t.Fatalf("enumerateDeviceInfo() error = %v, want context.Canceled", err)
	}
	if !reflect.DeepEqual(manager.reads, []string{"device-a"}) {
		t.Fatalf("friendly-name lookups after cancellation = %#v", manager.reads)
	}
}

type cancelAfterFirstNameLookup struct {
	*fakeDeviceManager
	cancel context.CancelFunc
}

func (m *cancelAfterFirstNameLookup) friendlyName(id string) (string, error) {
	name, err := m.fakeDeviceManager.friendlyName(id)
	if len(m.reads) == 1 {
		m.cancel()
	}
	return name, err
}
