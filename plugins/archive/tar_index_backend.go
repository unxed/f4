//go:build !freebsd && !openbsd && !netbsd && !dragonfly && !solaris && !illumos

package archive

// tarIndexBackend leaves the default SQLite index in place on platforms where
// unxed/tar supports it.
func tarIndexBackend() string { return "" }
