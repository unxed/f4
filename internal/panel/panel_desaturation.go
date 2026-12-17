package panel

import "github.com/unxed/vtui"

const passivePanelDesaturationPercent = 10

func (pf *PanelsFrame) passivePanelDesaturationEnabled() bool {
	return vtui.ActiveBackend() != "" && vtui.CurrentGlyphStyle() == vtui.GlyphStyleRounded
}

// desaturatePanelForeground softens file and row colors without changing the
// panel background, cursor contrast, or its frame. The interior rectangle is
// used so the border can have its own brightness treatment in a later slice.
func desaturatePanelForeground(scr *vtui.ScreenBuf, x1, y1, x2, y2 int) {
	if scr == nil {
		return
	}
	if x1 < 0 {
		x1 = 0
	}
	if y1 < 0 {
		y1 = 0
	}
	if x2 >= scr.Width() {
		x2 = scr.Width() - 1
	}
	if y2 >= scr.Height() {
		y2 = scr.Height() - 1
	}
	if x1 > x2 || y1 > y2 {
		return
	}
	for y := y1; y <= y2; y++ {
		for x := x1; x <= x2; x++ {
			cell := scr.GetCell(x, y)
			if cell.Attributes&vtui.ForegroundDefault != 0 {
				continue
			}
			fore := vtui.GetRGBFore(cell.Attributes)
			if cell.Attributes&vtui.IsFgRGB == 0 {
				index := int(vtui.GetIndexFore(cell.Attributes))
				if index >= len(vtui.ThemePalette) {
					continue
				}
				fore = vtui.ThemePalette[index]
			}
			cell.Attributes = vtui.SetRGBFore(cell.Attributes, desaturatePanelColor(fore))
			scr.Write(x, y, []vtui.CharInfo{cell})
		}
	}
}

func desaturatePanelColor(rgb uint32) uint32 {
	r := (rgb >> 16) & 0xff
	g := (rgb >> 8) & 0xff
	b := rgb & 0xff
	gray := (299*r + 587*g + 114*b + 500) / 1000
	keep := uint32(100 - passivePanelDesaturationPercent)
	r = (r*keep + gray*passivePanelDesaturationPercent + 50) / 100
	g = (g*keep + gray*passivePanelDesaturationPercent + 50) / 100
	b = (b*keep + gray*passivePanelDesaturationPercent + 50) / 100
	return r<<16 | g<<8 | b
}
