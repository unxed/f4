package editor

import (
	"strings"

	"github.com/unxed/vtinput"
)

type drawLinePoint struct {
	line int
	col  int
}

const (
	drawUp uint8 = 1 << iota
	drawRight
	drawDown
	drawLeft
)

// StartDrawLines enters FAR DrawLine-style interactive mode. Arrow keys draw
// connected box-drawing characters; Esc leaves the mode.
func (ev *EditorView) StartDrawLines() {
	ev.drawLinesActive = true
	ev.drawLineEdges = make(map[drawLinePoint]uint8)
}

func (ev *EditorView) processDrawLinesKey(e *vtinput.InputEvent) bool {
	if e.VirtualKeyCode == vtinput.VK_ESCAPE {
		ev.drawLinesActive = false
		ev.drawLineEdges = nil
		return true
	}
	if e.ControlKeyState&(vtinput.LeftCtrlPressed|vtinput.RightCtrlPressed|vtinput.LeftAltPressed|vtinput.RightAltPressed|vtinput.ShiftPressed) != 0 {
		return true
	}
	if e.VirtualKeyCode != vtinput.VK_LEFT && e.VirtualKeyCode != vtinput.VK_RIGHT &&
		e.VirtualKeyCode != vtinput.VK_UP && e.VirtualKeyCode != vtinput.VK_DOWN {
		return true
	}
	from := drawLinePoint{line: ev.CursorLine, col: ev.cursorVisualCol()}
	// Use the editor's normal navigation so wrapping, virtual columns and
	// viewport updates continue to follow the user's editor settings.
	ev.drawLinesActive = false
	moved := ev.processKeyInner(e)
	ev.drawLinesActive = true
	to := drawLinePoint{line: ev.CursorLine, col: ev.cursorVisualCol()}
	if !moved || from == to {
		return true
	}
	var fromBit, toBit uint8
	switch {
	case to.line == from.line && to.col > from.col:
		fromBit, toBit = drawRight, drawLeft
	case to.line == from.line && to.col < from.col:
		fromBit, toBit = drawLeft, drawRight
	case to.line > from.line:
		fromBit, toBit = drawDown, drawUp
	case to.line < from.line:
		fromBit, toBit = drawUp, drawDown
	default:
		return true
	}
	ev.drawLineEdges[from] |= fromBit
	ev.drawLineEdges[to] |= toBit
	ev.noteBufferEdit()
	ev.saveUndo(opOther)
	oldGroup := ev.inGroup
	ev.inGroup = true
	ev.writeDrawLinePoint(from)
	ev.writeDrawLinePoint(to)
	ev.inGroup = oldGroup
	ev.setCursorVisual(to.line, to.col)
	ev.Modified = true
	ev.updateDesiredVisualCol()
	ev.EnsureCursorVisible()
	return true
}

func (ev *EditorView) writeDrawLinePoint(point drawLinePoint) {
	line := min(max(point.line, 0), ev.Li.LineCount()-1)
	lineStart := ev.Li.GetLineOffset(line)
	lineLen := ev.GetLineLength(line)
	data, _ := ev.Pt.GetRange(lineStart, lineLen)
	visualCol := 0
	bytePos := len(data)
	for _, cluster := range editorGraphemes(data) {
		width := cluster.width
		if cluster.text == "\t" {
			tabSize := max(1, ev.TabSize)
			width = tabSize - visualCol%tabSize
		}
		if point.col < visualCol+width {
			bytePos = cluster.start
			break
		}
		visualCol += width
	}
	if point.col > visualCol {
		bytePos = len(data)
	}
	var replacement []byte
	if point.col > visualCol {
		replacement = []byte(strings.Repeat(" ", point.col-visualCol) + string(drawLineGlyph(ev.drawLineEdges[point])))
	} else {
		end := bytePos
		for _, cluster := range editorGraphemes(data) {
			if cluster.start == bytePos {
				end = cluster.end
				break
			}
		}
		replacement = []byte(string(drawLineGlyph(ev.drawLineEdges[point])))
		if end > bytePos {
			ev.Pt.Delete(lineStart+bytePos, end-bytePos)
			ev.Li.UpdateAfterDelete(lineStart+bytePos, end-bytePos)
		}
		if len(replacement) > 0 {
			ev.Pt.Insert(lineStart+bytePos, replacement)
			ev.Li.UpdateAfterInsert(lineStart+bytePos, replacement)
		}
		ev.invalidateStates(line)
		ev.Engine.InvalidateFrom(line)
		return
	}
	ev.Pt.Insert(lineStart+bytePos, replacement)
	ev.Li.UpdateAfterInsert(lineStart+bytePos, replacement)
	ev.invalidateStates(line)
	ev.Engine.InvalidateFrom(line)
}

func (ev *EditorView) setCursorVisual(line, col int) {
	line = min(max(line, 0), ev.Li.LineCount()-1)
	lineStart := ev.Li.GetLineOffset(line)
	lineLen := ev.GetLineLength(line)
	data, _ := ev.Pt.GetRange(lineStart, lineLen)
	visualCol, bytePos := 0, 0
	for _, cluster := range editorGraphemes(data) {
		width := cluster.width
		if cluster.text == "\t" {
			tabSize := max(1, ev.TabSize)
			width = tabSize - visualCol%tabSize
		}
		if col < visualCol+width {
			bytePos = cluster.start
			ev.CursorLine, ev.CursorPos, ev.CursorVirtualSpaces = line, bytePos, 0
			return
		}
		visualCol += width
		bytePos = cluster.end
	}
	ev.CursorLine, ev.CursorPos = line, bytePos
	ev.CursorVirtualSpaces = max(0, col-visualCol)
}

func drawLineGlyph(mask uint8) rune {
	switch mask {
	case drawLeft | drawRight, drawLeft, drawRight:
		return '─'
	case drawUp | drawDown, drawUp, drawDown:
		return '│'
	case drawRight | drawDown:
		return '┌'
	case drawLeft | drawDown:
		return '┐'
	case drawRight | drawUp:
		return '└'
	case drawLeft | drawUp:
		return '┘'
	case drawUp | drawRight | drawDown:
		return '├'
	case drawLeft | drawRight | drawDown:
		return '┬'
	case drawLeft | drawRight | drawUp:
		return '┴'
	case drawLeft | drawUp | drawDown:
		return '┤'
	case drawUp | drawRight | drawDown | drawLeft:
		return '┼'
	default:
		return '·'
	}
}
