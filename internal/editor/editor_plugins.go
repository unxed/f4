package editor

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/unxed/f4/internal/config"
	"github.com/unxed/f4/internal/i18n"
	"github.com/unxed/vtui"
)

// AlignBlockOptions mirrors the options in FAR's Align plugin.
type AlignBlockOptions struct {
	MaxLineLength    int
	Reformat         bool
	KeepShortWords   bool
	JustifyRightEdge bool
}

var errAlignBlockNoSelection = errors.New("select a block first")

// AlignBlock reformats the selected text to the editor's right margin. It
// keeps paragraph indentation, can preserve existing line breaks, keeps short
// words with the next word, and can justify the final line to the right edge.
func (ev *EditorView) AlignBlock(options AlignBlockOptions) error {
	if ev.Pt == nil || (!ev.SelActive && !ev.RectSelActive) {
		return errAlignBlockNoSelection
	}
	width := max(1, options.MaxLineLength)
	var text string
	var err error
	var start, end int
	var rect bool
	var rectLine, rectCol int
	if ev.RectSelActive {
		rect = true
		text = ev.rectSelectionText()
		rectLine, rectCol = ev.rectSelStartLine, ev.rectSelStartCol
		endLine, endCol := ev.rectSelEnd()
		if rectLine > endLine {
			rectLine = endLine
		}
		if rectCol > endCol {
			rectCol = endCol
		}
	} else {
		start, end = ev.GetSelectionRange()
		if end <= start {
			return errAlignBlockNoSelection
		}
		data, readErr := ev.Pt.GetRange(start, end-start)
		err = readErr
		text = string(data)
	}
	if err != nil {
		return fmt.Errorf("read selected block: %w", err)
	}
	formatted := reformatAlignBlock(text, width, options)
	if formatted == text {
		return nil
	}
	if rect {
		ev.DeleteSelection()
		ev.setCursorVisual(rectLine, rectCol)
		ev.PasteRectangular(formatted, rectCol)
		lastLine := rectLine + strings.Count(strings.TrimSuffix(formatted, "\n"), "\n")
		ev.setCursorVisual(lastLine, 0)
		return nil
	}
	lineEnding := ev.preferredLineEnding(ev.Li.LineCount() - 1)
	formatted = strings.ReplaceAll(formatted, "\n", string(lineEnding))
	ev.replaceRange(start, end, []byte(formatted))
	lastContentLine := strings.TrimSuffix(formatted, string(lineEnding))
	lastLineStart := strings.LastIndex(lastContentLine, string(lineEnding)) + len(string(lineEnding))
	lastLineOffset := start + lastLineStart
	line := ev.Li.GetLineAtOffset(lastLineOffset)
	ev.setCursorVisual(line, 0)
	ev.SelActive = false
	return nil
}

func reformatAlignBlock(text string, width int, options AlignBlockOptions) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	inputLines := strings.Split(text, "\n")
	paragraphs := make([][]string, 0, 1)
	current := make([]string, 0, len(inputLines))
	for _, line := range inputLines {
		if strings.TrimSpace(line) == "" {
			if len(current) > 0 {
				paragraphs = append(paragraphs, current)
				current = nil
			}
			paragraphs = append(paragraphs, nil)
			continue
		}
		current = append(current, line)
	}
	if len(current) > 0 {
		paragraphs = append(paragraphs, current)
	}

	result := make([]string, 0, len(inputLines))
	for _, paragraph := range paragraphs {
		if len(paragraph) == 0 {
			result = append(result, "")
			continue
		}
		indent := leadingIndent(paragraph[0])
		lineWidth := max(1, width-utf8.RuneCountInString(indent))
		chunks := [][]string{}
		if options.Reformat {
			words := strings.Fields(strings.Join(paragraph, " "))
			chunks = append(chunks, wrapAlignWords(words, lineWidth, options.KeepShortWords)...)
		} else {
			for _, line := range paragraph {
				words := strings.Fields(strings.TrimLeft(line, " \t"))
				chunks = append(chunks, words)
			}
		}
		for _, chunk := range chunks {
			line := indent + strings.Join(chunk, " ")
			if options.JustifyRightEdge {
				line = justifyAlignLine(indent, chunk, width)
			}
			result = append(result, line)
		}
	}
	return strings.Join(result, "\n")
}

// ShowAlignBlockDialog displays the options offered by FAR's Align plugin.
func (ev *EditorView) ShowAlignBlockDialog() {
	if vtui.FrameManager == nil {
		return
	}
	const dialogWidth, dialogHeight = 66, 12
	dlg := vtui.NewCenteredDialog(dialogWidth, dialogHeight, i18n.Msg("Editor.Plugins.AlignBlock"))
	dlg.ShowClose = true
	marginLabel := vtui.NewText(0, 0, i18n.Msg("Editor.Plugins.RightIndent"), 0)
	margin := vtui.NewEdit(0, 0, 8, strconv.Itoa(config.App.EditorAlignBlockMaxLineLength))
	reformat := vtui.NewCheckbox(0, 0, i18n.Msg("Editor.Plugins.ReformatBlock"), false)
	reformat.State = 1
	shortWords := vtui.NewCheckbox(0, 0, i18n.Msg("Editor.Plugins.KeepShortWords"), false)
	justify := vtui.NewCheckbox(0, 0, i18n.Msg("Editor.Plugins.JustifyRightEdge"), false)
	btnApply := vtui.NewButton(0, 0, i18n.Msg("Editor.Plugins.Continue"))
	btnApply.IsDefault = true
	btnCancel := vtui.NewButton(0, 0, i18n.Msg("Editor.Plugins.Cancel"))
	for _, item := range []vtui.UIElement{marginLabel, margin, reformat, shortWords, justify, btnApply, btnCancel} {
		dlg.AddItem(item)
	}
	box := vtui.NewVBoxLayout(dlg.X1+2, dlg.Y1+1, dialogWidth-4, dialogHeight-2)
	row := vtui.NewHBoxLayout(0, 0, dialogWidth-4, 1)
	row.Add(marginLabel, vtui.Margins{Right: 1}, vtui.AlignLeft)
	row.Add(margin, vtui.Margins{}, vtui.AlignLeft)
	box.Add(row, vtui.Margins{}, vtui.AlignLeft)
	box.Add(reformat, vtui.Margins{Top: 1}, vtui.AlignLeft)
	box.Add(shortWords, vtui.Margins{}, vtui.AlignLeft)
	box.Add(justify, vtui.Margins{}, vtui.AlignLeft)
	buttons := vtui.NewHBoxLayout(0, 0, dialogWidth-4, 1)
	buttons.HorizontalAlign = vtui.AlignCenter
	buttons.Spacing = 2
	buttons.Add(btnApply, vtui.Margins{}, vtui.AlignTop)
	buttons.Add(btnCancel, vtui.Margins{}, vtui.AlignTop)
	box.Add(buttons, vtui.Margins{Top: 1}, vtui.AlignFill)
	box.Apply()
	dlg.SetFocusedItem(margin)
	btnCancel.OnClick = func() { dlg.Close() }
	btnApply.OnClick = func() {
		rightIndent, err := strconv.Atoi(strings.TrimSpace(margin.GetText()))
		if err != nil || rightIndent < 1 {
			vtui.ShowMessage(i18n.Msg("Editor.Plugins.AlignBlock"), i18n.Msg("Editor.Plugins.InvalidIndent"), []string{i18n.Msg("vtui.Ok")})
			return
		}
		err = ev.AlignBlock(AlignBlockOptions{
			MaxLineLength:    rightIndent,
			Reformat:         reformat.State == 1,
			KeepShortWords:   shortWords.State == 1,
			JustifyRightEdge: justify.State == 1,
		})
		if err != nil {
			vtui.ShowMessage(i18n.Msg("Editor.Plugins.AlignBlock"), err.Error(), []string{i18n.Msg("vtui.Ok")})
			return
		}
		if config.App.EditorAlignBlockMaxLineLength != rightIndent {
			config.App.EditorAlignBlockMaxLineLength = rightIndent
			config.SaveConfig()
		}
		dlg.Close()
	}
	vtui.FrameManager.Push(dlg)
}

func leadingIndent(line string) string {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	return line[:i]
}

func wrapAlignWords(words []string, width int, keepShort bool) [][]string {
	if len(words) == 0 {
		return [][]string{{}}
	}
	if keepShort {
		paired := make([]string, 0, len(words))
		for i := 0; i < len(words); i++ {
			word := words[i]
			if utf8.RuneCountInString(word) <= 3 && i+1 < len(words) {
				word += " " + words[i+1]
				i++
			}
			paired = append(paired, word)
		}
		words = paired
	}
	var lines [][]string
	line := make([]string, 0)
	used := 0
	for _, word := range words {
		wordWidth := utf8.RuneCountInString(word)
		sep := 0
		if len(line) > 0 {
			sep = 1
		}
		if len(line) > 0 && used+sep+wordWidth > width {
			lines = append(lines, line)
			line = nil
			used = 0
			sep = 0
		}
		line = append(line, word)
		used += sep + wordWidth
	}
	if len(line) > 0 || len(lines) == 0 {
		lines = append(lines, line)
	}
	return lines
}

func justifyAlignLine(indent string, words []string, width int) string {
	if len(words) < 2 {
		return indent + strings.Join(words, " ")
	}
	indentWidth := utf8.RuneCountInString(indent)
	wordWidth := 0
	for _, word := range words {
		wordWidth += utf8.RuneCountInString(word)
	}
	gaps := len(words) - 1
	spaceTotal := max(gaps, width-indentWidth-wordWidth)
	base, remainder := spaceTotal/gaps, spaceTotal%gaps
	var b strings.Builder
	b.WriteString(indent)
	for i, word := range words {
		if i > 0 {
			spaces := base
			if i-1 < remainder {
				spaces++
			}
			b.WriteString(strings.Repeat(" ", spaces))
		}
		b.WriteString(word)
	}
	return b.String()
}
