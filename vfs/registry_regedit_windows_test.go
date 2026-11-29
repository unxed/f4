//go:build windows

package vfs

import (
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// ensureRegeditWindow returns the Regedit main window, starting the editor
// when none is running and closing it again afterwards. A window the user
// already had open is left exactly as it was found.
func ensureRegeditWindow(t *testing.T) windows.HWND {
	t.Helper()
	if findRegeditWindow() == 0 {
		cmd := exec.Command("regedit.exe")
		if err := cmd.Start(); err != nil {
			t.Fatalf("starting Regedit: %v", err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if hwnd := findRegeditWindow(); hwnd != 0 {
			return hwnd
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("Regedit window not found")
	return 0
}

// TestNavigateRunningRegedit drives a real Regedit window and checks that the
// key the panel shows becomes the editor's own address. It needs an
// interactive desktop and the privilege to send messages to Regedit, so it
// only runs when F4_TEST_REGEDIT=1 is set.
func TestNavigateRunningRegedit(t *testing.T) {
	if os.Getenv("F4_TEST_REGEDIT") != "1" {
		t.Skip("set F4_TEST_REGEDIT=1 to drive a real Regedit window")
	}
	hwnd := ensureRegeditWindow(t)

	const want = `HKEY_LOCAL_MACHINE\SOFTWARE\Microsoft\Windows\CurrentVersion`
	v := NewRegistryVFS()
	if err := v.SetPath("registry://HKEY_LOCAL_MACHINE/SOFTWARE/Microsoft/Windows/CurrentVersion"); err != nil {
		t.Fatalf("SetPath: %v", err)
	}
	if err := v.OpenInRegedit(); err != nil {
		t.Fatalf("OpenInRegedit: %v", err)
	}

	address, err := regeditAddressBarHandle(hwnd)
	if err != nil {
		t.Fatalf("address bar: %v", err)
	}
	if got := regeditGetText(address); !regeditSameKey(got, want) {
		t.Fatalf("address bar shows %q, want %q", got, want)
	}
}

// TestOpenInRegeditSelectsValue covers the value half of the target: standing
// on a value in the panel puts Regedit on the key that holds it with the value
// selected in the right-hand pane.
func TestOpenInRegeditSelectsValue(t *testing.T) {
	if os.Getenv("F4_TEST_REGEDIT") != "1" {
		t.Skip("set F4_TEST_REGEDIT=1 to drive a real Regedit window")
	}
	hwnd := ensureRegeditWindow(t)

	const keyPath = `HKEY_CURRENT_USER\Environment`
	v := NewRegistryVFS()
	if err := v.OpenInRegeditAt("registry://HKEY_CURRENT_USER/Environment/TEMP"); err != nil {
		t.Fatalf("OpenInRegeditAt(value): %v", err)
	}
	address, err := regeditAddressBarHandle(hwnd)
	if err != nil {
		t.Fatalf("address bar: %v", err)
	}
	if got := regeditGetText(address); !regeditSameKey(got, keyPath) {
		t.Fatalf("address bar shows %q, want %q", got, keyPath)
	}
	list, err := regeditChildWindow(hwnd, regeditValueListClass)
	if err != nil {
		t.Fatalf("values pane: %v", err)
	}
	first, ok := regeditSelectedRow(list)
	if !ok {
		t.Fatal("no value selected after asking for TEMP")
	}

	// A second, different name has to land on a different row; otherwise the
	// row is just whatever Regedit happened to leave selected. The pause keeps
	// the list's type-ahead search from continuing the previous name.
	time.Sleep(1200 * time.Millisecond)
	if err := v.OpenInRegeditAt("registry://HKEY_CURRENT_USER/Environment/TMP"); err != nil {
		t.Fatalf("OpenInRegeditAt(second value): %v", err)
	}
	second, ok := regeditSelectedRow(list)
	if !ok {
		t.Fatal("no value selected after asking for TMP")
	}
	if second == first {
		t.Fatalf("both values selected row %d, want different rows", first)
	}
}

// TestLaunchRegeditAtKey covers the other half of OpenInRegedit: with no
// Regedit running, the recorded LastKey is what decides the key a new editor
// opens at. Regedit rewrites LastKey when it closes, so this needs a desktop
// without any Regedit window open, and skips when one is.
func TestLaunchRegeditAtKey(t *testing.T) {
	if os.Getenv("F4_TEST_REGEDIT") != "1" {
		t.Skip("set F4_TEST_REGEDIT=1 to drive a real Regedit window")
	}
	if findRegeditWindow() != 0 {
		t.Skip("close every Regedit window first: a running editor rewrites LastKey when it exits")
	}

	const want = `HKEY_CURRENT_USER\Environment`
	if err := setRegeditLastKey(want); err != nil {
		t.Fatalf("setRegeditLastKey: %v", err)
	}
	cmd := exec.Command("regedit.exe")
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting Regedit: %v", err)
	}
	defer func() { _ = cmd.Process.Kill() }()

	var hwnd windows.HWND
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if hwnd = findRegeditWindow(); hwnd != 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if hwnd == 0 {
		t.Fatal("Regedit window did not appear")
	}
	address, err := regeditAddressBarHandle(hwnd)
	if err != nil {
		t.Fatalf("address bar: %v", err)
	}
	// Regedit fills in the address only once it has finished loading the
	// tree, which is a moment after the window itself appears.
	var got string
	deadline = time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if got = regeditGetText(address); regeditSameKey(got, want) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("address bar shows %q, want %q", got, want)
}
