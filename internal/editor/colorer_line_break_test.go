package editor

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/unxed/f4/internal/piecetable"
	"github.com/unxed/f4/internal/theme"
	"github.com/unxed/vtui"
)

// lineBreakTestHRC has a comment that runs to the end of its line, written as
// batch's REM and lisp's ";" are, and brackets that pair outside it.
const lineBreakTestHRC = `<?xml version="1.0" encoding="UTF-8"?>
<hrc version="take5" xmlns="http://colorer.sf.net/2003/hrc">
  <prototype name="def" group="user" description="def">
    <location link="linebreaktest.hrc"/>
  </prototype>
  <prototype name="linebreaktest" group="user" description="Line break test">
    <location link="linebreaktest.hrc"/>
    <filename>/\.linebreaktest$/</filename>
  </prototype>
  <type name="def">
    <region name="Comment"/>
    <region name="Special"/>
    <region name="PairStart" parent="Special"/>
    <region name="PairEnd" parent="Special"/>
    <scheme name="def"/>
  </type>
  <type name="linebreaktest">
    <import type="def"/>
    <scheme name="linebreaktest">
      <regexp match="/^\s*;.*$/" region="def:Comment"/>
      <block start="/(\()/" end="/(\))/" scheme="linebreaktest" region00="def:PairStart" region10="def:PairEnd"/>
    </scheme>
  </type>
</hrc>
`

const lineBreakTestCommentFore = 0x123456

// f4#2393: the editor handed Colorer every line with its line break on. Far
// gives FarColorer a line through ECTL_GETSTRING, without one, and the schemes
// are written for that: batch's REM, lisp's ";" and the TODO note of every
// comment end in ".*$", which does not match across a line break. So the
// comment went uncoloured, the code inside it was parsed as code, and the
// cursor on a bracket in it drew the pair underlined. The viewer, which splits
// its lines, coloured the same file right.
func TestColorer_LinesReachTheParserWithoutTheirLineBreak(t *testing.T) {
	vtui.FrameManager.Init(vtui.NewSilentScreenBuf())
	theme.SetDefaultF4Palette()
	user := t.TempDir()
	writeUserHRC(t, user, "linebreaktest.hrc", lineBreakTestHRC)
	configs := checkConfigs(t)
	hrd := `<hrd xmlns="http://colorer.sf.net/2003/hrd"><assign name="def:Comment" fore="#123456"/></hrd>`
	if err := os.WriteFile(filepath.Join(configs, "base", "hrd", "default.hrd"), []byte(hrd), 0o600); err != nil {
		t.Fatal(err)
	}
	src := ColorerSource{ConfigsDir: configs, UserHRC: user}

	session, err := acquireCancelableColorerSession(context.Background(), src)
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	if err := session.SetHRD("rgb", "default"); err != nil {
		t.Fatalf("SetHRD: %v", err)
	}
	if ok, err := session.SelectType("a.linebreaktest", ""); err != nil || !ok {
		t.Fatalf("SelectType = %v, %v", ok, err)
	}

	// Both line breaks a text file has, and a last line without one.
	lines := []string{"(a)", ";(b)", ";(c)", ";(d)"}
	ev := NewEditorView(piecetable.New([]byte("(a)\r\n;(b)\r\n;(c)\n;(d)")), nil, "a.linebreaktest")
	defer ev.Close()
	ch := &ColorerHighlighter{owner: ev, postTask: vtui.FrameManager.PostTask, colorerSrc: src, filename: "a.linebreaktest"}
	ch.SetLineSource(ev.lineTextForHighlight)
	ev.Highlighter = ch
	ch.session = session
	ch.startWorker(session)

	for i, want := range lines {
		if got, ok := ev.lineTextForHighlight(i); !ok || got != want {
			t.Errorf("line %d for the highlighter = %q, %v; want %q", i, got, ok, want)
		}
	}

	first, _ := ev.lineTextForHighlight(0)
	ch.HighlightLine(0, first, 0)
	last := len(lines) - 1
	pumpUntil(t, "every line parsed", func() bool { _, ok := ch.cachedPairs(last); return ok && !ch.pending })

	if pairs, _ := ch.cachedPairs(0); len(pairs) != 2 {
		t.Errorf("line 0 %q: %d pair tokens, want its two brackets", lines[0], len(pairs))
	}
	for i := 1; i <= last; i++ {
		if pairs, _ := ch.cachedPairs(i); len(pairs) != 0 {
			t.Errorf("line %d %q: brackets inside the comment pair up: %+v", i, lines[i], pairs)
		}
		attrs := ch.attrCache[i]
		if len(attrs) != len([]rune(lines[i])) {
			t.Errorf("line %d %q: %d attributes, want one per rune of the text", i, lines[i], len(attrs))
		}
		for col, attr := range attrs {
			if attr&vtui.IsFgRGB == 0 || vtui.GetRGBFore(attr) != lineBreakTestCommentFore {
				t.Errorf("line %d %q, column %d: attribute %#x is not the comment colour", i, lines[i], col, attr)
			}
		}
	}
}
