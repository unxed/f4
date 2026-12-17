//go:build freebsd || openbsd || netbsd || dragonfly || solaris || illumos

package archive

import zipperarchive "github.com/unxed/zipper/archive"

// These platforms build f4 without cgo, and unxed/tar cannot use SQLite there.
// Its FlatBuffers index works on every target and keeps tar archives usable.
func tarIndexBackend() string { return zipperarchive.IndexBackendArcidx }
