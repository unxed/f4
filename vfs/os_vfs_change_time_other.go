//go:build !windows

package vfs

import "time"

// ReadChangeTime is available only on native Windows.
func ReadChangeTime(string) (time.Time, bool) { return time.Time{}, false }
