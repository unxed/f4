//go:build !windows

package vfs

import "os"

func isElevationPermission(err error) bool {
	return os.IsPermission(err)
}
