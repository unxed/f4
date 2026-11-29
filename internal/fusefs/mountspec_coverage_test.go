package fusefs

import (
	"reflect"
	"testing"
	"time"
)

func TestSpecApplyOptions(t *testing.T) {
	s := NewSpec()
	if err := s.ApplyOptions(" rw,allow_other,at=/mnt/archive,timeout=250ms,defaults,x-note=1,custom=2 "); err != nil {
		t.Fatalf("ApplyOptions: %v", err)
	}
	if s.ReadOnly || !s.AllowOther || s.MountPoint != "/mnt/archive" || s.Timeout != 250*time.Millisecond {
		t.Fatalf("recognized options were not applied: %+v", s)
	}
	if want := []string{"x-note=1", "custom=2"}; !reflect.DeepEqual(s.Extra, want) {
		t.Fatalf("extra options = %v, want %v", s.Extra, want)
	}

	if err := s.ApplyOption("ro"); err != nil || !s.ReadOnly {
		t.Fatalf("ro: ReadOnly=%v, err=%v", s.ReadOnly, err)
	}
}

func TestSpecApplyOptionRejectsMissingOrInvalidValues(t *testing.T) {
	for _, opt := range []string{"at", "mountpoint", "timeout", "timeout=soon"} {
		t.Run(opt, func(t *testing.T) {
			if err := NewSpec().ApplyOption(opt); err == nil {
				t.Fatalf("ApplyOption(%q) succeeded, want an error", opt)
			}
		})
	}
}

func TestSpecValidateDefaultsNonpositiveTimeout(t *testing.T) {
	for _, timeout := range []time.Duration{0, -time.Second} {
		s := &Spec{Source: "archive.zip", Timeout: timeout}
		if err := s.Validate(); err != nil {
			t.Fatalf("Validate with timeout %s: %v", timeout, err)
		}
		if s.Timeout != DefaultReadyTimeout {
			t.Fatalf("timeout = %s, want %s", s.Timeout, DefaultReadyTimeout)
		}
	}
}

func TestParseArgsFstabErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{name: "missing mountpoint", argv: []string{"mount.f4", "archive.zip"}},
		{name: "option value", argv: []string{"mount.f4", "archive.zip", "/mnt/archive", "-o"}},
		{name: "invalid timeout", argv: []string{"mount.f4", "archive.zip", "/mnt/archive", "-o", "timeout=soon"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, spec, err := ParseArgs(tc.argv)
			if err == nil || cmd != CmdMount || spec != nil {
				t.Fatalf("ParseArgs = (%v, %v, %v), want mount error", cmd, spec, err)
			}
		})
	}
}
