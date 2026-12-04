package editor

import (
	"os"
	"testing"

	"github.com/unxed/f4/internal/terminal"
	"github.com/unxed/f4/internal/testutil"
	"github.com/unxed/f4/internal/theme"
)

// The editor draws through f4's palette, which extends vtui's beyond its last
// index — the viewer's top bar and the crosshair both read one of the extra
// colours. Without this a test that happens to run first indexes past the end
// of the default palette, and which test that is depends on the shuffle seed.
//
// A copy writes the clipboard before it returns: a clipboard worker left
// running reads vtui.FrameManager while a later test replaces it, and the race
// detector fails that test (see terminal.WriteClipboardInline).
func TestMain(m *testing.M) {
	os.Exit(testutil.Main(m, func() {
		theme.SetDefaultF4Palette()
		terminal.WriteClipboardInline(true)
	}, nil))
}
