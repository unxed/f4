package usbeject

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/unxed/f4/sdk/f4settings"
	"github.com/unxed/f4/vfs"
	"github.com/unxed/vtui"
)

type fakeBackend struct {
	devices      []device
	ejectErr     error
	called       *device
	includeOther bool
}

func (b *fakeBackend) list(_ context.Context, other bool) ([]device, error) {
	b.includeOther = other
	return b.devices, nil
}

func (b *fakeBackend) eject(_ context.Context, d device) error {
	b.called = &d
	return b.ejectErr
}

func TestEjectRevalidatesSelectedAttachment(t *testing.T) {
	veto := errors.New("open handle")
	selected := device{ID: "original", Address: "disk4", Storage: true, Volumes: []volume{{ID: "vol1", Path: "/one"}, {ID: "vol2", Path: "/two"}}}
	for _, tc := range []struct {
		name     string
		id       string
		volumes  []volume
		cancel   bool
		wantCall bool
		want     error
	}{
		{name: "both volumes reordered", id: selected.ID, volumes: []volume{selected.Volumes[1], selected.Volumes[0]}, wantCall: true, want: veto},
		{name: "same address new attachment", id: "replacement", volumes: selected.Volumes, want: errDeviceChanged},
		{name: "same paths new volume", id: selected.ID, volumes: []volume{{ID: "new", Path: "/one"}, selected.Volumes[1]}, want: errDeviceChanged},
		{name: "volume disappeared", id: selected.ID, volumes: selected.Volumes[:1], want: errDeviceChanged},
		{name: "cancelled before submission", id: selected.ID, volumes: selected.Volumes, cancel: true, want: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := selected
			current.ID, current.Volumes = tc.id, tc.volumes
			api := &fakeBackend{devices: []device{current}, ejectErr: veto}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			if err := ejectCurrent(ctx, api, selected); !errors.Is(err, tc.want) {
				t.Fatalf("eject error = %v, want %v", err, tc.want)
			}
			if (api.called != nil) != tc.wantCall {
				t.Fatalf("native eject call = %+v, want call %v", api.called, tc.wantCall)
			}
		})
	}
}

func TestPickerListsStorageBeforeOtherDevices(t *testing.T) {
	peripheral := device{ID: "camera", Name: "Camera"}
	storage := device{ID: "disk", Name: "A&B", Storage: true, Volumes: []volume{{ID: "a", Path: "/a"}, {ID: "b", Path: "/b"}}}
	rows, targets := pickerRows([]device{peripheral, storage})
	if len(rows) != 3 || !rows[1].Separator || targets[0].ID != storage.ID || targets[2].ID != peripheral.ID {
		t.Fatalf("unexpected rows or targets: %v, %v", rows, targets)
	}
	if _, ok := targets[1]; ok {
		t.Fatal("separator has an eject target")
	}
	if !strings.Contains(rows[0].Text, "A&&B") || !strings.Contains(rows[0].Text, "/a, /b") {
		t.Fatalf("storage label = %q", rows[0].Text)
	}
	rows, _ = pickerRows([]device{storage})
	if len(rows) != 1 || rows[0].Separator {
		t.Fatalf("storage-only rows: %v", rows)
	}
}

func TestDriveTargetsUseMountPathsAndSkipPeripherals(t *testing.T) {
	api := &fakeBackend{devices: []device{{ID: "disk", Storage: true,
		Volumes: []volume{{ID: "first", Path: "F:\\"}, {ID: "second", Path: "G:\\"}, {ID: "unmounted"}}}}}
	p := &Plugin{os: api}
	targets, err := p.targets(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if api.includeOther || len(targets) != 2 || targets["F:\\"].Identity != "disk" || targets["G:\\"].Identity != "disk" {
		t.Fatalf("unexpected Drive menu targets: %v", targets)
	}
}

type cancelConfirmationApp struct {
	vfs.App
	prompt    string
	selection int
	onChoose  func(int)
}

func (app *cancelConfirmationApp) ShowUSBEjectMenu(_ string, _ []vtui.MenuItem, selected int, choose func(int)) {
	app.selection, app.onChoose = selected, choose
}

func (app *cancelConfirmationApp) ConfirmUSBEject(_ string, message string, result func(bool)) {
	app.prompt = message
	result(false)
}

func TestCancelConfirmationReturnsToSelectedDevice(t *testing.T) {
	devices := []device{{ID: "one", Name: "First USB disk", Storage: true}, {ID: "two", Name: "Second USB disk", Storage: true}}
	api := &fakeBackend{devices: devices}
	p := &Plugin{os: api}
	p.active.Store(true)
	app := &cancelConfirmationApp{}
	rows, choices := pickerRows(devices)
	p.showPicker(app, rows, choices, 0)
	if app.selection != 0 || app.onChoose == nil {
		t.Fatal("USBEjectMenu did not open")
	}
	app.onChoose(1)
	if !strings.Contains(app.prompt, "Second USB disk") || app.selection != 1 {
		t.Fatalf("confirmation = %q and restored selection = %d, want the second device", app.prompt, app.selection)
	}
	if api.called != nil || p.ejecting.Load() {
		t.Fatal("cancelled confirmation left a removal in progress")
	}
}

func TestOtherDevicesSettingPersistsThroughSettingsCenter(t *testing.T) {
	dir := t.TempDir()
	var store settingsStore
	if err := store.load(dir); err != nil {
		t.Fatal(err)
	}
	provider := store.provider()
	if err := f4settings.ValidateCatalog(provider.Catalog()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	draft, err := provider.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const key = "usbeject.ShowOtherDevices"
	if draft.Values[key] != "false" {
		t.Fatalf("default = %q", draft.Values[key])
	}
	draft.Values[key] = "true"
	if result := draft.CommitFunc(ctx, draft); len(result.Errors) != 0 {
		t.Fatal(result.Errors)
	}
	var reopened settingsStore
	if err := reopened.load(dir); err != nil {
		t.Fatal(err)
	}
	if !reopened.get().ShowOtherDevices {
		t.Fatal("saved setting was lost on reopen")
	}
}
