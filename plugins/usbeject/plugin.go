// Package usbeject contributes F4's safe USB removal commands.
package usbeject

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/unxed/f4/vfs"
	"github.com/unxed/vtui"
)

type Plugin struct {
	os       backend
	profile  string
	regs     []vfs.Registration
	active   atomic.Bool
	ejecting atomic.Bool
	settings settingsStore
}

func NewPlugin(profile string) *Plugin {
	return &Plugin{os: platformBackend(), profile: profile}
}

func (*Plugin) GetName() string { return "USB Eject" }

func (p *Plugin) Init(api vfs.HostAPI) error {
	if p.os == nil {
		return nil
	}
	commands, ok := api.(vfs.ContributionHost)
	if !ok {
		return errors.New("USB Eject requires plugin commands")
	}
	drives, ok := api.(vfs.DriveEjectContributionHost)
	if !ok {
		return errors.New("USB Eject requires drive eject contributions")
	}
	settings, ok := api.(vfs.SettingsContributionHost)
	if !ok {
		return errors.New("USB Eject requires plugin settings")
	}
	if err := p.settings.load(p.profile); err != nil {
		api.Log(err.Error())
	}
	if err := p.add(drives.RegisterDriveEjectProvider(p.targets)); err != nil {
		return err
	}
	if err := p.add(settings.RegisterSettingsProvider(p.settings.provider())); err != nil {
		return err
	}
	if err := p.add(commands.RegisterPluginCommand(vfs.PluginCommand{
		ID: "usbeject.eject", Location: vfs.PluginCommandPanel,
		Label: "Safely eject USB device…", LabelKey: "USBEject.Command",
		DescriptionKey: "USBEject.Description", SearchTerms: []string{"eject", "usb", "safe removal"},
		Run: p.pick,
	})); err != nil {
		return err
	}
	if err := p.add(commands.RegisterPluginCommand(vfs.PluginCommand{
		ID: "usbeject.configure", Location: vfs.PluginCommandConfig,
		Label: "USB Eject", LabelKey: "USBEject.Title",
		Run: func(app vfs.App) {
			if host, ok := app.(vfs.SettingsNavigationHost); ok {
				host.OpenSettings("plugins", "", "", false)
			}
		},
	})); err != nil {
		return err
	}
	p.active.Store(true)
	return nil
}

func (p *Plugin) add(reg vfs.Registration, err error) error {
	if err != nil {
		_ = p.Close()
		return err
	}
	p.regs = append(p.regs, reg)
	return nil
}

func (p *Plugin) Close() error {
	p.active.Store(false)
	for _, reg := range p.regs {
		reg.Unregister()
	}
	p.regs = nil
	return nil
}

func (p *Plugin) targets(ctx context.Context) (map[string]vfs.DriveEjectTarget, error) {
	devices, err := p.os.list(ctx, false)
	if err != nil {
		return nil, err
	}
	targets := make(map[string]vfs.DriveEjectTarget)
	for _, dev := range devices {
		for _, vol := range dev.Volumes {
			if vol.Path != "" {
				targets[vol.Path] = vfs.DriveEjectTarget{
					Identity: dev.ID,
					Eject: func(app vfs.App, beforeEject func() func()) {
						p.confirm(app, dev, nil, beforeEject)
					},
				}
			}
		}
	}
	return targets, nil
}

func (p *Plugin) pick(app vfs.App) {
	if !p.active.Load() {
		return
	}
	title := vtui.Msg("USBEject.Title")
	other := p.settings.get().ShowOtherDevices
	var devices []device
	app.RunProgressTask(title, vtui.Msg("USBEject.Discovering"), false,
		func(ctx context.Context, _ func(string, int)) error {
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			var err error
			devices, err = p.os.list(ctx, other)
			return err
		}, func(err error) {
			if !p.active.Load() || errors.Is(err, context.Canceled) {
				return
			}
			if err != nil {
				p.notify(app, fmt.Sprintf(vtui.Msg("USBEject.DiscoveryFailed"), err))
				return
			}
			if len(devices) == 0 {
				p.notify(app, vtui.Msg("USBEject.Empty"))
				return
			}
			rows, choices := pickerRows(devices)
			p.showPicker(app, rows, choices, 0)
		})
}

func (p *Plugin) showPicker(app vfs.App, rows []vtui.MenuItem, choices map[int]device, selected int) {
	menu, ok := app.(vfs.USBEjectMenuHost)
	if !ok || !p.active.Load() {
		return
	}
	menu.ShowUSBEjectMenu(vtui.Msg("USBEject.Title"), rows, selected, func(row int) {
		if dev, exists := choices[row]; exists {
			p.confirm(app, dev, func() { p.showPicker(app, rows, choices, row) }, nil)
		}
	})
}

func pickerRows(devices []device) ([]vtui.MenuItem, map[int]device) {
	devices = slices.Clone(devices)
	slices.SortStableFunc(devices, func(a, b device) int {
		if a.Storage != b.Storage {
			if a.Storage {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	var rows []vtui.MenuItem
	choices := make(map[int]device)
	inOther := false
	for _, dev := range devices {
		if !dev.Storage && !inOther {
			inOther = true
			rows = append(rows, vtui.MenuItem{Text: vtui.Msg("USBEject.Other"), Separator: true})
		}
		choices[len(rows)] = dev
		rows = append(rows, vtui.MenuItem{Text: strings.ReplaceAll(deviceLabel(dev), "&", "&&")})
	}
	return rows, choices
}

func deviceLabel(dev device) string {
	name := displayText(dev.Name)
	if name == "" {
		name = displayText(dev.Address)
	}
	volumes := make([]string, 0, len(dev.Volumes))
	for _, vol := range dev.Volumes {
		label := vol.Path
		if label == "" {
			label = vol.ID
		}
		volumes = append(volumes, displayText(label))
	}
	slices.Sort(volumes)
	if len(volumes) == 0 {
		return name + " (" + displayText(dev.Address) + ")"
	}
	return name + " (" + strings.Join(volumes, ", ") + ")"
}

func displayText(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, text)
}

func (p *Plugin) confirm(app vfs.App, dev device, cancel func(), beforeEject func() func()) {
	host, ok := app.(vfs.USBEjectMenuHost)
	if !ok || !p.active.Load() || !p.ejecting.CompareAndSwap(false, true) {
		if cancel != nil {
			cancel()
		}
		return
	}
	title := vtui.Msg("USBEject.Title")
	host.ConfirmUSBEject(title, fmt.Sprintf(vtui.Msg("USBEject.Confirm"), deviceLabel(dev)), func(confirmed bool) {
		if !confirmed || !p.active.Load() || (!dev.Storage && !p.settings.get().ShowOtherDevices) {
			p.ejecting.Store(false)
			if cancel != nil {
				cancel()
			}
			return
		}
		var afterEject func()
		if beforeEject != nil {
			afterEject = beforeEject()
		}
		app.RunProgressTask(title, vtui.Msg("USBEject.Removing"), false,
			func(ctx context.Context, _ func(string, int)) error {
				return ejectCurrent(ctx, p.os, dev)
			}, func(err error) {
				p.ejecting.Store(false)
				if afterEject != nil {
					afterEject()
				}
				switch {
				case err == nil:
					app.RefreshAll()
					p.notify(app, fmt.Sprintf(vtui.Msg("USBEject.Success"), displayText(dev.Name)))
				case errors.Is(err, errDeviceChanged):
					p.notify(app, vtui.Msg("USBEject.Changed"))
				case !errors.Is(err, context.Canceled):
					p.notify(app, fmt.Sprintf(vtui.Msg("USBEject.Failed"), err))
				}
			})
	})
}

func (*Plugin) notify(app vfs.App, message string) {
	go app.Message(vtui.Msg("USBEject.Title"), message, []string{vtui.Msg("vtui.Ok")})
}
