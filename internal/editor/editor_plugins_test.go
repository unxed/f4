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
