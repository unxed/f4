package archive

import (
	"runtime"
	"testing"

	zipperarchive "github.com/unxed/zipper/archive"
)

func TestTarIndexBackendMatchesPlatformSupport(t *testing.T) {
	want := ""
	switch runtime.GOOS {
	case "freebsd", "openbsd", "netbsd", "dragonfly", "solaris", "illumos":
		want = zipperarchive.IndexBackendArcidx
	}
	if got := tarIndexBackend(); got != want {
		t.Fatalf("tarIndexBackend() = %q, want %q on %s", got, want, runtime.GOOS)
	}
}
