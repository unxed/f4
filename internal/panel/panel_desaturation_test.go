package panel

import (
	"testing"

	"github.com/unxed/vtui"
)

func TestDesaturatePanelColorReducesChromaByTenPercent(t *testing.T) {
	if got, want := desaturatePanelColor(0xff0000), uint32(0xed0808); got != want {
		t.Fatalf("desaturatePanelColor(red) = %#06x, want %#06x", got, want)
	}
	for _, gray := range []uint32{0, 0x404040, 0xffffff} {
		if got := desaturatePanelColor(gray); got != gray {
			t.Errorf("desaturatePanelColor(%#06x) = %#06x, want unchanged", gray, got)
		}
	}
}

func TestDesaturatePanelForegroundLeavesBackgroundAndFrameAlone(t *testing.T) {
	scr := vtui.NewSilentScreenBuf()
	scr.AllocBuf(4, 3)
	frame := vtui.SetRGBBoth(0, 0x00ff00, 0x202020)
	cell := vtui.SetRGBBoth(0, 0xff0000, 0x202020)
	for y := 0; y < 3; y++ {
		scr.FillRect(0, y, 3, y, 'x', frame)
	}
	scr.Write(1, 1, []vtui.CharInfo{{Char: 'f', Attributes: cell}})

	desaturatePanelForeground(scr, 1, 1, 2, 1)

	if got := vtui.GetRGBFore(scr.GetCell(1, 1).Attributes); got != 0xed0808 {
		t.Errorf("interior foreground = %#06x, want desaturated red %#06x", got, uint32(0xed0808))
	}
	if got := vtui.GetRGBBack(scr.GetCell(1, 1).Attributes); got != 0x202020 {
		t.Errorf("interior background = %#06x, want unchanged %#06x", got, uint32(0x202020))
	}
	if got := scr.GetCell(0, 1).Attributes; got != frame {
		t.Errorf("frame attr = %#x, want unchanged %#x", got, frame)
	}
}

func TestPassivePanelDesaturationRequiresRoundedGraphicalBackend(t *testing.T) {
	oldStyle, oldBackend := vtui.CurrentGlyphStyle(), vtui.ActiveBackend()
	t.Cleanup(func() {
		vtui.SetGlyphStyle(oldStyle)
		vtui.SetActiveBackend(oldBackend)
	})

	pf := &PanelsFrame{}
	vtui.SetActiveBackend("")
	vtui.SetGlyphStyle(vtui.GlyphStyleRounded)
	if pf.passivePanelDesaturationEnabled() {
		t.Fatal("rounded style in a text terminal must not desaturate panels")
	}
	vtui.SetActiveBackend("test-gui")
	vtui.SetGlyphStyle(vtui.GlyphStyleClassic)
	if pf.passivePanelDesaturationEnabled() {
		t.Fatal("classic style must not desaturate panels")
	}
	vtui.SetGlyphStyle(vtui.GlyphStyleRounded)
	if !pf.passivePanelDesaturationEnabled() {
		t.Fatal("rounded graphical style should desaturate the passive panel")
	}
}
