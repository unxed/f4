package editor

import (
	"testing"

	"github.com/unxed/f4/internal/piecetable"
	"github.com/unxed/vtinput"
)

func TestAlignBlockReformatsParagraph(t *testing.T) {
	options := AlignBlockOptions{Reformat: true}
	if got, want := reformatAlignBlock("one two\nthree four", 7, options), "one two\nthree\nfour"; got != want {
		t.Fatalf("reformatted block = %q, want %q", got, want)
	}
}

func TestAlignBlockKeepsShortWordsOffLineEnds(t *testing.T) {
	options := AlignBlockOptions{Reformat: true, KeepShortWords: true}
	if got, want := reformatAlignBlock("alpha a beta gamma", 10, options), "alpha\na beta\ngamma"; got != want {
		t.Fatalf("short-word block = %q, want %q", got, want)
	}
}

func TestAlignBlockTreatsRightIndentAsMaximumLineLength(t *testing.T) {
	options := AlignBlockOptions{Reformat: true, JustifyRightEdge: true, MaxLineLength: 10}
	if got, want := reformatAlignBlock("one two three four", options.MaxLineLength, options), "one    two\nthree four"; got != want {
		t.Fatalf("justified block = %q, want %q", got, want)
	}
}

func TestAlignBlockLeavesLineBreaksWhenReformatIsOff(t *testing.T) {
	if got, want := reformatAlignBlock("one two\nthree four", 5, AlignBlockOptions{}), "one two\nthree four"; got != want {
		t.Fatalf("block without reformat = %q, want %q", got, want)
	}
}

func TestAlignBlockPlacesCursorAtStartOfLastFormattedLine(t *testing.T) {
	const input = "one two\nthree four"
	ev := NewEditorView(piecetable.New([]byte(input)), nil, "test.txt")
	defer ev.Close()
	ev.SelActive = true
	ev.SelAnchorOffset = 0
	ev.CursorLine = 1
	ev.CursorPos = len("three four")

	if err := ev.AlignBlock(AlignBlockOptions{Reformat: true, MaxLineLength: 7}); err != nil {
		t.Fatalf("align block: %v", err)
	}
	if got, want := ev.Pt.String(), "one two\nthree\nfour"; got != want {
		t.Fatalf("formatted text = %q, want %q", got, want)
	}
	if ev.CursorLine != 2 || ev.CursorPos != 0 {
		t.Fatalf("cursor = line %d pos %d, want line 2 pos 0", ev.CursorLine, ev.CursorPos)
	}
}

func TestDrawLinesConnectsTurnsAndEscapeLeavesMode(t *testing.T) {
	ev := newFAR3Editor(t, "..\n..")
	ev.StartDrawLines()
	ev.ProcessKey(&vtinput.InputEvent{Type: vtinput.KeyEventType, KeyDown: true, VirtualKeyCode: vtinput.VK_RIGHT})
	ev.ProcessKey(&vtinput.InputEvent{Type: vtinput.KeyEventType, KeyDown: true, VirtualKeyCode: vtinput.VK_DOWN})
	if got, want := ev.GetText(), "─┐\n.│"; got != want {
		t.Fatalf("drawn corner = %q, want %q", got, want)
	}
	ev.ProcessKey(&vtinput.InputEvent{Type: vtinput.KeyEventType, KeyDown: true, VirtualKeyCode: vtinput.VK_ESCAPE})
	if ev.drawLinesActive {
		t.Fatal("Esc did not leave Draw lines mode")
	}
}

func TestDrawLineGlyphMapsEveryEdgeCombination(t *testing.T) {
	tests := []struct {
		name string
		mask uint8
		want rune
	}{
		{"horizontal", drawLeft | drawRight, '─'},
		{"horizontal left", drawLeft, '─'},
		{"horizontal right", drawRight, '─'},
		{"vertical", drawUp | drawDown, '│'},
		{"vertical up", drawUp, '│'},
		{"vertical down", drawDown, '│'},
		{"top left", drawRight | drawDown, '┌'},
		{"top right", drawLeft | drawDown, '┐'},
		{"bottom left", drawRight | drawUp, '└'},
		{"bottom right", drawLeft | drawUp, '┘'},
		{"tee left", drawUp | drawRight | drawDown, '├'},
		{"tee down", drawLeft | drawRight | drawDown, '┬'},
		{"tee up", drawLeft | drawRight | drawUp, '┴'},
		{"tee right", drawLeft | drawUp | drawDown, '┤'},
		{"cross", drawUp | drawRight | drawDown | drawLeft, '┼'},
		{"empty", 0, '·'},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := drawLineGlyph(tt.mask); got != tt.want {
				t.Fatalf("drawLineGlyph(%04b) = %q, want %q", tt.mask, got, tt.want)
			}
		})
	}
}

func TestDrawLinesIgnoresModifiedAndNonArrowKeys(t *testing.T) {
	ev := newFAR3Editor(t, "text")
	ev.StartDrawLines()
	for _, event := range []*vtinput.InputEvent{
		{Type: vtinput.KeyEventType, KeyDown: true, VirtualKeyCode: vtinput.VK_RIGHT, ControlKeyState: vtinput.LeftCtrlPressed},
		{Type: vtinput.KeyEventType, KeyDown: true, VirtualKeyCode: vtinput.VK_A},
	} {
		ev.ProcessKey(event)
	}
	if got := ev.GetText(); got != "text" {
		t.Fatalf("text after ignored keys = %q, want unchanged", got)
	}
	if !ev.drawLinesActive {
		t.Fatal("Draw lines mode ended after an ignored key")
	}
}
