package app

import (
	"os"
	"testing"

	"github.com/unxed/f4/internal/editor"
	"github.com/unxed/f4/internal/settings"
	"github.com/unxed/vtui"
)

// redirectStdout points os.Stdout at out until the test ends.
//
// A Colorer session reads os.Stdout when it starts, and one that an earlier
// test left starting in the background -- the settings window's list of
// colour styles, an editor's highlighter -- raced with the write here and with
// the one putting os.Stdout back: the race detector failed
// TestSimpleInline_MovesCursorToBottomBeforeCommand_Issue897 on 11-30 against
// a settings window some other test had opened. Both writes wait for every
// such start first.
func redirectStdout(t *testing.T, out *os.File) {
	t.Helper()
	waitColorerSessionStarts()
	old := os.Stdout
	os.Stdout = out
	t.Cleanup(func() {
		waitColorerSessionStarts()
		os.Stdout = old
	})
}

// waitColorerSessionStarts returns once no Colorer session is being started
// in the background, by the settings window or by the editor and viewer.
func waitColorerSessionStarts() {
	settings.WaitSchemeRefreshes()
	editor.WaitColorerSetups()
}

// The settings window starts listing the colour styles in the background as
// it opens; a test redirecting os.Stdout right after it, as the next test in
// a shuffled run may, must not race with that listing's session start.
func TestRedirectStdoutWaitsForColorerSessionStarts(t *testing.T) {
	// Registered first, so it runs last: the listing gets to read os.Stdout
	// while this test binary still runs, as it did in CI, where the next
	// tests kept it running.
	t.Cleanup(func() {
		settings.WaitSchemeRefreshes()
		editor.WaitColorerSetups()
	})
	screen := vtui.NewSilentScreenBuf()
	screen.AllocBuf(160, 40)
	vtui.FrameManager.Init(screen)
	settings.OpenAt("syntax", "", "", false)
	if center, ok := vtui.FrameManager.GetTopFrame().(*settings.Center); ok {
		defer center.Close()
	} else {
		t.Fatalf("top frame = %T, want the settings window", vtui.FrameManager.GetTopFrame())
	}

	out, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	redirectStdout(t, out)
	if os.Stdout != out {
		t.Fatal("os.Stdout was not redirected")
	}
}
