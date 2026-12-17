//go:build windows

package vfs

import (
	"os"
	"syscall"
	"testing"
)

func TestIsElevationPermissionIncludesPrivilegeNotHeld(t *testing.T) {
	err := &os.LinkError{Op: "symlink", Old: "target", New: "link", Err: syscall.ERROR_PRIVILEGE_NOT_HELD}
	if !isElevationPermission(err) {
		t.Fatal("ERROR_PRIVILEGE_NOT_HELD was not classified for elevation retry")
	}
	if !isElevationPermission(os.ErrPermission) {
		t.Fatal("ordinary permission errors must remain eligible for elevation")
	}
	if isElevationPermission(os.ErrNotExist) {
		t.Fatal("missing paths must not be classified for elevation")
	}
}
