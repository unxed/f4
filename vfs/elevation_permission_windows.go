//go:build windows

package vfs

import (
	"errors"
	"os"
	"syscall"
)

// ERROR_PRIVILEGE_NOT_HELD is returned when creating a symbolic link without
// SeCreateSymbolicLinkPrivilege. Unlike ERROR_ACCESS_DENIED, syscall.Errno does
// not classify it as os.ErrPermission, so include it in the elevation retry.
func isElevationPermission(err error) bool {
	return os.IsPermission(err) || errors.Is(err, syscall.ERROR_PRIVILEGE_NOT_HELD)
}
