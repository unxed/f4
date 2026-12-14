package usbeject

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/unxed/f4/sdk/f4settings"
)

type settings struct {
	ShowOtherDevices bool
}

type settingsStore struct {
	mu    sync.Mutex
	path  string
	value settings
}

func (s *settingsStore) load(profile string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.path = filepath.Join(profile, "plugins", "usbeject.json")
	s.value = settings{}
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read USB Eject settings: %w", err)
	}
	var value settings
	if err := json.Unmarshal(raw, &value); err != nil {
		return fmt.Errorf("decode USB Eject settings: %w", err)
	}
	s.value = value
	return nil
}

func (s *settingsStore) get() settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.value
}

func (s *settingsStore) save(before, after settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.value != before {
		return errors.New("USB Eject settings changed outside Settings Center")
	}
	if before == after {
		return nil
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".usbeject-*.json")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	writeErr := json.NewEncoder(f).Encode(after)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	s.value = after
	return nil
}

func (s *settingsStore) provider() *f4settings.StructProvider[settings] {
	field := f4settings.Scalar("usbeject.ShowOtherDevices", "plugins", "USB Eject",
		"Show other ejectable USB devices", "Include peripherals that the operating system can safely eject.", f4settings.Boolean)
	field.Label.Key = "USBEject.ShowOtherDevices"
	field.Description.Key = "USBEject.ShowOtherDevicesDescription"
	return &f4settings.StructProvider[settings]{
		Definition: f4settings.Catalog{ID: "usbeject", Categories: []f4settings.Category{{ID: "plugins", Label: f4settings.Text{English: "Plugins"}}}, Fields: []f4settings.Field{field}},
		Read:       func() (settings, error) { return s.get(), nil },
		Save:       s.save,
	}
}
