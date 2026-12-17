package panel

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/unxed/f4/internal/appcmd"
	"github.com/unxed/f4/internal/cmdline"
	"github.com/unxed/f4/internal/editor"
	"github.com/unxed/f4/internal/fileops"
	"github.com/unxed/f4/internal/history"
	"github.com/unxed/f4/internal/sysinfo"
	"github.com/unxed/f4/internal/toast"
	"github.com/unxed/f4/vfs"

	"github.com/mattn/go-runewidth"

	"github.com/unxed/f4/internal/config"
	"github.com/unxed/f4/internal/i18n"
	"github.com/unxed/f4/internal/keymap"
	"github.com/unxed/f4/internal/macro"
	"github.com/unxed/f4/internal/menuhotkeys"
	"github.com/unxed/f4/internal/plughost"
	"github.com/unxed/f4/internal/terminal"
	"github.com/unxed/f4/internal/theme"
	"github.com/unxed/f4/internal/viewer"
	"github.com/unxed/f4/vfs/hostfs"
	"github.com/unxed/f4/vfs/hostmode"
	"github.com/unxed/f4/vfs/hostpath"
	"github.com/unxed/vtinput"
	"github.com/unxed/vtui"
)

// FindPanelsFrame locates the panels frame of the active screen, if any.
func FindPanelsFrame() *PanelsFrame {
	if vtui.FrameManager == nil {
		return nil
	}
	if pf, ok := vtui.FrameManager.GetTopFrame().(*PanelsFrame); ok {
		return pf
	}
	return FindPanelsFrameAnyScreen()
}

func (pf *PanelsFrame) GetActivePanelVFS() vfs.VFS  { return pf.Active().(*FileSystemPanel).Vfs }
func (pf *PanelsFrame) GetPassivePanelVFS() vfs.VFS { return pf.Passive().(*FileSystemPanel).Vfs }
func (pf *PanelsFrame) GetSelectedNames() []string {
	return pf.Active().(*FileSystemPanel).GetSelectedNames()
}
func (pf *PanelsFrame) GetMarkedNames() []string {
	if panel := pf.GetActivePanel(); panel != nil {
		return panel.GetMarkedNames()
	}
	return nil
}
func (pf *PanelsFrame) ReplaceMarkedNames(names []string) {
	if panel := pf.GetActivePanel(); panel != nil {
		panel.ReplaceMarkedNames(names)
	}
}
func (pf *PanelsFrame) GetSelectedName() string {
	return pf.Active().(*FileSystemPanel).GetSelectedName()
}

// GetSelectedIsDir implements vfs.SelectedIsDirHost (f4#1356) by delegating
// to the active FileSystemPanel's own cached cursor state.
func (pf *PanelsFrame) GetSelectedIsDir() (isDir bool, known bool) {
	return pf.Active().(*FileSystemPanel).GetSelectedIsDir()
}
func (pf *PanelsFrame) SetPendingSelection(name string) {
	if fsp := pf.GetActivePanel(); fsp != nil {
		fsp.PendingSelection = name
	}
}

// panelSelectionToken implements vfs.SelectionToken over the
// PanelSelectionToken captured from a specific FileSystemPanel -- the same
// panel object the token was captured from, not whatever panel happens to be
// active when Clear runs later.
type panelSelectionToken struct {
	panel *FileSystemPanel
	token PanelSelectionToken
}

func (t panelSelectionToken) Clear() bool {
	if t.panel == nil {
		return false
	}
	return t.panel.ClearSelectionIfUnchanged(t.token)
}

// CaptureSelectionToken implements vfs.SelectionClearHost (f4#1623) by
// delegating to the active FileSystemPanel's own PanelSelectionToken
// capture, the same primitive f4's built-in "Apply command" uses (apply.go).
func (pf *PanelsFrame) CaptureSelectionToken(name string) (vfs.SelectionToken, bool) {
	panel := pf.GetActivePanel()
	if panel == nil {
		return nil, false
	}
	token, ok := panel.CaptureSelectionToken(name)
	if !ok {
		return nil, false
	}
	return panelSelectionToken{panel: panel, token: token}, true
}

func (pf *PanelsFrame) AddCommandHistory(cmd string) {
	pf.CmdLine.Edit.AddHistory(cmd)
	hp, isF4 := vtui.GlobalHistoryProvider.(*history.F4HistoryProvider)
	if !isF4 {
		if vtui.GlobalHistoryProvider != nil {
			vtui.GlobalHistoryProvider.SaveHistory("cmdline", pf.CmdLine.Edit.History)
		}
		return
	}

	rich := history.CommandRecords(hp, pf.CmdLine.Edit.History)
	var newRich []history.HistoryRecord
	curDir := ""
	if fsp := pf.GetActivePanel(); fsp != nil {
		curDir = fsp.Vfs.GetPath()
	}

	newRich = append(newRich, history.HistoryRecord{
		Name:      cmd,
		Dir:       curDir,
		Timestamp: time.Now(),
	})

	for _, r := range rich {
		if r.Name != cmd {
			newRich = append(newRich, r)
		} else if r.Lock {
			newRich[0].Lock = true
		}
	}

	limit := pf.CmdLine.Edit.HistoryLimit
	if limit <= 0 {
		limit = 100
	}
	newRich = history.LimitRichHistory(newRich, limit)
	hp.SaveRichHistory("cmdline", newRich)

	var strHist []string
	for _, r := range newRich {
		strHist = append(strHist, r.Name)
	}
	pf.CmdLine.Edit.History = strHist
}

func (pf *PanelsFrame) InsertPathToCmdLine(path string) {
	if path == "" {
		return
	}
	quoted := quoteDroppedPath(path)
	txt := pf.CmdLine.Edit.GetText()
	if len(txt) > 0 && txt[len(txt)-1] != ' ' {
		pf.CmdLine.InsertString(" ")
	}
	pf.CmdLine.InsertString(quoted)
}

// quoteDroppedPath quotes one dropped path using the same shell rules as the
// command-line drop target, for insertion into either the command line or PTY.
func quoteDroppedPath(path string) string {
	// A trailing separator is kept outside the quotes: it separates whatever
	// the user types next, and inside a quoted Windows word a lone backslash
	// right before the closing quote would escape that quote for the
	// Microsoft C runtime.
	quoted, trailing := path, ""
	if c := path[len(path)-1]; c == '/' || c == '\\' {
		quoted, trailing = path[:len(path)-1], string(c)
	}
	if quoted != "" {
		special := " &|;<>()$`\\\"'"
		if terminal.WindowsShellSyntax() {
			// Backslash is the path separator there, not an escape
			// character; with it in the set every single path got quoted.
			special = " &|;<>()^\"'"
		}
		if strings.ContainsAny(quoted, special) {
			if terminal.WindowsShellSyntax() {
				if !strings.HasPrefix(quoted, "\"") {
					quoted = "\"" + quoted + "\""
				}
			} else {
				if !strings.HasPrefix(quoted, "'") {
					quoted = "'" + strings.ReplaceAll(quoted, "'", "'\\''") + "'"
				}
			}
		}
	}
	return quoted + trailing
}

// InsertDirPathToCmdLine inserts a directory path into the command line with
// a separator at its end, so a name typed next starts a new path component
// instead of extending the last one. Roots already carry their separator and
// are passed through unchanged.
func (pf *PanelsFrame) InsertDirPathToCmdLine(path string) {
	pf.InsertPathToCmdLine(pathWithTrailingSeparator(path))
}

// pathWithTrailingSeparator appends the separator the path itself is written
// with. Slash-written paths ("/", "C:/work", "sftp://host/tmp") take "/",
// backslash-written ones ("C:", "C:\work", "\\server\share") take "\".
func pathWithTrailingSeparator(path string) string {
	if path == "" || strings.HasSuffix(path, "/") || strings.HasSuffix(path, `\`) {
		return path
	}
	if strings.Contains(path, `\`) && !strings.Contains(path, "/") {
		return path + `\`
	}
	if len(path) == 2 && path[1] == ':' {
		return path + `\`
	}
	return path + "/"
}

// HandlePanelPathEditHotkey inserts a panel path into the focused dialog edit.
// It lives in the frame-level event filter because modal dialogs otherwise
// consume Ctrl+[ and Ctrl+] before PanelsFrame can see them.
func HandlePanelPathEditHotkey(e *vtinput.InputEvent) bool {
	if e == nil || e.Type != vtinput.KeyEventType || !e.KeyDown {
		return false
	}
	ctrl := e.ControlKeyState&(vtinput.LeftCtrlPressed|vtinput.RightCtrlPressed) != 0
	alt := e.ControlKeyState&(vtinput.LeftAltPressed|vtinput.RightAltPressed) != 0
	shift := e.ControlKeyState&vtinput.ShiftPressed != 0
	left := e.VirtualKeyCode == vtinput.VK_OEM_4 || e.Char == '['
	right := e.VirtualKeyCode == vtinput.VK_OEM_6 || e.Char == ']'
	if !ctrl || alt || shift || (!left && !right) || vtui.FrameManager == nil {
		return false
	}

	top := vtui.FrameManager.GetTopFrame()
	focusContainer, ok := top.(vtui.FocusContainer)
	if !ok {
		return false
	}
	edit, ok := focusContainer.GetFocusedItem().(*vtui.Edit)
	if !ok || edit.IsDisabled() {
		return false
	}

	var pf *PanelsFrame
	frames := vtui.FrameManager.GetActiveFrames(vtui.FrameManager.ActiveIdx)
	for i := len(frames) - 1; i >= 0; i-- {
		if candidate, ok := frames[i].(*PanelsFrame); ok {
			pf = candidate
			break
		}
	}
	if pf == nil {
		return false
	}

	var panel *FileSystemPanel
	if left {
		panel = pf.VisualLeftFSP()
	} else {
		panel = pf.VisualRightFSP()
	}
	if panel == nil || panel.Vfs == nil || panel.Vfs.GetPath() == "" {
		return false
	}
	edit.InsertString(panel.Vfs.GetPath())
	vtui.FrameManager.Redraw()
	return true
}

type PanelController interface {
	ProcessPanelKey(app vfs.App, e *vtinput.InputEvent) bool
}

// A Panel is an interface for any content that can be placed in the "half" of the manager.
// This could be a file list, a folder tree, or even a quick view panel (Viewer).
type Panel interface {
	Show(scr *vtui.ScreenBuf)
	ProcessKey(e *vtinput.InputEvent) bool
	ProcessMouse(e *vtinput.InputEvent) bool
	SetFocus(f bool)
	IsFocused() bool
	SetPosition(x1, y1, x2, y2 int)
	GetPosition() (int, int, int, int)
	GetSelectedName() string
}

// PanelsFrame is the main frame of the f4 manager, containing left and right panels.
type PanelsFrame struct {
	// cmdlinePasting: a bracketed paste into the command line is going on
	// (frame_paste_cmdline.go); cmdlinePasteBreak: the last thing in it was a line break.
	cmdlinePasting    bool
	cmdlinePasteBreak bool
	cmdlinePasteText  strings.Builder // text of the paste not yet put into the line
	menuRefresh       menuRefresh     // when the bar was last set (menu_refresh.go)
	vtui.BaseFrame
	Panels [2]Panel
	// dirWatch keeps each side's listing fresh while the directory changes
	// on disk (f4#1668).
	dirWatch [2]panelDirWatch
	DragOut  dragOutState
	// fileClip is what Copy/Cut files to clipboard left for the next paste
	// (f4#1767).
	fileClip *fileClipboard
	// externalUIRunner is normally nil, which selects the real desktop
	// launcher. Tests install a per-frame recorder instead of spawning native
	// Explorer/association windows.
	ExternalUIRunner externalUICommandRunner
	// altPanels[i] holds an alternate view (Info / Quick view / Tree)
	// covering slot i's file panel. When non-nil it's rendered in
	// place of panels[i]; panels[i] stays alive underneath and is
	// still the "logical" panel for command dispatch. Alt panels
	// never take focus (see AltPanel in info_panel.go).
	AltPanels        [2]AltPanel
	ActiveIdx        int    // 0 for left, 1 for right
	FolderHistoryPos [2]int // position in provider's newest-first folder history
	Executing        bool
	afterExecution   func() // run once by endExecution; queues the next user-menu step
	ShellPromptReady bool
	ignoreNextPrompt bool
	ReturnToPanels   bool
	// TerminalOnly marks a workspace opened by Ctrl+Shift+O: a console with no
	// panels to come back to (issue #128). See PanelsLocked.
	TerminalOnly bool
	// editorReturn is set while Ctrl+O from an editor shows this workspace's
	// console; the next Ctrl+O goes back to that editor (#1973).
	editorReturn          *editorConsoleReturn
	CmdSession            *cmdShellSession // local cmd.exe completion tracking (Windows)
	workspaceCommandTitle string
	// managedExecStartedAt/managedExecIdleStreak back the #1603 job-control
	// debounce in pollManagedExecutionDebounce: see that method's doc comment.
	managedExecStartedAt  time.Time
	managedExecIdleStreak int
	// managedExecSawBusy is set once PTY.IsBusy() has read true since arming:
	// only then does a false reading mean "stopped" and not "not started yet".
	managedExecSawBusy bool
	// managedExecPollStop stops the ticker that keeps frames coming while a
	// command runs (startManagedExecPoll); nil when it is not running. UI
	// thread only.
	managedExecPollStop chan struct{}

	MenuBar *vtui.MenuBar
	CmdLine *cmdline.CommandLine
	KeyBar  *vtui.KeyBar

	// cmdLineDrop is set while a drag in progress would drop on the command
	// line (frame_dragdrop_cmdline.go).
	cmdLineDrop bool

	// menuItemsCache* remember the last BuildMenuItems result and the state it
	// was built from. vtui's render loop asks the top frame for its menu bar
	// every frame (stepWithSize -> GetActiveMenuBar -> GetMenuBar), so without
	// this a held key repeating fast over SSH reran the whole action-table
	// walk and menuhotkeys' hotkey-letter assignment on every single frame,
	// falling further behind the longer the key stayed down (#884). The cache
	// key (see menuItemsCacheKeyNow) is cheap on purpose: field reads and
	// pointer/enum comparisons only, never anything that walks the menus
	// themselves.
	menuItemsCacheValid bool
	menuItemsCacheKey   menuItemsCacheKey
	menuItemsCache      []vtui.MenuBarItem

	// consoleOverlay* mirror the modifier state that vtui's KeyBar normally
	// keeps while the Far-style console overlay owns the physical keybar row.
	// The overlay unregisters FrameManager.KeyBar before drawing, so it must
	// retain this state itself (notably for standalone modifier events from
	// terminal hosts such as Konsole).
	consoleOverlayShift bool
	consoleOverlayCtrl  bool
	consoleOverlayAlt   bool

	ShowKeyBar     bool
	ShowPanels     bool
	ShowLeftPanel  bool
	ShowRightPanel bool
	Wide           bool
	WidePanel      int // -1 for normal split, 0/1 for the slot occupying the full width
	// panelMouseCapture owns a complete button-down/move/release gesture.
	// Without it, dragging a row across the split can accidentally start the
	// other panel's scrollbar (or vice versa).
	PanelMouseCapture Panel
	middleMouseDown   bool
	LastW             int
	LastH             int

	// Panel geometry offsets, adjusted by Ctrl+Left/Right (width) and
	// Ctrl+Up/Down (height). Names and semantics match far2l's [Layout]:
	// widthDecrement > 0 grows the right panel, < 0 grows the left;
	// leftHeightDecrement / rightHeightDecrement >= 0 shrink the
	// corresponding panel from the bottom, growing the terminal area
	// above it. Ctrl+Up/Down bumps both symmetrically for now — the
	// asymmetric Ctrl+Shift+Up/Down handler will come as a follow-up
	// PR, which is why the fields are split already.
	WidthDecrement       int
	LeftHeightDecrement  int
	RightHeightDecrement int

	// Integrated Terminal
	Pty        terminal.PtyBackend
	RemotePtys map[vfs.VFS]terminal.PtyBackend
	// remotePtyRetryAt holds back a new attempt to open a shell on a host
	// whose last one failed or ended at once (see remotePtyBackoff).
	// Guarded by PtyMutex.
	remotePtyRetryAt map[vfs.VFS]time.Time
	PtyMutex         sync.Mutex
	// localReflow records that the local shell's output may be reflowed on
	// a width change: its backend delivers long lines whole and the view is
	// f4's own terminal. Guarded by PtyMutex.
	localReflow    bool
	TermView       *terminal.TerminalView
	Parser         *terminal.AnsiParser
	terminalRedraw *terminal.TerminalRedrawScheduler

	// Process-environment updates use their own locks so an Apply from a
	// plugin cannot interleave a private assignment script with user input.
	processEnvironmentMu                sync.Mutex
	processEnvironmentWriteMu           sync.Mutex
	processEnvironmentGeneration        uint64
	pendingProcessEnvironmentGeneration uint64
	pendingProcessEnvironment           []vfs.ProcessEnvironmentChange
	processEnvironmentBusy              bool
	processEnvironmentDeliveryFailed    bool
	processEnvironmentInFlight          *processEnvironmentShellInFlight
	processEnvironmentOutputTail        []byte
	deferredProcessEnvironmentInput     []byte
	processEnvironmentClosed            bool

	lastAlt               bool
	lastBusy              bool
	lastShowPanels        bool
	userScreenChordActive bool
	// lastPtyW/lastPtyH remember the size last passed to SetPtySize.
	// ResizeConsole is also the generic re-layout entry point and runs with
	// the same w/h after menus, command start/finish (Show()'s isBusy flip),
	// panel toggles, etc. ResizePseudoConsole with an unchanged size still
	// makes ConPTY emit a repaint frame, which re-paints the just-echoed
	// command line a second time next to its live copy. Guard SetPtySize on
	// this instead of on TermView size: the PTY itself is created at a
	// hardcoded 80x24 (newPTYWithAPI) and must still receive its first real
	// size even when TermView is already there (the bootstrap ResizeConsole
	// runs before the PTY exists).
	lastPtyW, lastPtyH int

	LastAutoRefresh    time.Time
	LastKey            rune
	lastKeyEvent       time.Time
	CommandLineFocused bool
	// cmdRecords keeps the command history's records between keystrokes of
	// the completion menu (frame_cmdline_history.go).
	cmdRecords commandRecordsCache

	LastPtyPath string
	// shellDir sees the shell's directory around each command (frame_shellcwd.go).
	shellDir shellDirTracker
	// ptySyncTriedPath/ptySyncTriedVFS remember the last directory sync that
	// was sent to the shell but could not be confirmed (syncPTYDirectory
	// returned false: the folder needs sudo, so the unprivileged shell's own
	// cd is refused). Without it the per-frame check in Show finds
	// LastPtyPath still unset and re-sends the refused cd on every frame,
	// flooding the terminal with "cd: Permission denied" (f4#1255).
	ptySyncTriedPath string
	ptySyncTriedVFS  vfs.VFS
	// localShellStartDir is the directory the local shell was started in (f4's
	// own working directory, which the shell inherits); guarded by PtyMutex.
	// The first directory sync is skipped when the panel is already there
	// (docs/TERMINAL_JUNK_LOG.md, section 4).
	localShellStartDir string
	LastPtyVFS         vfs.VFS
	Closed             bool

	ShellMode             terminal.ShellMode
	HostConsoleActive     bool
	hostConsoleMu         sync.Mutex
	hostConsoleReplyState hostConsoleReplyState
	lastOverlayDraw       time.Time

	// Terminal mouse-selection state. Kept in PanelsFrame because
	// mouse routing lives here; the highlight and text extraction
	// live on the terminal.TerminalView itself.
	termSelDragging bool      // LMB gesture is waiting for its release
	termSelEscHeld  bool      // Esc key-down dismissed a highlight; swallow its key-up
	termSelClickN   int       // 1 / 2 / 3 for triple-click detection
	termSelClickAt  time.Time // time of the last click
	termSelClickX   int
	termSelClickY   int

	// Windows Console mouse records report button release as KeyDown=true with
	// ButtonState=0. Remember the button from the forwarded press so an SGR
	// terminal event can name the button being released (#1294).
	terminalMouseButton uint32
}

func (pf *PanelsFrame) Left() Panel  { return pf.Panels[0] }
func (pf *PanelsFrame) Right() Panel { return pf.Panels[1] }

// visualLeftFSP / visualRightFSP return the file panels resolved by
// their on-screen X-position rather than slot index. The Ctrl+U
// panel swap re-assigns pf.panels[0]/[1] but keeps the two frames
// where the user sees them, so index-based routing sends Ctrl+[/]
// to the wrong side after a swap. Sizing keeps both panels
// horizontal-adjacent whether or not one of them is hidden (see
// ResizeConsole), so a simple min-X pick is enough. A hidden panel
// still answers for its own side, as in far2l, where Ctrl+[ and
// Ctrl+] read LeftPanel / RightPanel regardless of visibility.
func (pf *PanelsFrame) VisualLeftFSP() *FileSystemPanel {
	a, _ := pf.Panels[0].(*FileSystemPanel)
	b, _ := pf.Panels[1].(*FileSystemPanel)
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	xA, _, _, _ := a.GetPosition()
	xB, _, _, _ := b.GetPosition()
	if xA <= xB {
		return a
	}
	return b
}

func (pf *PanelsFrame) VisualRightFSP() *FileSystemPanel {
	a, _ := pf.Panels[0].(*FileSystemPanel)
	b, _ := pf.Panels[1].(*FileSystemPanel)
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	xA, _, _, _ := a.GetPosition()
	xB, _, _, _ := b.GetPosition()
	if xA > xB {
		return a
	}
	return b
}
func (pf *PanelsFrame) Active() Panel  { return pf.Panels[pf.ActiveIdx] }
func (pf *PanelsFrame) Passive() Panel { return pf.Panels[1-pf.ActiveIdx] }

func NewPanelsFrame() *PanelsFrame {
	pf := &PanelsFrame{ActiveIdx: 1, WidePanel: -1, FolderHistoryPos: [2]int{-1, -1}}
	// The scheduler fires from a timer goroutine long after this returns, so it
	// must not read the vtui.FrameManager global then: a test that swaps the
	// manager back in its cleanup raced with it (TestIssue863OwnTerminal*, four
	// Race (shard 1) failures in a day, one on main). It redraws the manager
	// this frame was made for, which in the application is the only one.
	frames := vtui.FrameManager
	pf.terminalRedraw = terminal.NewTerminalRedrawScheduler(func() { frames.Redraw() })
	pf.SetHelp("Panels")
	pf.ShowKeyBar = true
	pf.ShowPanels = true
	pf.lastShowPanels = true
	pf.ShowLeftPanel = true
	pf.ShowRightPanel = true
	pf.WidthDecrement = config.App.WidthDecrement
	pf.LeftHeightDecrement = config.App.LeftHeightDecrement
	pf.RightHeightDecrement = config.App.RightHeightDecrement
	pf.ShellMode = terminal.ResolveShellMode(terminal.ShellModeConfig{
		ConsoleMode:      config.App.ConsoleMode,
		ConsoleOverlayUI: config.App.ConsoleOverlayUI,
	})
	vtui.DebugLog("SHELL: mode=%s cfg.ConsoleMode=%q cfg.ConsoleOverlayUI=%v view=%s backend=%q",
		pf.ShellMode, config.App.ConsoleMode, config.App.ConsoleOverlayUI,
		terminal.ConsoleViewStyleFor(pf.ShellMode), terminal.SelectedTTYBackend)

	pf.MenuBar = vtui.NewMenuBar(nil)
	pf.MenuBar.SetOwner(pf)
	pf.MenuBar.Items = pf.BuildMenuItems()
	// We no longer need pf.menuBar.OnCommand for routing!
	pf.CmdLine = cmdline.NewCommandLine(i18n.Msg("Panels.Prompt"))
	if config.App.NavigationMode == config.NavigationSearchFirst {
		pf.CmdLine.SetFocus(false)
	}
	pf.AttachCommandHistory()
	pf.KeyBar = vtui.NewKeyBar()
	pf.KeyBar.SetOwner(pf)

	pf.TermView = terminal.NewTerminalView(80, 24)
	// OSC titles are normally consumed by f4's terminal emulator.  KiTTY
	// extends the title protocol with local commands (for example,
	// "__cm:calc").  Preserve those private titles on the real terminal so a
	// shell function can continue to address the terminal emulator outside f4.
	// ShellModeHost already forwards the complete PTY stream before parsing it,
	// so forwarding here as well would duplicate the sequence.
	pf.TermView.OnTitleChange = func(title string) {
		if pf.ShellMode == terminal.ShellModeHost {
			return
		}
		if seq := kittyLocalCommandTitleSequence(title); len(seq) > 0 {
			vtui.WritePassthrough(seq)
		}
	}
	pf.TermView.OnBusyChange = pf.shellBusyChanged
	if terminal.WindowsShellSyntax() {
		pf.CmdSession = newCmdShellSession(pf)
		pf.TermView.OnShellMark = func(mark string, snap terminal.PromptSnapshot) {
			if pf.localShellIsActive() {
				pf.CmdSession.handleMark(mark, snap)
			}
		}
		logWindowsReflowRemoved()
	} else {
		pf.TermView.OnShellMark = func(mark string, _ terminal.PromptSnapshot) {
			pf.handlePOSIXShellMark(mark)
		}
	}
	// Parser will be fully initialized in initPTY once pty is ready
	pf.InitPTY()
	pf.TermView.Pty = pf.Pty
	installPanelDropTarget(pf)

	return pf
}

func (pf *PanelsFrame) SearchFirstMode() bool {
	return config.App.NavigationMode == config.NavigationSearchFirst
}

func isCommandFocusToggleKey(e *vtinput.InputEvent) bool {
	if e.VirtualKeyCode == vtinput.VK_OEM_3 {
		return true
	}
	// The gogpu backend currently has no KeyGrave -> VK mapping and emits
	// this physical key as a text-only event. Cover its English and Russian
	// layout output without treating arbitrary known virtual keys as toggles.
	return e.VirtualKeyCode == 0 && (e.Char == '`' || e.Char == 'ё')
}

// setCommandLineFocus changes the explicit input target used by search-first
// navigation. Classic and Vim modes intentionally retain their legacy focus
// model, where the active panel and command edit can both appear focused.
func (pf *PanelsFrame) SetCommandLineFocus(focused bool) {
	if !pf.SearchFirstMode() {
		return
	}
	pf.CommandLineFocused = focused
	// Enter can reset the saved search-first target while panels are hidden.
	// The visible console edit still owns the caret in the active workspace.
	pf.CmdLine.SetFocus(focused || (!pf.ShowPanels && pf.IsFocused()))
	for i, panel := range pf.Panels {
		if panel == nil {
			continue
		}
		panel.SetFocus(i == pf.ActiveIdx && !focused)
		if fsp, ok := panel.(*FileSystemPanel); ok {
			fsp.showInactiveCursor = i == pf.ActiveIdx && focused
		}
		if pf.AltPanels[i] != nil {
			pf.AltPanels[i].SetFocus(i == pf.ActiveIdx && !focused)
		}
	}
	vtui.FrameManager.Redraw()
}

// insertSelectedFileName is shared by the bindable Ctrl+Enter action and the
// frame-level safety net for a key event that bypasses hotkey dispatch. Keeping
// the operation here prevents a modified Enter from ever degrading into plain
// directory activation.
func (pf *PanelsFrame) InsertSelectedFileName() bool {
	return pf.insertFileNameOf(pf.GetActivePanel())
}

// InsertPassiveFileName is Ctrl+Shift+Enter: the name of the file under the
// cursor of the passive panel goes into the command line (docs/FAR2L_COMPAT.md,
// K-75).
func (pf *PanelsFrame) InsertPassiveFileName() bool {
	if pf.ActiveIdx < 0 || pf.ActiveIdx > 1 {
		return false
	}
	fsp, _ := pf.Panels[1-pf.ActiveIdx].(*FileSystemPanel)
	return pf.insertFileNameOf(fsp)
}

// InsertPassivePath is Ctrl+;: the full name of the file under the cursor of
// the passive panel goes into the command line (K-76).
func (pf *PanelsFrame) InsertPassivePath() bool {
	fsp := pf.passiveFSP()
	if fsp == nil {
		return false
	}
	path := CurrentPanelEntryPath(fsp)
	if path == "" {
		return false
	}
	pf.InsertPathToCmdLine(path)
	return true
}

// InsertActiveDirPath and InsertPassiveDirPath are Ctrl+Shift+[ and
// Ctrl+Shift+]: the folder of the active and of the passive panel (K-78).
func (pf *PanelsFrame) InsertActiveDirPath() bool {
	return pf.insertDirOf(pf.GetActivePanel())
}

func (pf *PanelsFrame) InsertPassiveDirPath() bool {
	return pf.insertDirOf(pf.passiveFSP())
}

func (pf *PanelsFrame) insertDirOf(fsp *FileSystemPanel) bool {
	if fsp == nil || fsp.Vfs == nil {
		return false
	}
	pf.InsertDirPathToCmdLine(fsp.Vfs.GetPath())
	return true
}

func (pf *PanelsFrame) passiveFSP() *FileSystemPanel {
	if pf.ActiveIdx < 0 || pf.ActiveIdx > 1 {
		return nil
	}
	fsp, _ := pf.Panels[1-pf.ActiveIdx].(*FileSystemPanel)
	return fsp
}

func (pf *PanelsFrame) insertFileNameOf(fsp *FileSystemPanel) bool {
	if fsp == nil {
		return false
	}
	name := fsp.GetSelectedName()
	if name == "" {
		return false
	}
	if fsp.GetRawSelectedName() == ".." {
		// GetSelectedName resolves the parent entry to its target path; use
		// the raw entry name to distinguish it from an ordinary filename.
		path := fsp.Vfs.GetPath()
		if path == "" {
			return false
		}
		// Far treats the parent entry as the current directory for path
		// insertion. Keep a separator so the user can continue the path.
		name = quoteDroppedPath(pathWithTrailingSeparator(path))
	} else {
		if !terminal.WindowsShellSyntax() {
			name = pf.dotSlashName(fsp, name)
		}
		// Escape spaces and special characters for shell commands.
		if strings.ContainsAny(name, " &|;<>()$`\\\"'") {
			if terminal.WindowsShellSyntax() {
				if !strings.HasPrefix(name, "\"") {
					name = "\"" + name + "\""
				}
			} else if !strings.HasPrefix(name, "'") {
				name = "'" + strings.ReplaceAll(name, "'", "'\\''") + "'"
			}
		}
	}
	// Keep the separator outside shell quoting so the next argument can follow.
	pf.CmdLine.InsertString(name + " ")
	vtui.DebugLog("[FIX:ctrl-enter] inserted file name with trailing space")
	return true
}

// dotSlashName adds the `./` that a POSIX shell needs to the name of the file
// under the panel cursor (f4#2235, see withDotSlash).
func (pf *PanelsFrame) dotSlashName(fsp *FileSystemPanel, name string) string {
	idx := fsp.GetCursorIndex()
	if idx < 0 || idx >= len(fsp.Entries) {
		return name
	}
	entry := fsp.Entries[idx]
	text := []rune(pf.CmdLine.Edit.GetText())
	pos := pf.CmdLine.Edit.CursorPos()
	if pos < 0 || pos > len(text) {
		pos = len(text)
	}
	return withDotSlash(name, string(text[:pos]), entry.IsExecutable, entry.IsDir, defaultCommandWrappers)
}

// applyNavigationMode resets transient focus when the setting is changed.
func (pf *PanelsFrame) ApplyNavigationMode() {
	pf.CommandLineFocused = false
	if pf.SearchFirstMode() {
		pf.CmdLine.SetFocus(false)
		pf.SetCommandLineFocus(false)
		return
	}
	pf.CmdLine.SetFocus(true)
	for i, panel := range pf.Panels {
		if panel != nil {
			panel.SetFocus(i == pf.ActiveIdx)
		}
		if fsp, ok := panel.(*FileSystemPanel); ok {
			fsp.showInactiveCursor = false
		}
	}
}
func IsAIPanel(panel Panel) bool {
	if fsp, ok := panel.(*FileSystemPanel); ok && fsp != nil && fsp.Vfs != nil {
		if tp, ok := fsp.Vfs.(vfs.TitleProvider); ok {
			return tp.GetTitle() == "ai"
		}
	}
	return false
}

// sideMenuText is the label of a side-menu row, with the first letter as its
// hotkey when the translation marks none; menuhotkeys settles clashes later.
func sideMenuText(key string) string {
	text := i18n.Msg(key)
	if strings.Contains(text, "&") {
		return text
	}
	return menuhotkeys.Auto(text)
}

// finishSideMenu settles the hotkeys of a side menu, so that what LeftMenu and
// RightMenu return never holds the default-hotkey marker.
func finishSideMenu(m vtui.MenuBarItem) vtui.MenuBarItem {
	bar := []vtui.MenuBarItem{m}
	menuhotkeys.UniqueBar(bar)
	return bar[0]
}

// extraViewModes are the modes a side menu lists after the four f4 always
// had: far2l's Ctrl+5 .. Ctrl+9 and Ctrl+0, in slot order (f4#410). Their
// commands, left and right, are appended at the end of appcmd's list.
var extraViewModes = [...]ViewMode{ViewMode5, ViewMode6, ViewMode7, ViewMode8, ViewMode9, ViewMode0}

var leftViewModeCommands = [len(extraViewModes)]int{
	appcmd.CmLeftViewMode5, appcmd.CmLeftViewMode6, appcmd.CmLeftViewMode7,
	appcmd.CmLeftViewMode8, appcmd.CmLeftViewMode9, appcmd.CmLeftViewMode0,
}

var rightViewModeCommands = [len(extraViewModes)]int{
	appcmd.CmRightViewMode5, appcmd.CmRightViewMode6, appcmd.CmRightViewMode7,
	appcmd.CmRightViewMode8, appcmd.CmRightViewMode9, appcmd.CmRightViewMode0,
}

// sideMenuBuiltinModeRows is how many mode rows come first in a side menu:
// Brief, Medium, Detailed and Wide.
const sideMenuBuiltinModeRows = 4

// withExtraViewModeRows puts a row for each of extraViewModes after the four
// built-in mode rows of a side menu. The rows are named by the mode slots, so
// a mode the user reshaped in Options -> File panel modes is chosen from the
// same place as the four preset ones.
func withExtraViewModeRows(commands [len(extraViewModes)]int, items []vtui.MenuItem) []vtui.MenuItem {
	rows := make([]vtui.MenuItem, len(extraViewModes))
	for i, mode := range extraViewModes {
		rows[i] = vtui.MenuItem{Text: menuhotkeys.Auto(panelViewModeName(mode.Key())), Command: commands[i]}
	}
	out := make([]vtui.MenuItem, 0, len(items)+len(rows))
	out = append(out, items[:sideMenuBuiltinModeRows]...)
	out = append(out, rows...)
	return append(out, items[sideMenuBuiltinModeRows:]...)
}

// sideMenuModeRows is the number of mode rows a side menu starts with: the
// separator that follows them is at that index. A menu bar mocked with fewer
// rows keeps just the four built-in ones.
func sideMenuModeRows(items []vtui.MenuItem) int {
	if n := sideMenuBuiltinModeRows + len(extraViewModes); len(items) > n && items[n].Separator {
		return n
	}
	return sideMenuBuiltinModeRows
}

// leftMenu builds the custom side menu for the left panel. View and
// sort modes act on a fixed side through Cm commands, so they stay
// command-routed rather than generated from the action registry.
func (pf *PanelsFrame) LeftMenu() vtui.MenuBarItem {
	return finishSideMenu(pf.leftMenu())
}

func (pf *PanelsFrame) leftMenu() vtui.MenuBarItem {
	if IsAIPanel(pf.Panels[0]) {
		return vtui.MenuBarItem{Label: menuhotkeys.Auto(i18n.Msg("Menu.Left")), SubItems: []vtui.MenuItem{
			{Text: "&1. " + i18n.Msg("Action.AI.ViewContext"), Command: appcmd.CmLeftAIContext, Shortcut: "Ctrl+1"},
			{Text: "&2. " + i18n.Msg("Action.AI.ViewChat"), Command: appcmd.CmLeftAIChat, Shortcut: "Ctrl+2"},
			{Text: "&3. " + i18n.Msg("Action.AI.ViewOut"), Command: appcmd.CmLeftAIOut, Shortcut: "Ctrl+3"},
			{Text: "&4. " + i18n.Msg("Action.AI.ViewMem"), Command: appcmd.CmLeftAIMem, Shortcut: "Ctrl+4"},
			{Separator: true},
			{Text: sideMenuText("Menu.Left.DriveMenu"), Command: appcmd.CmLeftDriveMenu, Shortcut: "Alt+F1"},
		}}
	}
	return vtui.MenuBarItem{Label: menuhotkeys.Auto(i18n.Msg("Menu.Left")), SubItems: withExtraViewModeRows(leftViewModeCommands, []vtui.MenuItem{
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.Left.Brief")), Command: appcmd.CmLeftBrief},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.Left.Medium")), Command: appcmd.CmLeftMedium},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.Left.Detailed")), Command: appcmd.CmLeftDetailed},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.Left.Wide")), Command: appcmd.CmLeftWide},
		{Separator: true},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.SortName")), Command: appcmd.CmLeftSortName},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.SortExt")), Command: appcmd.CmLeftSortExt},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.SortTime")), Command: appcmd.CmLeftSortTime},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.SortSize")), Command: appcmd.CmLeftSortSize},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.SortUnsorted")), Command: appcmd.CmLeftSortUnsorted},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.SortUseGroups")), Command: appcmd.CmLeftSortGroups},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.SortSelectedFirst")), Command: appcmd.CmLeftSortSelectedFirst},
		{Text: sideMenuText("Group.Menu"), Command: appcmd.CmLeftGroupMenu},
		{Separator: true},
		{Text: sideMenuText("Menu.Left.DriveMenu"), Command: appcmd.CmLeftDriveMenu, Shortcut: "Alt+F1"},
	})}
}

// rightMenu builds the custom side menu for the right panel.
func (pf *PanelsFrame) RightMenu() vtui.MenuBarItem {
	return finishSideMenu(pf.rightMenu())
}

func (pf *PanelsFrame) rightMenu() vtui.MenuBarItem {
	if IsAIPanel(pf.Panels[1]) {
		return vtui.MenuBarItem{Label: menuhotkeys.Auto(i18n.Msg("Menu.Right")), SubItems: []vtui.MenuItem{
			{Text: "&1. " + i18n.Msg("Action.AI.ViewContext"), Command: appcmd.CmRightAIContext, Shortcut: "Ctrl+1"},
			{Text: "&2. " + i18n.Msg("Action.AI.ViewChat"), Command: appcmd.CmRightAIChat, Shortcut: "Ctrl+2"},
			{Text: "&3. " + i18n.Msg("Action.AI.ViewOut"), Command: appcmd.CmRightAIOut, Shortcut: "Ctrl+3"},
			{Text: "&4. " + i18n.Msg("Action.AI.ViewMem"), Command: appcmd.CmRightAIMem, Shortcut: "Ctrl+4"},
			{Separator: true},
			{Text: sideMenuText("Menu.Right.DriveMenu"), Command: appcmd.CmRightDriveMenu, Shortcut: "Alt+F2"},
		}}
	}
	return vtui.MenuBarItem{Label: menuhotkeys.Auto(i18n.Msg("Menu.Right")), SubItems: withExtraViewModeRows(rightViewModeCommands, []vtui.MenuItem{
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.Left.Brief")), Command: appcmd.CmRightBrief},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.Left.Medium")), Command: appcmd.CmRightMedium},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.Left.Detailed")), Command: appcmd.CmRightDetailed},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.Left.Wide")), Command: appcmd.CmRightWide},
		{Separator: true},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.SortName")), Command: appcmd.CmRightSortName},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.SortExt")), Command: appcmd.CmRightSortExt},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.SortTime")), Command: appcmd.CmRightSortTime},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.SortSize")), Command: appcmd.CmRightSortSize},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.SortUnsorted")), Command: appcmd.CmRightSortUnsorted},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.SortUseGroups")), Command: appcmd.CmRightSortGroups},
		{Text: menuhotkeys.Auto(i18n.Msg("Menu.SortSelectedFirst")), Command: appcmd.CmRightSortSelectedFirst},
		{Text: sideMenuText("Group.Menu"), Command: appcmd.CmRightGroupMenu},
		{Separator: true},
		{Text: sideMenuText("Menu.Right.DriveMenu"), Command: appcmd.CmRightDriveMenu, Shortcut: "Alt+F2"},
	})}
}

// sessionMenuItems are the rows that act on f4 itself rather than on a panel:
// background, the workspaces and Exit. They end the Files menu, where they
// are reachable with the panels hidden too; the Left menu, which had them,
// is about the left panel (Alexey5112, f4#1784).
func sessionMenuItems() []vtui.MenuItem {
	return []vtui.MenuItem{
		{Text: i18n.Msg("FileOp.BtnBackground"), Command: appcmd.CmBackground},
		{Text: i18n.Msg("Action.Workspace.New"), Command: appcmd.CmWorkspaceNew, Shortcut: "Ctrl+N"},
		{Text: i18n.Msg("Action.Workspace.NewTerminal"), Command: appcmd.CmWorkspaceNewTerminal, Shortcut: "Ctrl+Shift+O"},
		{Text: i18n.Msg("Action.Workspace.Close"), Command: appcmd.CmWorkspaceClose, Shortcut: "Ctrl+W"},
		{Text: i18n.Msg("Menu.Exit"), Command: vtui.CmQuit},
	}
}

// appendSessionMenuItems puts sessionMenuItems at the end of the Files menu,
// after a separator.
func appendSessionMenuItems(items []vtui.MenuBarItem) []vtui.MenuBarItem {
	filesLabel := i18n.Msg("Menu.Shell.Files")
	for i := range items {
		if items[i].Label != filesLabel {
			continue
		}
		if len(items[i].SubItems) > 0 {
			items[i].SubItems = append(items[i].SubItems, vtui.MenuItem{Separator: true})
		}
		items[i].SubItems = append(items[i].SubItems, sessionMenuItems()...)
		break
	}
	return items
}

// appendTerminalMenuItems keeps terminal-specific log commands reachable from
// the ordinary Files menu while panels are hidden. The terminal actions use
// their Terminal-area shortcuts, so this changes only menu presentation.
func appendTerminalMenuItems(items []vtui.MenuBarItem) []vtui.MenuBarItem {
	terminalItems := BuildMenuBarItems("Terminal")
	if len(terminalItems) == 0 || len(terminalItems[0].SubItems) == 0 {
		return items
	}

	filesLabel := i18n.Msg("Menu.Shell.Files")
	for i := range items {
		if items[i].Label != filesLabel {
			continue
		}
		if len(items[i].SubItems) > 0 {
			items[i].SubItems = append(items[i].SubItems, vtui.MenuItem{Separator: true})
		}
		items[i].SubItems = append(items[i].SubItems, terminalItems[0].SubItems...)
		break
	}
	return items
}

// menuItemsCacheKey captures everything BuildMenuItems' output depends on,
// besides i18n.Msg's own table (i18nGen already covers that). It exists so
// BuildMenuItems can tell "nothing that could change the menu changed" apart
// from "vtui asked again this frame" without doing the work it would rather
// skip to find out. Every field is a plain comparable value on purpose:
// bools, an int, a couple of small structs and reflect.Type (a single pointer
// comparison) — nothing here allocates or walks a slice or map, so computing
// the key is cheap enough to do on every render frame.
type menuItemsCacheKey struct {
	showPanels bool
	activeIdx  int // which side File.Share/AI.NewSession/etc. ask about
	// leftVfsType/rightVfsType are the dynamic type of each side's VFS (or of
	// the panel itself, for a panel that is not a *FileSystemPanel). This one
	// field stands in for every "what can the active/left/right panel do"
	// Visible check the action table has (AI panel detection, File.Share,
	// File.ApplyCommand, File.FindDuplicates, File.RunRemoteCommand, and any
	// later one shaped the same way): they all key off what the VFS is, and
	// two panels backed by the same VFS type answer every one of those
	// checks identically.
	leftVfsType, rightVfsType reflect.Type
	// panelsAvailable is Panel.CompareFolders/Panel.SyncDirs's own Visible
	// check (both panels non-nil). In a frame pushed for rendering this is
	// always true, but BuildMenuItems is also reachable with a zero-value
	// PanelsFrame (tests, and the moment NewPanelsFrame builds its first
	// bar), so it is here rather than assumed.
	panelsAvailable bool
	macKeyboard     string // config.App.MacKeyboard (Settings.MacKeyboard)
	i18nGen         uint64 // i18n.Generation(): every label, menu title, etc.
	hotkeysGen      uint64 // keymap.GlobalHotkeysMgr.Generation(): the shortcut column
	appSignal       MenuContentSignalValue
}

// menuItemsCacheKeyNow computes pf's current menuItemsCacheKey.
func (pf *PanelsFrame) menuItemsCacheKeyNow() menuItemsCacheKey {
	key := menuItemsCacheKey{
		showPanels:      pf.ShowPanels,
		activeIdx:       pf.ActiveIdx,
		leftVfsType:     panelVfsType(pf.Panels[0]),
		rightVfsType:    panelVfsType(pf.Panels[1]),
		panelsAvailable: pf.Panels[0] != nil && pf.Panels[1] != nil,
		macKeyboard:     config.App.MacKeyboard,
		i18nGen:         i18n.Generation(),
		hotkeysGen:      keymap.GlobalHotkeysMgr.Generation(),
		appSignal:       GetMenuContentSignal(),
	}
	return key
}

// panelVfsType is the part of a panel that BuildMenuItems' generated Visible
// checks actually look at: not the panel itself (which never changes
// identity while its VFS is swapped, e.g. toggling the AI panel or entering
// an archive), but what its VFS can do. reflect.TypeOf of an interface value
// is a single word read, not an allocation.
func panelVfsType(p Panel) reflect.Type {
	fsp, ok := p.(*FileSystemPanel)
	if !ok || fsp == nil {
		return reflect.TypeOf(p)
	}
	return reflect.TypeOf(fsp.Vfs)
}

// buildMenuItems assembles the main menu: the custom Left/Right panel
// menus around the Files/Commands/Options menus generated from the
// action registry. With panels hidden, the ordinary Shell menu remains
// available so Options and panel actions do not disappear behind the
// terminal-log menu.
//
// The result is cached on pf, keyed by menuItemsCacheKeyNow: vtui's render
// loop calls GetMenuBar (and so this) on every frame regardless of whether
// anything the menu depends on changed, and rebuilding walks the whole action
// table plus menuhotkeys' hotkey-letter assignment, which is expensive enough
// that a held key repeating over a slow connection fell further and further
// behind redoing it every frame (#884). A cache hit returns the exact slice
// built last time; nothing here mutates it in place afterwards, except
// GetMenuBar's own checkmark refresh, which is unconditional and out of the
// cache's way.
func (pf *PanelsFrame) BuildMenuItems() []vtui.MenuBarItem {
	key := pf.menuItemsCacheKeyNow()
	if pf.menuItemsCacheValid && key == pf.menuItemsCacheKey {
		return pf.menuItemsCache
	}
	var items []vtui.MenuBarItem
	if !pf.ShowPanels {
		items = appendSessionMenuItems(appendTerminalMenuItems(BuildMenuBarItems("Shell")))
		menuhotkeys.UniqueBar(items)
	} else {
		items = []vtui.MenuBarItem{pf.LeftMenu()}
		items = append(items, appendSessionMenuItems(BuildMenuBarItems("Shell"))...)
		items = append(items, pf.RightMenu())
		// Also here, so that no menu ever holds the default-hotkey marker.
		menuhotkeys.UniqueBar(items)
	}
	pf.menuItemsCache = items
	pf.menuItemsCacheKey = key
	pf.menuItemsCacheValid = true
	return items
}

// GetMenuBar returns the main menu bar. The dimmed rows are refreshed on every
// call; checkmarks and shortcuts while the bar is up and otherwise at most every
// quarter of a second (menu_refresh.go), so they follow the active bindings and
// the current panel state; the items themselves come from BuildMenuItems, which
// only rebuilds them when something they depend on actually changed.
//
// A frame that was not built by NewPanelsFrame may have no bar, and then
// it provides none: nil is how vtui's GetActiveMenuBar learns to look
// further down the stack, and UpdateMenuCheckmarks already treats a nil
// bar the same way. The key router asks for the active bar on every key
// since #1144, so this is reached for any such frame that gets a key.
func (pf *PanelsFrame) GetMenuBar() *vtui.MenuBar {
	if pf.MenuBar == nil {
		return nil
	}
	pf.MenuBar.Items = pf.BuildMenuItems()
	// A cache hit returns the rows as they were built, with the dimmed flags
	// of that moment; those follow the cursor and the selection, which the
	// cache key does not cover.
	RefreshMenuRowStates(pf.MenuBar.Items)
	now := time.Now()
	// Items built anew come without checkmarks, so they are always set.
	rebuilt := len(pf.MenuBar.Items) == 0 || &pf.MenuBar.Items[0] != pf.menuRefresh.first
	if !rebuilt && !pf.menuRefresh.due(pf.MenuBar.Active, now) {
		return pf.MenuBar
	}
	pf.menuRefresh.set(now)
	if len(pf.MenuBar.Items) > 0 {
		pf.menuRefresh.first = &pf.MenuBar.Items[0]
	}
	pf.UpdateMenuCheckmarks()
	// After the checkmarks: they set the text of the left and right side
	// menus' rows again (the first and last menus — see UpdateMenuCheckmarks), which is
	// the only thing that can leave a bare autoMarker in the text since
	// BuildMenuItems last ran menuhotkeys.UniqueBar over the whole bar. Redo
	// that letter assignment for just those two menus rather than the whole
	// bar: re-running it on Files/Commands/Options/the top-level labels,
	// which UpdateMenuCheckmarks did not touch, is idempotent (they are
	// already conflict-free) but not free, and doing it on every frame is
	// exactly what made #884 slow.
	if pf.ShowPanels && len(pf.MenuBar.Items) >= 2 {
		menuhotkeys.Unique(pf.MenuBar.Items[0].SubItems)
		menuhotkeys.Unique(pf.MenuBar.Items[len(pf.MenuBar.Items)-1].SubItems)
	}
	return pf.MenuBar
}

func getMenuText(current, target ViewMode, label string) string {
	if current == target {
		return "√" + label
	}
	return " " + label
}

func getSortMenuText(current, target SortMode, label string) string {
	if current == target {
		return "√" + label
	}
	return " " + label
}

// getToggleMenuText marks an on/off menu row the same way the mode rows are
// marked, so the side menus stay visually consistent.
func getToggleMenuText(on bool, label string) string {
	if on {
		return "√" + label
	}
	return " " + label
}

var CommandToActionName = map[int]string{
	appcmd.CmLeftBrief:              "Panel.Left.ViewBrief",
	appcmd.CmLeftMedium:             "Panel.Left.ViewMedium",
	appcmd.CmLeftDetailed:           "Panel.Left.ViewDetailed",
	appcmd.CmLeftWide:               "Panel.Left.ViewWide",
	appcmd.CmRightBrief:             "Panel.Right.ViewBrief",
	appcmd.CmRightMedium:            "Panel.Right.ViewMedium",
	appcmd.CmRightDetailed:          "Panel.Right.ViewDetailed",
	appcmd.CmRightWide:              "Panel.Right.ViewWide",
	appcmd.CmLeftViewMode5:          "Panel.Left.ViewMode5",
	appcmd.CmLeftViewMode6:          "Panel.Left.ViewMode6",
	appcmd.CmLeftViewMode7:          "Panel.Left.ViewMode7",
	appcmd.CmLeftViewMode8:          "Panel.Left.ViewMode8",
	appcmd.CmLeftViewMode9:          "Panel.Left.ViewMode9",
	appcmd.CmLeftViewMode0:          "Panel.Left.ViewMode0",
	appcmd.CmRightViewMode5:         "Panel.Right.ViewMode5",
	appcmd.CmRightViewMode6:         "Panel.Right.ViewMode6",
	appcmd.CmRightViewMode7:         "Panel.Right.ViewMode7",
	appcmd.CmRightViewMode8:         "Panel.Right.ViewMode8",
	appcmd.CmRightViewMode9:         "Panel.Right.ViewMode9",
	appcmd.CmRightViewMode0:         "Panel.Right.ViewMode0",
	appcmd.CmLeftSortName:           "Panel.Left.SortByName",
	appcmd.CmLeftSortExt:            "Panel.Left.SortByExt",
	appcmd.CmLeftSortTime:           "Panel.Left.SortByTime",
	appcmd.CmLeftSortSize:           "Panel.Left.SortBySize",
	appcmd.CmLeftSortUnsorted:       "Panel.Left.SortUnsorted",
	appcmd.CmLeftSortGroups:         "Panel.Left.SortUseGroups",
	appcmd.CmLeftSortSelectedFirst:  "Panel.Left.SortSelectedFirst",
	appcmd.CmLeftGroupMenu:          "Panel.Left.GroupMenu",
	appcmd.CmRightSortName:          "Panel.Right.SortByName",
	appcmd.CmRightSortExt:           "Panel.Right.SortByExt",
	appcmd.CmRightSortTime:          "Panel.Right.SortByTime",
	appcmd.CmRightSortSize:          "Panel.Right.SortBySize",
	appcmd.CmRightSortUnsorted:      "Panel.Right.SortUnsorted",
	appcmd.CmRightSortGroups:        "Panel.Right.SortUseGroups",
	appcmd.CmRightSortSelectedFirst: "Panel.Right.SortSelectedFirst",
	appcmd.CmRightGroupMenu:         "Panel.Right.GroupMenu",
	appcmd.CmLeftAIContext:          "AI.Left.ViewContext",
	appcmd.CmLeftAIChat:             "AI.Left.ViewChat",
	appcmd.CmLeftAIOut:              "AI.Left.ViewOut",
	appcmd.CmLeftAIMem:              "AI.Left.ViewMem",
	appcmd.CmRightAIContext:         "AI.Right.ViewContext",
	appcmd.CmRightAIChat:            "AI.Right.ViewChat",
	appcmd.CmRightAIOut:             "AI.Right.ViewOut",
	appcmd.CmRightAIMem:             "AI.Right.ViewMem",
	appcmd.CmBackground:             "App.Background",
	appcmd.CmWorkspaceNew:           "Workspace.New",
	appcmd.CmWorkspaceNewTerminal:   "Workspace.NewTerminal",
	appcmd.CmWorkspaceClose:         "Workspace.Close",
	appcmd.CmLeftDriveMenu:          "Panel.LeftDriveMenu",
	appcmd.CmRightDriveMenu:         "Panel.RightDriveMenu",
	vtui.CmQuit:                     "App.Quit",
	appcmd.CmView:                   "File.View",
	appcmd.CmEdit:                   "File.Edit",
	appcmd.CmCopy:                   "File.Copy",
	appcmd.CmMove:                   "File.Move",
	appcmd.CmMkDir:                  "File.MakeDir",
	appcmd.CmDelete:                 "File.Delete",
	appcmd.CmFindFile:               "File.Find",
	appcmd.CmBookmarks:              "Panel.Bookmarks",
	appcmd.CmPanelSettings:          "Settings.Panel",
	appcmd.CmEditorSettings:         "Settings.Editor",
	appcmd.CmColorerSettings:        "Settings.Colorer",
	appcmd.CmAppearanceSettings:     "Settings.Appearance",
	appcmd.CmConfirmationsSettings:  "Settings.Confirmations",
	appcmd.CmLanguage:               "Settings.Language",
	appcmd.CmHelpLanguage:           "Settings.HelpLanguage",
	appcmd.CmPlugins:                "Settings.Plugins",
}

// Fixed-side menu commands intentionally have exact action IDs above so every
// user-invokable item is represented in the registry. Their shortcut column,
// however, keeps showing the active-panel bindings used by Ctrl+1..4 and
// Ctrl+F3..F7; the fixed-side actions themselves do not claim extra keys.
var commandShortcutActionName = map[int]string{
	appcmd.CmLeftBrief:              "Panel.ViewBrief",
	appcmd.CmLeftMedium:             "Panel.ViewMedium",
	appcmd.CmLeftDetailed:           "Panel.ViewDetailed",
	appcmd.CmLeftWide:               "Panel.ViewWide",
	appcmd.CmRightBrief:             "Panel.ViewBrief",
	appcmd.CmRightMedium:            "Panel.ViewMedium",
	appcmd.CmRightDetailed:          "Panel.ViewDetailed",
	appcmd.CmRightWide:              "Panel.ViewWide",
	appcmd.CmLeftViewMode5:          "Panel.ViewMode5",
	appcmd.CmLeftViewMode6:          "Panel.ViewMode6",
	appcmd.CmLeftViewMode7:          "Panel.ViewMode7",
	appcmd.CmLeftViewMode8:          "Panel.ViewMode8",
	appcmd.CmLeftViewMode9:          "Panel.ViewMode9",
	appcmd.CmLeftViewMode0:          "Panel.ViewMode0",
	appcmd.CmRightViewMode5:         "Panel.ViewMode5",
	appcmd.CmRightViewMode6:         "Panel.ViewMode6",
	appcmd.CmRightViewMode7:         "Panel.ViewMode7",
	appcmd.CmRightViewMode8:         "Panel.ViewMode8",
	appcmd.CmRightViewMode9:         "Panel.ViewMode9",
	appcmd.CmRightViewMode0:         "Panel.ViewMode0",
	appcmd.CmLeftSortName:           "Panel.SortByName",
	appcmd.CmLeftSortExt:            "Panel.SortByExt",
	appcmd.CmLeftSortTime:           "Panel.SortByTime",
	appcmd.CmLeftSortSize:           "Panel.SortBySize",
	appcmd.CmLeftSortUnsorted:       "Panel.SortUnsorted",
	appcmd.CmLeftSortGroups:         "Panel.SortUseGroups",
	appcmd.CmLeftSortSelectedFirst:  "Panel.SortSelectedFirst",
	appcmd.CmLeftGroupMenu:          "Panel.GroupMenu",
	appcmd.CmRightSortName:          "Panel.SortByName",
	appcmd.CmRightSortExt:           "Panel.SortByExt",
	appcmd.CmRightSortTime:          "Panel.SortByTime",
	appcmd.CmRightSortSize:          "Panel.SortBySize",
	appcmd.CmRightSortUnsorted:      "Panel.SortUnsorted",
	appcmd.CmRightSortGroups:        "Panel.SortUseGroups",
	appcmd.CmRightSortSelectedFirst: "Panel.SortSelectedFirst",
	appcmd.CmRightGroupMenu:         "Panel.GroupMenu",
}

func (pf *PanelsFrame) UpdateMenuCheckmarks() {
	if pf.Panels[0] == nil || pf.Panels[1] == nil || pf.MenuBar == nil || !pf.ShowPanels || len(pf.MenuBar.Items) < 2 {
		return
	}
	rightMenuIndex := len(pf.MenuBar.Items) - 1
	if len(pf.MenuBar.Items[0].SubItems) < 10 || len(pf.MenuBar.Items[rightMenuIndex].SubItems) < 10 {
		return
	}

	lMode, rMode := ViewModeMedium, ViewModeMedium
	lSort, rSort := SortName, SortName
	lGroups, rGroups := false, false
	lSelectedFirst, rSelectedFirst := false, false
	if fsp, ok := pf.Panels[0].(*FileSystemPanel); ok {
		lMode = fsp.ViewMode
		lSort = fsp.SortMode
		lGroups = fsp.UseSortGroups
		lSelectedFirst = fsp.SortSelectedFirst
	}
	if fsp, ok := pf.Panels[1].(*FileSystemPanel); ok {
		rMode = fsp.ViewMode
		rSort = fsp.SortMode
		rGroups = fsp.UseSortGroups
		rSelectedFirst = fsp.SortSelectedFirst
	}

	if pf.Wide && pf.WidePanel == 0 {
		lMode = ViewModeWide
		if fsp, ok := pf.Panels[0].(*FileSystemPanel); ok {
			lMode = fsp.WideViewMode()
		}
	}
	if pf.Wide && pf.WidePanel == 1 {
		rMode = ViewModeWide
		if fsp, ok := pf.Panels[1].(*FileSystemPanel); ok {
			rMode = fsp.WideViewMode()
		}
	}
	modeItems := []struct {
		mode ViewMode
		key  string
	}{{ViewModeBrief, "Brief"}, {ViewModeMedium, "Medium"}, {ViewModeDetailed, "Detailed"}, {ViewModeWide, "Wide"}}
	for i, item := range modeItems {
		label := menuhotkeys.Auto(i18n.Msg("Menu.Left." + item.key))
		if name := PanelViewModeCustomName(item.mode); name != "" {
			label = menuhotkeys.Auto(name)
		}
		pf.MenuBar.Items[0].SubItems[i].Text = getMenuText(lMode, item.mode, label)
		pf.MenuBar.Items[rightMenuIndex].SubItems[i].Text = getMenuText(rMode, item.mode, label)
	}
	// The rows for far2l's other six modes (f4#410) sit right after the four
	// above; the sort rows follow the separator that ends the mode rows.
	lModeRows, rModeRows := sideMenuModeRows(pf.MenuBar.Items[0].SubItems), sideMenuModeRows(pf.MenuBar.Items[rightMenuIndex].SubItems)
	for i, mode := range extraViewModes {
		label := menuhotkeys.Auto(panelViewModeName(mode.Key()))
		if lModeRows > sideMenuBuiltinModeRows {
			pf.MenuBar.Items[0].SubItems[sideMenuBuiltinModeRows+i].Text = getMenuText(lMode, mode, label)
		}
		if rModeRows > sideMenuBuiltinModeRows {
			pf.MenuBar.Items[rightMenuIndex].SubItems[sideMenuBuiltinModeRows+i].Text = getMenuText(rMode, mode, label)
		}
	}
	for i, item := range []struct {
		mode SortMode
		key  string
	}{{SortName, "SortName"}, {SortExt, "SortExt"}, {SortTime, "SortTime"}, {SortSize, "SortSize"}, {SortUnsorted, "SortUnsorted"}} {
		pf.MenuBar.Items[0].SubItems[lModeRows+1+i].Text = getSortMenuText(lSort, item.mode, menuhotkeys.Auto(i18n.Msg("Menu."+item.key)))
		pf.MenuBar.Items[rightMenuIndex].SubItems[rModeRows+1+i].Text = getSortMenuText(rSort, item.mode, menuhotkeys.Auto(i18n.Msg("Menu."+item.key)))
	}

	// The sort-group toggle sits right after the sort modes; a mock menu bar
	// built with fewer rows (tests) simply keeps its own text.
	lGroupRow, rGroupRow := lModeRows+6, rModeRows+6
	if len(pf.MenuBar.Items[0].SubItems) > lGroupRow && len(pf.MenuBar.Items[rightMenuIndex].SubItems) > rGroupRow {
		groupLabel := menuhotkeys.Auto(i18n.Msg("Menu.SortUseGroups"))
		pf.MenuBar.Items[0].SubItems[lGroupRow].Text = getToggleMenuText(lGroups, groupLabel)
		pf.MenuBar.Items[rightMenuIndex].SubItems[rGroupRow].Text = getToggleMenuText(rGroups, groupLabel)
	}

	// The "selected first" toggle sits right after the sort-group toggle, for the
	// same reason and with the same test-friendly guard.
	if len(pf.MenuBar.Items[0].SubItems) > lGroupRow+1 && len(pf.MenuBar.Items[rightMenuIndex].SubItems) > rGroupRow+1 {
		selectedLabel := menuhotkeys.Auto(i18n.Msg("Menu.SortSelectedFirst"))
		pf.MenuBar.Items[0].SubItems[lGroupRow+1].Text = getToggleMenuText(lSelectedFirst, selectedLabel)
		pf.MenuBar.Items[rightMenuIndex].SubItems[rGroupRow+1].Text = getToggleMenuText(rSelectedFirst, selectedLabel)
	}

	// Update shortcuts dynamically from the action registry. Framework-owned
	// native keys are intentionally absent from keymap.HotkeyManager defaults, but
	// custom side menus must still advertise them (issue #651).
	if hm := keymap.GlobalHotkeysMgr; hm != nil {
		area := "Shell"
		for i := range pf.MenuBar.Items {
			for j := range pf.MenuBar.Items[i].SubItems {
				sub := &pf.MenuBar.Items[i].SubItems[j]
				if actName, ok := CommandToActionName[sub.Command]; ok {
					if shortcutAction, exists := commandShortcutActionName[sub.Command]; exists {
						actName = shortcutAction
					}
					sub.Shortcut = keymap.MenuShortcutsForAction(area, actName)
				}
			}
		}
	}
}

// osHostname is os.Hostname behind a seam so prompt tests can pin a value:
// real hostnames range from "mac" to a CI runner's 60-character UUID soup.
var osHostname = os.Hostname

func (pf *PanelsFrame) BuildPrompt() []vtui.CharInfo {
	var path string
	var vfsTitle string
	if fsp, ok := pf.Active().(*FileSystemPanel); ok {
		path = fsp.PersistentPath()
		if fsp.ProviderOpenTask != nil {
			if colon := strings.IndexByte(path, ':'); colon > 0 {
				vfsTitle = path[:colon]
			}
		} else if tp, ok := fsp.Vfs.(vfs.TitleProvider); ok {
			vfsTitle = tp.GetTitle()
		}
	}
	gitLabel := ""
	if path != "" && vfsTitle == "" && !promptFormatEnabled(vfsTitle) {
		if branch := promptGitBranch(path); branch != "" {
			gitLabel = "{" + branch + "}"
		}
	}

	usr, _ := user.Current()
	username := "user"
	home := ""
	if usr != nil {
		username = usr.Username
		// On Windows, username often contains host or domain (e.g. "HOST\User")
		if idx := strings.LastIndex(username, "\\"); idx != -1 {
			username = username[idx+1:]
		}
		home = usr.HomeDir
	}

	host, _ := osHostname()
	if host == "" {
		host = "localhost"
	}

	userHostStr := username + "@" + host
	if vfsTitle != "" {
		userHostStr = vfsTitle
		home = "" // Do not use local home dir replacement for remote paths
	}

	displayPath := path
	if home != "" && strings.HasPrefix(displayPath, home) {
		displayPath = "~" + displayPath[len(home):]
	}

	sepStr := ":"
	suffixStr := "$ "

	if terminal.WindowsShellSyntax() {
		sepStr = " "
		suffixStr = ">"
		// Windows prompt usually displays the absolute path without '~'
		displayPath = path
	}
	// Some virtual filesystems expose a complete visual path whose root already
	// contains their title (for example "Account:\\Folder"). Keep the coloured
	// title prefix, but do not duplicate it before the path.
	if vfsTitle != "" && strings.HasPrefix(displayPath, vfsTitle+":") {
		displayPath = strings.TrimPrefix(displayPath, vfsTitle)
		sepStr = ""
	}

	maxPromptLen := pf.LastW / 2
	if maxPromptLen < 30 {
		maxPromptLen = pf.LastW - 15
	}
	if maxPromptLen < 15 {
		maxPromptLen = 15
	}

	// A configured format string replaces the layout below outright: it says
	// where the user, the host and the path go, and in what company. The
	// budget is the same one, so a long path is still shortened to fit.
	if promptFormatEnabled(vfsTitle) {
		spans := promptFormatSpans(path, home, username, host, maxPromptLen)
		if pf.SearchFirstMode() && pf.ShowPanels && !pf.CommandLineFocused {
			return promptSpansInactive(spans)
		}
		return promptSpansToCharInfo(spans, vtui.Palette[theme.ColCommandLinePrompt])
	}

	// The user@host prefix gets at most half the budget: a long hostname
	// (CI runners, corporate DHCP names) otherwise pushes the prompt past
	// maxPromptLen no matter how hard the path is truncated.
	if maxUserHost := maxPromptLen / 2; runewidth.StringWidth(userHostStr) > maxUserHost {
		userHostStr = vtui.TruncateMiddle(userHostStr, maxUserHost)
	}

	maxGitLabelWidth := maxPromptLen - runewidth.StringWidth(userHostStr) - runewidth.StringWidth(sepStr) - runewidth.StringWidth(suffixStr) - 10
	if maxGitLabelWidth < 0 {
		maxGitLabelWidth = 0
	}
	if runewidth.StringWidth(gitLabel) > maxGitLabelWidth {
		gitLabel = vtui.TruncateMiddle(gitLabel, maxGitLabelWidth)
	}

	maxPathLen := maxPromptLen - runewidth.StringWidth(userHostStr) - runewidth.StringWidth(sepStr) - runewidth.StringWidth(gitLabel) - runewidth.StringWidth(suffixStr)
	if maxPathLen < 10 {
		maxPathLen = 10
	}

	if runewidth.StringWidth(displayPath) > maxPathLen {
		displayPath = vtui.TruncateMiddle(displayPath, maxPathLen)
	}

	if pf.SearchFirstMode() && pf.ShowPanels && !pf.CommandLineFocused {
		plainPrompt := userHostStr + sepStr + displayPath + gitLabel + suffixStr
		return vtui.StringToCharInfo(plainPrompt, vtui.Palette[theme.ColCommandLineInactivePrompt])
	}

	baseAttr := vtui.Palette[theme.ColCommandLinePrompt]
	// The user@host part and the path have colours of their own (CommandLine.User,
	// CommandLine.Path, f4#234); the separators and the suffix stay on
	// CommandLine.Prefix, so the prompt follows the active theme.
	userAttr := vtui.Palette[theme.ColCommandLineUser]
	pathAttr := vtui.Palette[theme.ColCommandLinePath]

	var prompt []vtui.CharInfo
	prompt = append(prompt, vtui.StringToCharInfo(userHostStr, userAttr)...)
	prompt = append(prompt, vtui.StringToCharInfo(sepStr, baseAttr)...)
	prompt = append(prompt, vtui.StringToCharInfo(displayPath, pathAttr)...)
	prompt = append(prompt, vtui.StringToCharInfo(gitLabel, baseAttr)...)
	prompt = append(prompt, vtui.StringToCharInfo(suffixStr, baseAttr)...)

	return prompt
}

// localPTY reads the local terminal.PTY under the mutex initPTY publishes it with.
// The read has to be locked and not merely nil checked: an interface value
// is two words wide, and a racing reader can see the type word of a *terminal.PTY
// with the data word still zero. Such a value passes an "!= nil" guard and
// then calls the method on a nil receiver, which is how F10 pressed in the
// first milliseconds of a session used to crash inside terminal.PTY.Close while the
// shell was still being spawned.
func (pf *PanelsFrame) localPTY() terminal.PtyBackend {
	pf.PtyMutex.Lock()
	defer pf.PtyMutex.Unlock()
	return pf.Pty
}

// takeLocalPTY hands the local terminal.PTY to the caller and clears the field, so a
// shutdown path owns it outright: whoever gets it closes it, and a second
// path finds nothing left to close twice.
func (pf *PanelsFrame) takeLocalPTY() terminal.PtyBackend {
	pf.PtyMutex.Lock()
	defer pf.PtyMutex.Unlock()
	pty := pf.Pty
	pf.Pty = nil
	return pty
}

// SpawnLocalShellPTY gates initPTY's fork of the user's shell. Tests turn
// it off in TestMain: 185 frames spawned per test run each forked a real
// shell, and the leaked ptys exhausted macOS's ptmx_max (511), killing
// unrelated terminal.PTY tests with ENXIO ("device not configured").
var SpawnLocalShellPTY = true

// newLocalPTY is a seam for the session lifecycle tests. Production always
// uses the platform terminal.PTY implementation; tests can provide a controllable
// backend without allocating a real terminal.
var newLocalPTY = func() (terminal.PtyBackend, error) {
	return terminal.NewLocalPTY()
}

// resetLocalShell tears down the current local shell and starts a fresh one.
// The shell itself is the persistent session used by the command line; reset
// is deliberately explicit so a plain `exit` can clear all shell-local state
// without asking the parent process that launched f4 to do anything.
func (pf *PanelsFrame) resetLocalShell() bool {
	return pf.restartLocalShell(false)
}

// localShellGone is what the read loop reports when the local shell's output
// ends: the shell process has exited on its own. On Windows that is what
// `exit` inside a batch file does -- cmd runs batch files in-process, so the
// exit ends cmd itself, not just the batch (issue #409; `exit /b` ends only
// the batch). Nothing can come back from that shell: no prompt to end the
// command, no process for Ctrl+C or Ctrl+Break to reach. So the execution is
// ended here, the panels come back, and a fresh shell is started with the
// screen left as the old one left it, so the batch's output stays readable.
//
// Runs on the UI goroutine. A shell that was replaced deliberately
// (resetLocalShell) or taken by shutdown is no longer the local terminal.PTY by the
// time its read loop ends, and is left alone.
func (pf *PanelsFrame) localShellGone(p terminal.PtyBackend) {
	if !pf.isLocalPTY(p) {
		return
	}
	vtui.DebugLog("PTY: local shell exited on its own; ending the command and starting a fresh shell")
	// Whatever was queued behind the running command belongs to the shell
	// that just died; it is not replayed into the fresh one.
	pf.afterExecution = nil
	if pf.Executing {
		pf.endExecution()
	}
	pf.restartLocalShell(true)
}

// restartLocalShell replaces the local shell. keepScreen leaves the terminal
// contents in place (with the cursor moved to a fresh line) instead of
// clearing them; a typed `exit` wants a clean screen, a shell that died under
// a batch file wants the batch's output kept.
func (pf *PanelsFrame) restartLocalShell(keepScreen bool) bool {
	pf.processEnvironmentWriteMu.Lock()
	pty := pf.localPTY()
	if pty == nil {
		pf.processEnvironmentWriteMu.Unlock()
		return false
	}

	pf.PtyMutex.Lock()
	if pf.Pty != pty {
		pf.PtyMutex.Unlock()
		pf.processEnvironmentWriteMu.Unlock()
		return false
	}
	pf.Pty = nil
	pf.PtyMutex.Unlock()
	pf.processEnvironmentWriteMu.Unlock()

	// An environment update may have been serialized for the old shell. Put it
	// back in the pending queue so the new shell receives it, and release the
	// old transport's temporary files immediately instead of waiting for the
	// acknowledgement timeout.
	pf.processEnvironmentMu.Lock()
	inFlight := pf.processEnvironmentInFlight
	pf.processEnvironmentInFlight = nil
	if inFlight != nil {
		if inFlight.timeout != nil {
			inFlight.timeout.Stop()
		}
		pf.pendingProcessEnvironment = terminal.CoalesceProcessEnvironmentChanges(append(
			terminal.CloneProcessEnvironmentChanges(inFlight.changes),
			pf.pendingProcessEnvironment...,
		))
		if inFlight.generation > pf.pendingProcessEnvironmentGeneration {
			pf.pendingProcessEnvironmentGeneration = inFlight.generation
		}
	}
	pf.processEnvironmentBusy = false
	pf.processEnvironmentDeliveryFailed = false
	pf.processEnvironmentOutputTail = nil
	pf.deferredProcessEnvironmentInput = nil
	pf.processEnvironmentMu.Unlock()
	if inFlight != nil && inFlight.cleanup != nil {
		inFlight.cleanup()
	}
	if inFlight != nil && inFlight.muted && pf.TermView != nil {
		pf.TermView.SetMuted(false)
	}

	_ = pty.Close()

	pf.Executing = false
	pf.afterExecution = nil
	pf.TermView.ResetKeyboardProtocols()
	pf.ShellPromptReady = false
	pf.ignoreNextPrompt = false
	pf.ReturnToPanels = false
	pf.workspaceCommandTitle = ""
	pf.LastPtyPath = ""
	pf.ptySyncTriedPath, pf.ptySyncTriedVFS = "", nil
	if pf.CmdSession != nil {
		pf.CmdSession.close()
		pf.CmdSession = newCmdShellSession(pf)
	}
	pf.LastPtyVFS = nil
	if pf.TermView != nil {
		pf.TermView.SetMuted(false)
		pf.TermView.Pty = nil
		if keepScreen {
			if pf.TermView.UseAltScreen {
				pf.TermView.ResetBuffer(pf.TermView.Width, pf.TermView.Height)
			} else if pf.TermView.CursorX != 0 {
				parser := terminal.NewAnsiParser(pf.TermView, nil)
				parser.Process([]byte("\r\n"))
			}
		} else {
			pf.TermView.ResetBuffer(pf.TermView.Width, pf.TermView.Height)
		}
	}
	pf.Parser = terminal.NewAnsiParser(pf.TermView, nil)
	pf.Parser.ReplyTo = pf.activeReplyPTY
	pf.InitPTY()
	return true
}

func (pf *PanelsFrame) InitPTY() {
	// Always initialize the parser to prevent nil dereference
	pf.Parser = terminal.NewAnsiParser(pf.TermView, nil)
	pf.Parser.ReplyTo = pf.activeReplyPTY
	// Every cd /d line f4 types goes through WritePTY, which announces its
	// echo; only that echo loses the prefix (#1376).
	pf.Parser.TrackWindowsSyncEcho()

	if !SpawnLocalShellPTY {
		return
	}

	// Read on the goroutine that starts this work, not inside it: the
	// work outlives the call, and reading the global from it races
	// anything that reassigns vtui.FrameManager meanwhile. The geometry
	// is computed here too, on the UI thread: ownTermGeometry and
	// CellSize read UI state (ShowKeyBar, ShellMode, TermView) that the
	// background goroutine must not touch.
	uiFrames := vtui.FrameManager
	topInset := uiFrames.WorkspaceTopInset()
	screenW := uiFrames.GetScreenSize()
	screenH := uiFrames.GetScreenHeight()
	vw, vh := pf.ownTermGeometry(screenW, screenH, topInset)
	cw, ch := pf.TermView.CellSize()
	tvW, tvH := pf.TermView.Size()
	go func() {
		pf.PtyMutex.Lock()
		if pf.Closed {
			pf.PtyMutex.Unlock()
			return
		}
		p := pf.Pty
		pf.PtyMutex.Unlock()

		if p == nil {
			var err error
			p, err = newLocalPTY()
			if err != nil {
				vtui.DebugLog("PTY: Failed to allocate local term.PTY: %v", err)
				terminal.LogPTYDiagnostics()
				pf.reportLocalPTYFailure(err)
				return
			}

			// newPTYWithAPI creates the ConPTY at a hardcoded 80x24. Resize
			// it to the real terminal geometry BEFORE the shell starts, so
			// cmd.exe never writes 80x24-anchored coordinates into the
			// already-grown grid. Otherwise the parser lays that banner/prompt
			// out at the wrong rows (ghost copy; gravity then anchors the
			// prompt in the middle of a tall window, #1673). Running `cls`
			// after startup hides the bug because ED2 resets both sides.
			//
			// TermView is already sized by bootstrap ResizeConsole (it
			// resizes TermView regardless of PTY existence). lastPtyW/lastPtyH
			// are UI-thread fields and are intentionally NOT set here — the
			// shell-start PostTask and the first ResizeConsole record the
			// size on their own. The vw/vh/cw/ch geometry was computed on
			// the UI thread before this goroutine started.
			terminal.SetPtySize(p, vw, vh, cw, ch)
			vtui.DebugLog("PTY_INIT_SIZE: ConPTY resized to %dx%d (cell %dx%d) before shell start (screen %dx%d, TermView %dx%d)", vw, vh, cw, ch, screenW, screenH, tvW, tvH)

			if terminal.WindowsShellSyntax() {
				os.Setenv("PROMPT", windowsShellPrompt)
			}
			inheritedEnvironmentGeneration := terminal.GlobalProcessEnvironment.CurrentGeneration()

			shell := terminal.GetSystemShell()
			args := terminal.InteractiveShellArgs()
			vtui.DebugLog("[FIX:login-shell] starting local shell %q with args %q", shell, args)
			if err := p.Run(shell, args...); err != nil {
				vtui.DebugLog("PTY: Failed to run shell: %v", err)
				p.Close()
				return
			}

			pf.PtyMutex.Lock()
			if pf.Closed {
				pf.PtyMutex.Unlock()
				p.Close()
				return
			}
			pf.Pty = p
			pf.localShellStartDir, _ = os.Getwd()
			pf.localReflow = pf.ShellMode == terminal.ShellModeOwn && terminal.PreservesLogicalLines(p)
			vtui.DebugLog("PTY: local shell started; reflow %v", pf.localReflow)
			serializedPTY := &processEnvironmentSerializedPTY{owner: pf, Backend: p}
			if pf.ShellMode == terminal.ShellModeHost {
				muted := MutedPTY{Backend: serializedPTY}
				pf.Parser.Pty = muted
				pf.TermView.Pty = muted
			} else {
				pf.Parser.Pty = serializedPTY
				pf.TermView.Pty = serializedPTY
			}
			pf.PtyMutex.Unlock()

			// f4#128, RUP step 1: a bare shell never requests the kitty
			// keyboard protocol on its own, so without this Ctrl+Tab stays
			// ambiguous with Tab (see the check in HandleKey below) until
			// some nested program (far2l) asks for it itself. Feed the same
			// request such a program would write, through the same parser,
			// right away -- before the shell has printed anything -- so a
			// plain bash/zsh session starts with it already on.
			//
			// win32-input-mode is deliberately left alone here: unlike the
			// kitty flags, which are pure TerminalView bookkeeping, mode
			// 9001 mirrors whether the real console child has turned on
			// ENABLE_VIRTUAL_TERMINAL_INPUT on its own console handle.
			// Claiming it here without that having actually happened would
			// make every keystroke f4 sends unreadable to cmd.exe/PowerShell
			// instead of merely leaving a few chords ambiguous, so it is not
			// a safe no-op the way the kitty case is. Left for a later step.
			if !terminal.WindowsShellSyntax() {
				pf.Parser.Process([]byte(terminal.KittyEnableDisambiguateSeq))
			}

			pf.localShellStarted(inheritedEnvironmentGeneration)

			uiFrames.PostTask(func() {
				// ResizeConsole's own lastPtyW==0 guard (see below)
				// initializes lastPtyW from the computed w/termH. Setting
				// it here from TermView.Size() would race: TermView is
				// still 80x24 if this PostTask runs before the bootstrap
				// Show()-ResizeConsole, making the guard see a spurious
				// 80->147 change and call SetPtySize a second time with
				// the same dimensions — ResizePseudoConsole with an
				// unchanged size still makes ConPTY emit a repaint frame
				// that double-paints the shell's just-written banner/prompt.
				pf.ResizeConsole(pf.LastW, pf.LastH)
				pf.RefreshAll()
				uiFrames.Redraw()
			})
		}

		// Local terminal.PTY has its own dedicated read loop.
		// The read and the parsing run on separate goroutines (pumpPTYOutput),
		// so the parser's time is not time the terminal's pipe goes unread.
		err := pumpPTYOutput(p.Read, func(chunk []byte) { pf.consumeLocalOutput(p, chunk) })
		vtui.DebugLog("PTY: Local read loop exited: %v", err)
		// A shell that is gone cannot print the prompt that would
		// end the command, and cannot take another one either.
		uiFrames.PostTask(func() { pf.localShellGone(p) })
	}()
}

// consumeLocalOutput routes one read from the local terminal.PTY: to the reflow
// oracle's scratch parser while one of its passes is in flight, otherwise to
// the display's parser (and the host console in passthrough mode). Tests
// drive it directly with a fake terminal.PTY, so it must contain everything the read
// loop does with the bytes.
func (pf *PanelsFrame) consumeLocalOutput(p terminal.PtyBackend, data []byte) {
	pf.processEnvironmentShellOutput(data)

	pf.PtyMutex.Lock()
	shouldProcess := (pf.getActivePTYUnsafe() == p)
	reflow := pf.localReflow
	pf.PtyMutex.Unlock()

	if shouldProcess && pf.TermView != nil {
		// One view serves the local shell and every remote one; the wrap
		// flags mean what reflow needs only for the session that wrote them.
		pf.TermView.SetReflow(reflow)
	}
	if shouldProcess && pf.ShellMode == terminal.ShellModeHost {
		pf.noteHostConsoleQueries(p, data)
	}
	pf.displayLocalOutput(shouldProcess, data)
}

// displayLocalOutput is what consumeLocalOutput does with bytes meant for
// the display; split out so route can hand them over a piece at a time.
func (pf *PanelsFrame) displayLocalOutput(shouldProcess bool, data []byte) {
	if !shouldProcess {
		return
	}
	if pf.ShellMode == terminal.ShellModeHost && pf.IsHostConsoleActive() {
		if terminal.WindowsShellSyntax() {
			// The host console shows the shell's own output, echo of the
			// directory-sync lines f4 types included; cut those out as the
			// mirror does (#1673).
			vtui.WritePassthrough(pf.Parser.ProcessFiltered(data))
		} else {
			vtui.WritePassthrough(data)
			pf.Parser.Process(data)
		}
		if pf.OverlayLines() > 0 && time.Since(pf.lastOverlayDraw) > 30*time.Millisecond {
			pf.drawHostConsoleOverlay()
			pf.lastOverlayDraw = time.Now()
		}
		return
	}
	pf.Parser.Process(data)
	pf.terminalRedraw.Request()
}

// reportLocalPTYFailure surfaces a terminal.NewPTY() failure to the person instead of
// leaving it only in the debug log. Without this, a platform where terminal.PTY
// allocation fails (see issue #444, FreeBSD and illumos before their
// backends were fixed) looked identical to a healthy f4 whose terminal
// silently ignores every keystroke: panels, menus and the viewer all work,
// because none of them touch the terminal.PTY, so the only visible symptom was an
// empty terminal and no error anywhere the person could see without
// starting f4 with --debug.
func localPTYFailureMessage(err error) string {
	return fmt.Sprintf(i18n.Msg("Terminal.PTYAllocFailed"), err)
}

func (pf *PanelsFrame) reportLocalPTYFailure(err error) {
	if vtui.FrameManager == nil || pf.ShellMode == terminal.ShellModeSimpleInline || pf.ShellMode == terminal.ShellModeSimpleCaptured {
		return
	}
	vtui.FrameManager.PostTask(func() {
		toast.Show(localPTYFailureMessage(err), 8*time.Second)
	})
}

// ConfirmClose prevents the last workspace containing file panels from being
// removed while editor/viewer workspaces remain. FrameManager asks this vetoer
// before every close path, including its native Ctrl+W fallback; without it,
// the final panel-less workspace could emit CmQuit without PanelsFrame's exit
// confirmation policy (issue #531).
func (pf *PanelsFrame) ConfirmClose() bool {
	if pf == nil || pf.Closed || vtui.FrameManager == nil {
		return true
	}
	for _, screen := range vtui.FrameManager.Screens {
		if workspaceHasOpenPanels(screen) && workspaceContainsPanelsFrame(screen, pf) {
			return !IsOnlyPanelsWorkspace(screen)
		}
	}
	return true
}

func workspaceContainsPanelsFrame(screen *vtui.AppScreen, target *PanelsFrame) bool {
	if screen == nil || target == nil {
		return false
	}
	for _, frame := range screen.Frames {
		if frame == target {
			return true
		}
	}
	return false
}

func (pf *PanelsFrame) Close() {
	if pf.terminalRedraw != nil {
		pf.terminalRedraw.Stop()
	}
	pf.stopManagedExecPoll()
	pf.CmdSession.close()
	if pf.ShellMode == terminal.ShellModeHost && pf.IsHostConsoleActive() {
		pf.LeaveHostConsole()
	}
	if pf.Wide && pf.WidePanel >= 0 && pf.WidePanel < 2 {
		if IsAIPanel(pf.Panels[pf.WidePanel]) {
			pf.ExitWide()
		}
	}
	pf.closeProcessEnvironmentShell()

	pf.PtyMutex.Lock()
	defer pf.PtyMutex.Unlock()
	pf.Closed = true
	for i := range pf.dirWatch {
		pf.dirWatch[i].stop()
	}

	for _, p := range pf.Panels {
		if fsp, ok := p.(*FileSystemPanel); ok && fsp != nil {
			fsp.cancelProviderOpen()
			if fsp.CancelLoad != nil {
				fsp.CancelLoad()
			}
			fsp.StopLoadingAnimation()
			fsp.wheel.Stop()
		}
	}
	for i, alt := range pf.AltPanels {
		if closer, ok := alt.(interface{ Close() }); ok {
			closer.Close()
		}
		pf.AltPanels[i] = nil
	}

	if pf.Pty != nil {
		_ = pf.Pty.Close()
		pf.Pty = nil
	}
	for _, pty := range pf.RemotePtys {
		pty.Close()
	}
	pf.RemotePtys = nil
	pf.BaseFrame.Close()
}

func (pf *PanelsFrame) SetWidePanel(idx int) {
	if idx >= 0 && pf.PanelsLocked() {
		return
	}
	if idx < 0 || idx > 1 {
		idx = -1
	}
	pf.WidePanel = idx
	pf.Wide = idx >= 0
	if idx >= 0 {
		pf.ActiveIdx = idx
		pf.ShowPanels = true
	}
	if pf.LastW > 0 && pf.LastH > 0 {
		pf.ResizeConsole(pf.LastW, pf.LastH)
	}
}

func (pf *PanelsFrame) ExitWide() {
	if pf.Wide {
		pf.SetWidePanel(-1)
	}
}

func (pf *PanelsFrame) SetPanelViewMode(idx int, mode ViewMode) {
	if idx < 0 || idx > 1 {
		return
	}
	fsp, isFilePanel := pf.Panels[idx].(*FileSystemPanel)
	if PanelViewModeSettings(mode).FullScreen && (isFilePanel || mode == ViewModeWide) {
		// far2l's FullScreen flag: the mode takes the whole width, which is
		// f4's Wide layout showing this mode's columns.
		if isFilePanel {
			fsp.SetWideViewMode(mode)
		}
		pf.SetWidePanel(idx)
		pf.UpdateMenuCheckmarks()
		return
	}
	pf.ExitWide()
	if isFilePanel {
		fsp.SetViewMode(mode)
	}
	pf.UpdateMenuCheckmarks()
}

// syncMenuBarGeometry keeps the bar on the row it occupies on screen even while
// it is not painted. vtui's MenuBar.ActivateSubMenu positions the dropdown from
// the bar's own Y1 at the moment of activation and never moves it afterwards,
// so a bar parked off-screen produced a dropdown one row above the visible area
// (issues #1129 and #1149) whichever path opened it -- f4's F9 handler, the
// action table, vtui's own F9 fallback or an Alt hotkey.
//
// A bar that must not be painted is collapsed to an empty column span instead.
// vtui's MenuBar.HitTest is geometry-only, and an empty span matches no column,
// so the hidden bar still cannot swallow a click on the terminal's first row
// (issue #1093). Over the panels that row belongs to the menu again: see
// openMenuBarFromClick.
func (pf *PanelsFrame) syncMenuBarGeometry() {
	if pf.MenuBar == nil {
		return
	}
	menuY := vtui.FrameManager.WorkspaceTopInset()
	// A pinned bar (menuBarPinned) has a row of its own above the panels or
	// the terminal; F9 and the menu hotkeys raise an unpinned one temporarily
	// over whatever the workspace shows.
	painted := pf.MenuBar.Active || pf.menuBarPinned()
	x2 := pf.LastW - 1
	if !painted {
		x2 = -1
	}
	pf.MenuBar.SetPosition(0, menuY, x2, menuY)
	pf.MenuBar.SetVisible(painted)
}

// menuBarPinned reports whether AlwaysShowMenuBar keeps the bar on screen, on
// a row of its own, in the frame's current state. The panels always keep it,
// and so does the terminal (issue #1153), except where the terminal takes the
// whole screen: a full-screen program on the alternate screen gets the bar's
// row back, as it gets the keybar's, which also keeps that program's first row
// out of the menu's reach (issue #1093); and host console mode lays its
// mirrored grid out from row 0 with no row reserved above it.
func (pf *PanelsFrame) menuBarPinned() bool {
	if !config.App.AlwaysShowMenuBar {
		return false
	}
	if pf.ShowPanels {
		return true
	}
	if pf.ShellMode == terminal.ShellModeHost {
		return false
	}
	return pf.TermView == nil || !pf.TermView.OnAltScreen()
}

// menuClickTraced selects the mouse presses logged for issue #1149: any button
// press on or above the menu bar's row. A report said a click on the panels'
// top row still opened no menu with the bar hidden, while the regression
// test for exactly that passed; these lines are there to show which step the
// real event takes. They change no behaviour.
func menuClickTraced(e *vtinput.InputEvent) bool {
	return e != nil && e.Type == vtinput.MouseEventType && vtui.IsMousePress(e) &&
		vtui.FrameManager != nil && int(e.MouseY) <= vtui.FrameManager.WorkspaceTopInset()
}

// openMenuBarFromClick opens the main menu for a left click on the menu bar's
// row while the panels are shown, whether AlwaysShowMenuBar pins the bar there
// or not: far2l's Panel::PanelProcessMouse calls ShellOptions(0, MouseEvent)
// for a click on the top line regardless of Opt.ShowMenuBar (issue #1149).
//
// A pinned bar already takes the click in FrameManager's own hit-testing. A
// hidden one is collapsed out of it (syncMenuBarGeometry), so the click lands
// here instead and the bar gets its live span back before it is handed the
// event. The row is the bar's own, below the workspace tabs when those are
// shown, rather than row 0. With the panels hidden the terminal owns its first
// row, and ProcessMouse has returned before this is reached (issue #1093).
//
// Only the left button opens it, the one vtui's MenuBar acts on; a right click
// on the panel title keeps opening the drive menu.
func (pf *PanelsFrame) openMenuBarFromClick(e *vtinput.InputEvent, my int) bool {
	trace := menuClickTraced(e)
	if pf.MenuBar == nil || !pf.ShowPanels || !vtui.IsMousePress(e) || e.ButtonState != vtinput.FromLeft1stButtonPressed {
		if trace {
			vtui.DebugLog("MENUCLICK: not a left press over the panels (bar=%v showPanels=%v press=%v buttons=%#x)",
				pf.MenuBar != nil, pf.ShowPanels, vtui.IsMousePress(e), e.ButtonState)
		}
		return false
	}
	if my != vtui.FrameManager.WorkspaceTopInset() {
		if trace {
			vtui.DebugLog("MENUCLICK: row %d is not the menu row %d", my, vtui.FrameManager.WorkspaceTopInset())
		}
		return false
	}
	pf.GetMenuBar()
	if len(pf.MenuBar.Items) == 0 {
		if trace {
			vtui.DebugLog("MENUCLICK: the menu bar has no items")
		}
		return false
	}
	wasActive := pf.MenuBar.Active
	pf.MenuBar.Active = true
	pf.syncMenuBarGeometry()
	if !pf.MenuBar.ProcessMouse(e) {
		if trace {
			x1, y1, x2, y2 := pf.MenuBar.GetPosition()
			vtui.DebugLog("MENUCLICK: MenuBar.ProcessMouse declined; bar at (%d,%d)-(%d,%d) disabled=%v", x1, y1, x2, y2, pf.MenuBar.IsDisabled())
		}
		pf.MenuBar.Active = wasActive
		pf.syncMenuBarGeometry()
		return false
	}
	if trace {
		vtui.DebugLog("MENUCLICK: opened menu %d; top frame is now %T", pf.MenuBar.SelectPos, vtui.FrameManager.GetTopFrame())
	}
	vtui.FrameManager.Redraw()
	return true
}

// ownTermGeometry computes the terminal area layout for ShellModeOwn the same
// way ResizeConsole does. InitPTY uses it to pre-size the ConPTY before the
// shell starts — TermView is still 80x24 at that point (bootstrap ResizeConsole
// has not run yet), so reading TermView.Size() would be useless.
func (pf *PanelsFrame) ownTermGeometry(screenW, screenH, topInset int) (termW, termH int) {
	contentY1 := topInset
	if pf.menuBarPinned() {
		contentY1++
	}
	termY2 := screenH - 1
	if pf.ShowKeyBar && !pf.TermView.OnAltScreen() &&
		(pf.ShellMode == terminal.ShellModeOwn || !pf.IsPtyBusy()) {
		termY2 = screenH - 2
	}
	termH = termY2 - contentY1 + 1
	if termH < 0 {
		termH = 0
	}
	return screenW, termH
}

func (pf *PanelsFrame) ResizeConsole(w, h int) {
	oldW, oldH := pf.LastW, pf.LastH
	pf.LastW, pf.LastH = w, h
	pf.SetPosition(0, 0, w-1, h-1) // Update hit-box for FrameManager hit-testing
	topInset := vtui.FrameManager.WorkspaceTopInset()
	pf.syncMenuBarGeometry()

	contentY1 := topInset
	if pf.menuBarPinned() {
		contentY1++
	}

	// 1. Terminal Area: Fills everything except KeyBar
	termY2 := h - 1
	if pf.ShellMode == terminal.ShellModeHost {
		// The host console keeps its overlay rows *below* the mirrored grid,
		// so nothing of the child's output is ever painted over.
		pf.TermView.SetPromptOverlaysLastRow(false)
		n := pf.OverlayLines()
		termH := h - n
		if termH <= 0 {
			termH = 1
		}
		if pty := pf.localPTY(); pty != nil {
			// Resize the parser's grid before asking a terminal.PTY to emit its resize
			// frame. A fast ConPTY can otherwise deliver new-width absolute
			// coordinates while terminal.TerminalView still has the old width.
			pf.TermView.SetPosition(0, 0, w-1, termH-1)
			pf.TermView.Resize(w, termH)
			pf.PtyMutex.Lock()
			cw, ch := pf.TermView.CellSize()
			{
				// The other half of every resize: what ConPTY was told. A frame
				// that later declares a different size (REFLOW_FRAME STALE) is
				// only explicable next to this line.
				vtui.DebugLog("REFLOW_PTY: outer %dx%d -> child %dx%d (cell %dx%d, host mode, overlay rows %d)", w, h, w, termH, cw, ch, n)
				terminal.SetPtySize(pty, w, termH, cw, ch)
				for _, remotePty := range pf.RemotePtys {
					terminal.SetPtySize(remotePty, w, termH, cw, ch)
				}
			}
			pf.PtyMutex.Unlock()
		}
		if pf.IsHostConsoleActive() {
			// FrameManager skips Draw/Flush entirely while this frame is Busy
			// (host console active), so nothing here ever repaints a cell the
			// child doesn't touch itself. Growing the window exposes rows/columns
			// the real terminal never cleared -- it just reveals more of its own
			// buffer, stale from whatever last occupied it (f4's own panels
			// before Far ever ran, in the reporter's case) -- and a resize alone
			// gives the child no reason to erase ground it now merely covers
			// instead of moving into with fresh output (f4#1376). Clear it here,
			// the same way clearConsoleOverlay() clears its own reserved rows,
			// so no debris survives until the child (or the user, via cls)
			// happens to paint over it.
			if w > oldW || h > oldH {
				pf.clearGrownHostConsoleArea(oldW, oldH, w, h)
			}
			if n > 0 {
				vtui.WritePassthrough([]byte(fmt.Sprintf("\x1b[1;%dr", termH)))
				pf.drawHostConsoleOverlay()
			}
		}
	} else {
		// Keep the configured keybar row out of the own-terminal terminal.PTY even while
		// a command is running. The keybar and command line are hidden then, but
		// temporarily growing the terminal.PTY makes bash redraw its prompt on SIGWINCH.
		// The command line intentionally still overlaps the terminal.PTY's bottom row so
		// it paints over, rather than duplicates, the native shell prompt. The
		// view is told, because a command that ends without a newline would
		// otherwise leave its last output line on that hidden row (#863).
		pf.TermView.SetPromptOverlaysLastRow(true)
		if pf.ShowKeyBar && !pf.TermView.OnAltScreen() &&
			(pf.ShellMode == terminal.ShellModeOwn || !pf.IsPtyBusy()) {
			termY2 = h - 2
		}
		termH := termY2 - contentY1 + 1
		if termH < 0 {
			termH = 0
		}

		// Position and resize TermView regardless of whether a PTY exists
		// yet: bootstrap ResizeConsole runs before InitPTY creates the PTY,
		// and the shell must not write 147x36-anchored output into an 80x24
		// grid (#1673: ghost copy whose gravity anchors the prompt in the
		// middle of a tall window). The size change is recorded before the
		// resize so the erase below can key on it.
		sizeChanged := pf.TermView.Width != w || pf.TermView.Height != termH
		pf.TermView.SetPosition(0, contentY1, w-1, termY2)
		pf.TermView.Resize(w, termH)

		if pty := pf.localPTY(); pty != nil {
			// ResizeConsole is also the generic "re-layout" entry point
			// (pf.ResizeConsole(pf.LastW, pf.LastH) after menus, command
			// start/finish via Show()'s isBusy flip, panel toggles, ...) —
			// the same w/h every time. Resize is a no-op then, and so must
			// the erase AND SetPtySize below be: wiping the grid when
			// no host repaint follows makes every dir output vanish, and
			// ResizePseudoConsole with an unchanged size still makes ConPTY
			// emit a repaint frame that double-paints live command output.
			//
			// The erase is keyed on the size change computed above: it
			// clears the pre-resize layout before the host repaint lays the
			// content out at the new rows (#1673). When only the PTY is
			// catching up (startup PostTask after the pre-Run resize in
			// InitPTY), the shell already wrote at the correct coordinates —
			// erasing would just flash an empty screen before the repaint
			// restores it. Running `cls` after startup hides the bug because
			// ED2 resets both sides.
			//
			// SetPtySize is keyed on the PTY's own last-told size
			// (lastPtyW/lastPtyH), not on TermView's: the PTY is created at
			// a hardcoded 80x24 (newPTYWithAPI) while the bootstrap
			// ResizeConsole has already grown TermView to the real size.
			ptySizeChanged := pf.lastPtyW != w || pf.lastPtyH != termH
			// First ResizeConsole after PTY creation: InitPTY already
			// pre-resized the ConPTY to ownTermGeometry(screen) before the
			// shell started. Show() with panels on fires ResizeConsole via
			// the lastShowPanels flip BEFORE the shell-start PostTask runs,
			// so lastPtyW is still zero here. Initialize from the computed
			// w/termH (the same geometry InitPTY used), NOT from
			// TermView.Size() — TermView is still 80x24 at this point and
			// would report a spurious change.
			if pf.lastPtyW == 0 && pf.lastPtyH == 0 {
				pf.lastPtyW, pf.lastPtyH = w, termH
				ptySizeChanged = false
			}
			// Alternate-screen apps own their own grid; never wipe it here.
			// Windows-only: ConPTY repaints the whole buffer after
			// ResizePseudoConsole, so the erase is immediately followed by
			// a host repaint that lays the content out at the new rows
			// (#1673). On Linux/macOS bash/zsh redraw at most the prompt
			// line on SIGWINCH — erasing there would wipe command output
			// with nothing to restore it (e.g. Ctrl+O with
			// AlwaysShowMenuBar changes the terminal height).
			if sizeChanged && !pf.TermView.OnAltScreen() && runtime.GOOS == "windows" {
				pf.TermView.EraseDisplayForResize(2, terminal.DefaultTermAttr)
			}
			if ptySizeChanged {
				pf.lastPtyW, pf.lastPtyH = w, termH
				pf.PtyMutex.Lock()
				cw, ch := pf.TermView.CellSize()
				{
					vtui.DebugLog("REFLOW_PTY: outer %dx%d -> child %dx%d (cell %dx%d, rows %d..%d)", w, h, w, termH, cw, ch, contentY1, termY2)
					terminal.SetPtySize(pty, w, termH, cw, ch)
					for _, remotePty := range pf.RemotePtys {
						terminal.SetPtySize(remotePty, w, termH, cw, ch)
					}
				}
				pf.PtyMutex.Unlock()
			}
		}
	}

	// 2. Panel Area: Leaves one additional line for the f4 CommandLine.
	// leftHeightDecrement / rightHeightDecrement shrink the corresponding
	// panel from the bottom; the freed rows go to the terminal area above
	// (matches far2l's [Layout] section of the same name).
	basePanelY2 := h - 2
	if pf.ShowKeyBar {
		basePanelY2 = h - 3
	}
	maxHD := h - 7
	clampHD := func(hd int) int {
		if hd < 0 {
			return 0
		}
		if maxHD > 0 && hd > maxHD {
			return maxHD
		}
		return hd
	}
	leftPanelY2 := basePanelY2 - clampHD(pf.LeftHeightDecrement)
	rightPanelY2 := basePanelY2 - clampHD(pf.RightHeightDecrement)
	// panelH is only used to seed the two panels on first construction;
	// after that each panel takes its own height from SetPosition below.
	panelH := basePanelY2 - contentY1 + 1
	if panelH < 0 {
		panelH = 0
	}

	// widthDecrement shifts the split between the two panels: positive
	// grows the right panel (as in far2l).
	wd := pf.WidthDecrement
	if maxWD := (w / 2) - 10; maxWD > 0 {
		if wd > maxWD {
			wd = maxWD
		}
		if wd < -maxWD {
			wd = -maxWD
		}
	} else {
		wd = 0
	}
	leftW := w/2 - wd
	rightW := w - leftW
	panelX1 := [2]int{0, leftW}
	panelX2 := [2]int{leftW - 1, w - 1}
	// Panel geometry does not depend on panel visibility. As in far2l
	// (FilePanels::SetPanelPositions), hiding one side with Ctrl+F1 /
	// Ctrl+F2 leaves the other panel on its own half and the terminal shows
	// through the freed one; a single panel over the whole width is the
	// separate Wide mode handled below (#927).

	if pf.Panels[0] == nil {
		pf.Panels[0] = NewFileSystemPanel(0, contentY1, leftW, panelH, vfs.NewOSVFS("."))
		pf.Panels[1] = NewFileSystemPanel(leftW, contentY1, rightW, panelH, vfs.NewOSVFS("."))
	}

	for i, p := range pf.Panels {
		if fsp, ok := p.(*FileSystemPanel); ok {
			fsp.Wide = pf.Wide && pf.WidePanel == i
			fsp.configureCellSelection()
		}
	}

	if pf.Wide {
		idx := pf.WidePanel
		panelY2 := leftPanelY2
		if idx == 1 {
			panelY2 = rightPanelY2
		}
		pf.Panels[idx].SetPosition(0, contentY1, w-1, panelY2)
		if fsp, ok := pf.Panels[idx].(*FileSystemPanel); ok {
			fsp.Resize(w, panelY2-contentY1+1)
		}
	} else {
		for i, p := range pf.Panels {
			panelY2Cur := leftPanelY2
			if i == 1 {
				panelY2Cur = rightPanelY2
			}
			p.SetPosition(panelX1[i], contentY1, panelX2[i], panelY2Cur)
			if fsp, ok := p.(*FileSystemPanel); ok {
				fsp.Resize(panelX2[i]-panelX1[i]+1, panelY2Cur-contentY1+1)
			}
		}
	}
	// Keep any active alt panels aligned with their host slot.
	if pf.Wide {
		idx := pf.WidePanel
		panelY2 := leftPanelY2
		if idx == 1 {
			panelY2 = rightPanelY2
		}
		if pf.AltPanels[idx] != nil {
			pf.AltPanels[idx].SetPosition(0, contentY1, w-1, panelY2)
		}
	} else {
		for i, alt := range pf.AltPanels {
			if alt != nil {
				panelY2Cur := leftPanelY2
				if i == 1 {
					panelY2Cur = rightPanelY2
				}
				alt.SetPosition(panelX1[i], contentY1, panelX2[i], panelY2Cur)
			}
		}
	}

	cmdLineY := h - 1
	if pf.ShowKeyBar {
		// KeyBar on the last line
		pf.KeyBar.SetPosition(0, h-1, w-1, h-1)
		pf.KeyBar.SetVisible(true)
		cmdLineY = h - 2 // CommandLine is above KeyBar
	} else {
		pf.KeyBar.SetVisible(false)
		// CommandLine takes the last line
	}
	// Set CommandLine's base position. Show() will override if in terminal prompt mode.
	pf.CmdLine.SetPosition(0, cmdLineY, w-1, cmdLineY)
	pf.UpdateMenuCheckmarks()
}

// TerminalOwnsKeyboard reports a program running in the terminal behind hidden
// panels: a full-screen application or a busy child. Its keys are its own, as
// in far2l's terminal, so f4's global shortcuts, plugin hotkeys and panel
// actions stand down; only Terminal-area bindings that ask for it -- the
// escape hatch Ctrl+Alt+Z -- still reach f4 (#1376). SimpleInline has no PTY
// of its own and never hands the keyboard to a foreign program.
func (pf *PanelsFrame) TerminalOwnsKeyboard() bool {
	if pf.ShowPanels || pf.ShellMode == terminal.ShellModeSimpleInline {
		return false
	}
	return pf.TermView == nil || pf.TermView.UseAltScreen || pf.IsPtyBusy()
}

// hostDefaultColors reports whether the mirror of the host console that f4
// draws beside a hidden panel takes the host terminal's default colours
// (HostConsoleDefaultColors, #1675). Only the host modes have such a mirror
// of a console that is really the terminal's own.
func (pf *PanelsFrame) hostDefaultColors() bool {
	return config.App.HostConsoleDefaultColors && pf.ShellMode == terminal.ShellModeHost
}

func (pf *PanelsFrame) IsPtyBusy() bool {
	active := pf.GetActivePTY()
	if active == nil {
		return false
	}
	if active.IsBusy() {
		return true
	}
	// Managed execution signal from OSC 133
	return pf.Executing
}

// shellBusyChanged receives the terminal view's OSC 133 C (busy) and D
// (idle) marks. It runs on the goroutine that parses the terminal output.
func (pf *PanelsFrame) shellBusyChanged(busy bool) {
	localShell := pf.localShellIsActive()
	if localShell && pf.CmdSession.childOwnsCommandMarks() {
		return
	}
	if localShell {
		pf.noteLocalShellBusy(busy)
	}
	// Use PostTask to ensure state changes happen on the UI thread
	vtui.FrameManager.PostTask(func() {
		if busy {
			pf.Executing = true
		} else {
			pf.ShellPromptReady = true
			ignoredPrompt := pf.Executing && pf.ignoreNextPrompt
			if ignoredPrompt {
				// A command can be entered before the initial prompt has
				// finished crossing ConPTY. That prompt belongs to shell
				// startup, not to the command just sent; consuming it as
				// completion would return to panels while a batch file is
				// still running.
				pf.ignoreNextPrompt = false
			}
			if pf.Executing && !ignoredPrompt {
				pf.endExecution()
			}
		}
		if localShell && !busy {
			pf.catchUpProcessEnvironment(true)
		}
	})
}

// beginManagedExecution marks a command that carries its own OSC 133 C/D
// pair, wrapped around it by f4 itself. Its D marker is unambiguous: it is
// printed by the very command line we sent, so it normally ends the
// execution promptly, including after the command is job-control *stopped*
// rather than finished (Ctrl+Z, #1603) -- bash reliably prints a belated D
// for the abandoned job right after its "Stopped" notice (confirmed across
// linux/amd64, linux/arm64 and darwin/arm64 in managed_exec_test.go). That
// is not guaranteed for every shell or every VFS peer, though, so
// armManagedExecDebounce's caller in Show() provides a marker-independent
// backstop regardless of whether this particular D ever shows up.
func (pf *PanelsFrame) BeginManagedExecution() {
	pf.Executing = true
	pf.ignoreNextPrompt = false
	pf.armManagedExecDebounce()
}

// beginPromptDrivenExecution marks a command that carries no markers of its
// own — cmd.exe with the PROMPT f4 injects, or a VFS integration wiring the
// command for a remote peer. Completion is inferred from the next prompt
// marker, and a prompt printed at shell startup can still be in flight when
// the command is sent, so that first stale marker is discarded.
func (pf *PanelsFrame) BeginPromptDrivenExecution() {
	pf.Executing = true
	pf.ignoreNextPrompt = !pf.ShellPromptReady
	pf.armManagedExecDebounce()
}

// managedExecStartGuard is how long after arming (BeginManagedExecution or
// BeginPromptDrivenExecution) pollManagedExecutionDebounce ignores
// PTY.IsBusy() reading false. The command line has just been written to the
// PTY, but the wrapped command may not have forked and claimed the
// terminal's foreground process group yet -- IsBusy()'s TIOCGPGRP check
// reads false during that gap for exactly the same reason it reads false
// once a real job-control stop hands the terminal back to the shell.
// Without this guard, starting any managed command would trip the debounce
// below immediately, before it ever ran.
const managedExecStartGuard = 300 * time.Millisecond

// managedExecNeverBusyLimit bounds how long an execution that has never been
// seen busy is still treated as "not started yet" (see
// pollManagedExecutionDebounce); past it a false IsBusy() counts as a stop as
// before, so a command that never claims the terminal cannot hold the
// keyboard for good.
const managedExecNeverBusyLimit = 10 * time.Second

// managedExecIdleDebounceStreak is how many consecutive
// pollManagedExecutionDebounce calls, past managedExecStartGuard, must see
// PTY.IsBusy() false in a row before it is trusted as a real job-control
// stop rather than a single transient scheduling blip.
const managedExecIdleDebounceStreak = 3

// armManagedExecDebounce resets pollManagedExecutionDebounce's bookkeeping
// for a freshly started execution, so the guard window and idle streak below
// are measured from this command, not a stale one.
func (pf *PanelsFrame) armManagedExecDebounce() {
	pf.managedExecStartedAt = time.Now()
	pf.managedExecIdleStreak = 0
	pf.managedExecSawBusy = false
	pf.startManagedExecPoll()
}

// managedExecPollEvery is how often, while a command runs, the panels ask
// for a frame of their own, so that pollManagedExecutionDebounce keeps
// reading IsBusy() when nothing else draws: a stopped job prints nothing
// more, and an idle window redraws on no timer (the GUI's 250 ms idle
// redraw is gone with vtui#253, and the TTY never had one).
const managedExecPollEvery = 250 * time.Millisecond

// managedExecFrameRequest returns what the poll ticker calls to ask for a
// frame. It reads vtui.FrameManager here, on the goroutine that starts the
// ticker: the ticker outlives that call, and reading the global from it
// races whatever reassigns it meanwhile. A variable so that tests count the
// requests.
var managedExecFrameRequest = func() func() {
	fm := vtui.FrameManager
	return func() {
		if fm != nil {
			fm.Redraw()
		}
	}
}

// startManagedExecPoll starts the ticker behind managedExecPollEvery unless
// it is running. pollManagedExecutionDebounce stops it once the execution is
// over, by whatever path that happened; Close stops it too.
func (pf *PanelsFrame) startManagedExecPoll() {
	if pf.managedExecPollStop != nil {
		return
	}
	stop := make(chan struct{})
	pf.managedExecPollStop = stop
	requestFrame := managedExecFrameRequest()
	go func() {
		tick := time.NewTicker(managedExecPollEvery)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				requestFrame()
			}
		}
	}()
}

func (pf *PanelsFrame) stopManagedExecPoll() {
	if pf.managedExecPollStop != nil {
		close(pf.managedExecPollStop)
		pf.managedExecPollStop = nil
	}
}

// pollManagedExecutionDebounce is #1603's backstop for job-control stops
// (Ctrl+Z) of a command run from f4's own command line. pf.Executing is
// normally cleared by the D marker a managed command prints on completion
// (see ManagedForegroundCommand) or by the next shell prompt for a
// prompt-driven one, and in the common bash case that marker still shows up
// -- delayed, right after the "Stopped" job-control notice -- even once the
// wrapped command is merely *stopped*, not finished (confirmed against a
// real PTY across linux/amd64, linux/arm64 and darwin/arm64 in
// managed_exec_test.go). But nothing here guarantees that for every shell
// or every VFS peer: a command whose stop never produces any further marker
// at all would leave pf.Executing -- and therefore IsPtyBusy/
// TerminalOwnsKeyboard -- stuck true forever, which is #1603 itself.
//
// The fix reuses PTY.IsBusy()'s TIOCGPGRP check, which independently and
// correctly notices the shell reclaiming the terminal's foreground process
// group the moment a job-control stop happens (also confirmed in
// managed_exec_test.go) -- but only once debounced: past the just-armed
// guard window above, IsBusy() has to read false managedExecIdleDebounceStreak
// times in a row before this treats it as a real stop rather than a blip,
// and any true reading in between resets the streak to zero.
//
// Called once per frame from Show(), right before it computes IsPtyBusy()
// for this same frame's layout decisions, so a stop detected here is
// reflected immediately rather than one frame late. It is kept as its own
// step, distinct from IsPtyBusy(), because it mutates pf.Executing --
// IsPtyBusy() is called from many other places as a plain query and must
// stay side-effect-free.
func (pf *PanelsFrame) pollManagedExecutionDebounce() {
	if !pf.Executing {
		pf.managedExecIdleStreak = 0
		pf.stopManagedExecPoll()
		return
	}
	active := pf.GetActivePTY()
	// Noted even inside the guard window: a command that started and was
	// stopped within it has still been seen busy.
	if active != nil && active.IsBusy() {
		pf.managedExecSawBusy = true
	}
	if time.Since(pf.managedExecStartedAt) < managedExecStartGuard {
		pf.managedExecIdleStreak = 0
		return
	}
	if active == nil || active.IsBusy() {
		pf.managedExecIdleStreak = 0
		return
	}
	// The guard above is a fixed time, and on a loaded machine (or with a
	// shell that is slow to read the line) the command can take longer than
	// that to fork. Until the terminal has been seen busy at least once, a
	// false reading is "not started yet", not "stopped": wait for it, up to
	// managedExecNeverBusyLimit, after which the old reading applies.
	if !pf.managedExecSawBusy && time.Since(pf.managedExecStartedAt) < managedExecNeverBusyLimit {
		pf.managedExecIdleStreak = 0
		return
	}
	pf.managedExecIdleStreak++
	if pf.managedExecIdleStreak < managedExecIdleDebounceStreak {
		return
	}
	pf.managedExecIdleStreak = 0
	vtui.DebugLog("PTY: job-control stop detected without a completion marker (#1603); ending managed execution")
	pf.endExecution()
}

// endExecution is the single place where a finished command hands the
// screen back: to the panels if they were hidden for it, otherwise just
// out of the busy state.
func (pf *PanelsFrame) endExecution() {
	pf.Executing = false
	pf.workspaceCommandTitle = ""
	if pf.ReturnToPanels {
		pf.ShowPanels = true
		if !pf.ShowLeftPanel && !pf.ShowRightPanel {
			pf.ShowLeftPanel = true
			pf.ShowRightPanel = true
		}
		pf.ReturnToPanels = false
		if pf.ShellMode == terminal.ShellModeHost {
			pf.LeaveHostConsole()
		}
		pf.RefreshAll()
		vtui.FrameManager.Redraw()
	}
	if next := pf.afterExecution; next != nil {
		pf.afterExecution = nil
		next()
	}
}

// logWindowsReflowRemoved says once per session that the Windows reflow
// modes are gone, and why, so a field log and the probe's mode check both
// read something truthful instead of nothing.
func logWindowsReflowRemoved() {
	vtui.DebugLog("REFLOW: F4_WIN_REFLOW=off (the Windows reflow modes were removed; ConPTY owns the viewport and the history is kept as written -- docs/CONPTY_RESEARCH.md section 7)")
}

// noteLocalShellLineSent tells the cmd session that a line was typed into
// the local shell, so that only a prompt printed after it can end it.
func (pf *PanelsFrame) NoteLocalShellLineSent(pty terminal.PtyBackend) {
	if pf.CmdSession != nil && pf.isLocalPTY(pty) {
		pf.CmdSession.noteSent()
	}
}

func (pf *PanelsFrame) Show(scr *vtui.ScreenBuf) {
	if pf.ShellMode == terminal.ShellModeHost && pf.IsHostConsoleActive() {
		return
	}
	pf.pollManagedExecutionDebounce()
	pf.syncDirWatches()
	isBusy := pf.IsPtyBusy()

	// 1. Dynamic Layout Adjustment
	if pf.TermView.OnAltScreen() != pf.lastAlt || isBusy != pf.lastBusy || pf.ShowPanels != pf.lastShowPanels {
		pf.lastAlt = pf.TermView.OnAltScreen()
		pf.lastBusy = isBusy
		pf.lastShowPanels = pf.ShowPanels
		pf.ResizeConsole(pf.LastW, pf.LastH)
	}

	if !isBusy && pf.CmdSession.idle() {
		if fsp := pf.GetActivePanel(); fsp != nil {
			pf.syncPTYDirectoryOnce(fsp.Vfs.GetPath(), fsp.Vfs)
		}
	}

	now := time.Now()
	if pf.ShowPanels && now.Sub(pf.LastAutoRefresh) > 2*time.Second {
		pf.LastAutoRefresh = now
		for _, p := range pf.Panels {
			if fsp, ok := p.(*FileSystemPanel); ok && fsp.groupingNeedsRefresh(now) {
				frames := vtui.FrameManager
				frames.PostTask(func() {
					if !pf.Closed {
						fsp.RefreshGrouping(time.Now())
						frames.Redraw()
					}
				})
			}
			if fsp, ok := p.(*FileSystemPanel); ok && !fsp.IsLoading && !fsp.isCheckingRefresh {
				fsp.isCheckingRefresh = true
				vfsPath := fsp.Vfs.GetPath()
				vfsInst := fsp.Vfs
				lastKnown := fsp.lastDirMTime
				vtui.RunAsync(func(ctx *vtui.TaskContext) {
					stat, err := vfsInst.Stat(ctx.Context, vfsPath)
					ctx.RunOnUI(func() {
						fsp.isCheckingRefresh = false
						if err == nil && !stat.MTime.IsZero() {
							if !fsp.IsLoading && fsp.Vfs.GetPath() == vfsPath {
								if !lastKnown.IsZero() && stat.MTime != lastKnown {
									vtui.DebugLog("PANELS: Auto-refreshing %q due to MTime change", vfsPath)
									fsp.ReadDirectory()
								} else if lastKnown.IsZero() {
									fsp.lastDirMTime = stat.MTime
								}
							}
						}
					})
				})
			}
		}
	}

	if pf.ShowPanels && pf.Wide {
		hasTerminalArea := pf.LeftHeightDecrement > 0
		if pf.WidePanel == 1 {
			hasTerminalArea = pf.RightHeightDecrement > 0
		}
		pf.TermView.SetVisible(hasTerminalArea)
		if hasTerminalArea {
			pf.TermView.DefaultColors = pf.hostDefaultColors()
			pf.TermView.Show(scr)
		}
		idx := pf.WidePanel
		pf.Panels[idx].SetFocus(true)
		if pf.AltPanels[idx] != nil {
			pf.AltPanels[idx].SetFocus(true)
			pf.AltPanels[idx].Show(scr)
		} else {
			pf.Panels[idx].Show(scr)
		}
	} else if pf.ShowPanels {
		// Show the terminal under the panels when one of them is hidden (the
		// terminal takes the freed half), or when a panel was reduced
		// vertically (Ctrl+Up) and the terminal shows through below it.
		if !pf.ShowLeftPanel || !pf.ShowRightPanel || pf.LeftHeightDecrement > 0 || pf.RightHeightDecrement > 0 {
			pf.TermView.SetVisible(true)
			pf.TermView.DefaultColors = pf.hostDefaultColors()
			pf.TermView.Show(scr)
		} else {
			pf.TermView.SetVisible(false)
		}
		if pf.ShowLeftPanel {
			panelFocused := !pf.SearchFirstMode() || !pf.CommandLineFocused
			pf.Panels[0].SetFocus(pf.ActiveIdx == 0 && panelFocused)
			if fsp, ok := pf.Panels[0].(*FileSystemPanel); ok {
				fsp.showInactiveCursor = pf.SearchFirstMode() && pf.CommandLineFocused && pf.ActiveIdx == 0
			}
			if pf.AltPanels[0] != nil {
				pf.AltPanels[0].SetFocus(pf.ActiveIdx == 0 && panelFocused)
				pf.AltPanels[0].Show(scr)
			} else {
				pf.Panels[0].Show(scr)
			}
		}
		if pf.ShowRightPanel {
			panelFocused := !pf.SearchFirstMode() || !pf.CommandLineFocused
			pf.Panels[1].SetFocus(pf.ActiveIdx == 1 && panelFocused)
			if fsp, ok := pf.Panels[1].(*FileSystemPanel); ok {
				fsp.showInactiveCursor = pf.SearchFirstMode() && pf.CommandLineFocused && pf.ActiveIdx == 1
			}
			if pf.AltPanels[1] != nil {
				pf.AltPanels[1].SetFocus(pf.ActiveIdx == 1 && panelFocused)
				pf.AltPanels[1].Show(scr)
			} else {
				pf.Panels[1].Show(scr)
			}
		}
	} else {
		pf.TermView.SetVisible(true)
		pf.TermView.Show(scr)
		// The layout keeps the keybar row out of the PTY even while a
		// foreign program owns the terminal, but neither the keybar nor
		// the command line is drawn in that state, so vtui's desktop
		// background showed through the reserved row as a blue stripe
		// under the program's output (#249).
		if y1, y2 := unpaintedTerminalRows(pf.TermView.OnAltScreen(), isBusy, pf.TermView.Y2, pf.LastH); y1 <= y2 {
			prevOverlay := scr.OverlayMode
			scr.SetOverlayMode(false)
			scr.FillRect(0, y1, pf.LastW-1, y2, ' ', terminal.DefaultTermAttr)
			scr.SetOverlayMode(prevOverlay)
		}
	}
	if pf.passivePanelDesaturationEnabled() && pf.ShowPanels && !pf.Wide && pf.ShowLeftPanel && pf.ShowRightPanel && pf.ActiveIdx >= 0 && pf.ActiveIdx < len(pf.Panels) {
		if passive, ok := pf.Panels[1-pf.ActiveIdx].(*FileSystemPanel); ok {
			desaturatePanelForeground(scr, passive.X1+1, passive.Y1+1, passive.X2-1, passive.Y2-1)
		}
	}

	pf.syncMenuBarGeometry()
	if pf.MenuBar != nil && pf.MenuBar.IsVisible() {
		pf.MenuBar.Show(scr)
	}

	// Command line logic depends on terminal state and editor visibility
	topType := vtui.FrameManager.GetTopFrameType()
	isFastFind := false
	if fsp := pf.GetActivePanel(); fsp != nil && fsp.FastFindMode {
		isFastFind = true
	}

	if (!pf.ShowPanels && (pf.TermView.OnAltScreen() || isBusy)) || topType == vtui.TypeUser+2 {
		pf.CmdLine.SetVisible(false)
	} else {
		isChatFocused := false
		if pf.ShowPanels && pf.AltPanels[pf.ActiveIdx] != nil && pf.AltPanels[pf.ActiveIdx].Kind() == "ai_chat" && pf.AltPanels[pf.ActiveIdx].IsFocused() {
			isChatFocused = true
		}
		pf.CmdLine.SetVisible(true)
		pf.CmdLine.Edit.HideCursor = isFastFind || isChatFocused || (pf.SearchFirstMode() && pf.ShowPanels && !pf.CommandLineFocused)
		cmdLineY := pf.LastH - 1
		if pf.ShowKeyBar {
			cmdLineY = pf.LastH - 2
		}
		pf.CmdLine.SetRichPrompt(pf.BuildPrompt())
		pf.CmdLine.SetPosition(0, cmdLineY, pf.LastW-1, cmdLineY)
		pf.CmdLine.Show(scr)
		pf.drawCmdLineDropHighlight(scr)
	}

	// KeyBar is at the bottom. It should only be hidden if a child process
	// in the terminal is running or using the alternate screen buffer.
	isTop := vtui.FrameManager.GetTopFrameType() == vtui.TypeUser+1
	if isTop { // Only the top-most user frame controls the keybar
		if pf.ShowKeyBar && !pf.TermView.OnAltScreen() && (pf.ShowPanels || !isBusy) {
			vtui.FrameManager.KeyBar = pf.KeyBar
		} else {
			vtui.FrameManager.KeyBar = nil
			if pf.ShellMode == terminal.ShellModeOwn && !pf.ShowPanels && pf.TermView.Y2 < pf.LastH-1 {
				// Own-terminal mode keeps the keybar row reserved during a
				// command to avoid a PTY resize. Paint the uncovered row so
				// stale UI colors do not remain below the terminal viewport.
				previousOverlay := scr.OverlayMode
				scr.SetOverlayMode(false)
				scr.FillRect(0, pf.TermView.Y2+1, pf.LastW-1, pf.LastH-1, ' ', terminal.DefaultTermAttr)
				scr.SetOverlayMode(previousOverlay)
			}
		}
	}

}

// InterceptPluginKey lets global plugin hotkeys and the active panel's
// PanelController consume a key before built-in hotkey dispatch. It is
// called from macro.MacroManager.Filter, so plugins keep their priority over
// the default bindings.
func (pf *PanelsFrame) InterceptPluginKey(e *vtinput.InputEvent) bool {
	if e.Type != vtinput.KeyEventType || !e.KeyDown {
		return false
	}
	// Plugin hotkeys (the archive keys Shift+F1..F3 among them) and the
	// easter egg belong to f4's panels, not to a program running in the
	// terminal: Far Manager has Shift+F1..F3 of its own (#1376).
	if pf.TerminalOwnsKeyboard() {
		return false
	}
	ctrl := (e.ControlKeyState & (vtinput.LeftCtrlPressed | vtinput.RightCtrlPressed)) != 0
	alt := (e.ControlKeyState & (vtinput.LeftAltPressed | vtinput.RightAltPressed)) != 0
	shift := (e.ControlKeyState & vtinput.ShiftPressed) != 0

	// Arkanoid easter egg: Ctrl+Alt+A
	if e.VirtualKeyCode == 'A' && alt && ctrl {
		// The matching plugin gesture owns the event even when its handler
		// cannot open the game. Letting a failed launch fall through exposes
		// the same key to the frame dispatcher and can leave a stale overlay
		// behind (#983).
		Arkanoid()
		return true
	}

	// A panel plugin that owns the keyboard runs its declared keys ahead of
	// every hotkey, and global plugin hotkeys stand down under it: the ones
	// registered today (archive/multiarc Shift+F1..F3) act on the file
	// panel's cursor, which the plugin hides (vfs.PanelKeyProvider, f4#312).
	pluginPanel := pf.focusedPluginPanel()
	if pluginPanel != nil && vfs.DispatchPanelKey(pluginPanel.PanelKeys(), e) {
		return true
	}
	// Plain Esc leaves the panel plugin (the controller sees it first, then
	// PluginPanelInstance closes the panel). Without this the Shell binding
	// Esc:EscToggle (Panel.Toggle) won the key and hid every panel instead,
	// so there was no way back to the file panel (f4#312). A non-empty
	// command line keeps Esc for clearing itself, as on a file panel.
	if pluginPanel != nil && e.VirtualKeyCode == vtinput.VK_ESCAPE && !ctrl && !alt && !shift &&
		!pf.escClearsCommandLine() {
		return pluginPanel.ProcessKey(e)
	}

	// Plain F10 and Ctrl+PgUp close the panel plugin (the controller sees
	// them first), so the window-level Quit on F10 and the file panel's
	// Panel.GoParent on Ctrl+PgUp do not take them (f4#312).
	if pluginPanel != nil && isPluginPanelCloseKey(e) {
		return pluginPanel.ProcessKey(e)
	}

	// Check global hotkeys (ignoring Lock and Enhanced keys)
	if pluginPanel == nil {
		for _, hk := range plughost.GlobalHotkeysSnapshot() {
			hkCtrl := (hk.Mods & (vtinput.LeftCtrlPressed | vtinput.RightCtrlPressed)) != 0
			hkAlt := (hk.Mods & (vtinput.LeftAltPressed | vtinput.RightAltPressed)) != 0
			hkShift := (hk.Mods & vtinput.ShiftPressed) != 0

			if e.VirtualKeyCode == hk.VK && ctrl == hkCtrl && alt == hkAlt && shift == hkShift {
				// A default the user removed from the plugin menu (F4, Del)
				// no longer runs its command.
				if PluginDefaultKeyOff(keymap.EventToHotkeyString(e)) {
					continue
				}
				hk.Handler(pf)
				return true
			}
		}
	}

	// Panel Controller interception (allows plugins to override default
	// keys). A VFS controller belongs to the file panel, so it stands down
	// under a panel plugin just as the file panel itself does.
	if pf.ShowPanels && pluginPanel == nil {
		if fsp := pf.GetActivePanel(); fsp != nil {
			if pc, ok := fsp.Vfs.(PanelController); ok {
				if pc.ProcessPanelKey(pf, e) {
					return true
				}
			}
		}
	}

	// A remote shell owns Ctrl+C after plugins and the active PanelController
	// have had their documented first chance. This filter still runs before
	// keymap.HotkeyManager, so Panel.SplitReset cannot shadow the interrupt fallback.
	if e.VirtualKeyCode == vtinput.VK_C && ctrl && !alt && !shift && pf.interruptRemotePTY(nil) {
		return true
	}
	return false
}

// escClearsCommandLine reports whether Esc belongs to the command line,
// which clears its text, rather than to the panel under it.
func (pf *PanelsFrame) escClearsCommandLine() bool {
	return pf.CmdLine != nil && !pf.CmdLine.IsEmpty() && (!pf.SearchFirstMode() || pf.CommandLineFocused)
}

// commandLineOwnsDeletion reports whether plain Backspace/Delete must edit
// the command line before a configurable hotkey or the active panel sees the
// event. An empty line deliberately does not claim the key: that is the point
// at which a user-assigned Del action (including the built-in EscToggle) may
// run.
func (pf *PanelsFrame) commandLineOwnsDeletion(e *vtinput.InputEvent) bool {
	if e.Type != vtinput.KeyEventType || !e.KeyDown || pf.CmdLine == nil || pf.CmdLine.IsEmpty() {
		return false
	}
	if pf.SearchFirstMode() && pf.ShowPanels && !pf.CommandLineFocused {
		return false
	}
	if e.VirtualKeyCode != vtinput.VK_BACK && e.VirtualKeyCode != vtinput.VK_DELETE {
		return false
	}
	mods := e.ControlKeyState & (vtinput.LeftCtrlPressed | vtinput.RightCtrlPressed |
		vtinput.LeftAltPressed | vtinput.RightAltPressed | vtinput.ShiftPressed)
	return mods == 0
}

// CommandLineOwnsDeletion is commandLineOwnsDeletion for the macro layer: a
// plain Backspace or Delete that the command line is about to take must not
// be played back as a recorded macro first (f4#1797).
func (pf *PanelsFrame) CommandLineOwnsDeletion(e *vtinput.InputEvent) bool {
	return pf.commandLineOwnsDeletion(e)
}

// VetoActionKey reports modal input states in which the panels must see
// the key before the global hotkey dispatcher. During fast find,
// printable characters and the gray selection keys belong to the
// panel's own search input.
// commandLineOwnsSelection reports the keys that belong to the command
// line's own text selection rather than to a panel action: Ctrl+Shift+
// Left/Right walk the selection word by word there exactly as they do in
// any other edit field, whether or not the panels are visible. They fall
// back to the drive menus (far2l's Alt+F1 / Alt+F2 aliases) only while
// the line is empty and there is nothing to select — the same trade the
// EmptyCommandLine condition already makes for plain Ctrl+Left/Right.
func (pf *PanelsFrame) commandLineOwnsSelection(e *vtinput.InputEvent) bool {
	if e.Type != vtinput.KeyEventType || !e.KeyDown {
		return false
	}
	if e.VirtualKeyCode != vtinput.VK_LEFT && e.VirtualKeyCode != vtinput.VK_RIGHT {
		return false
	}
	ctrl := (e.ControlKeyState & (vtinput.LeftCtrlPressed | vtinput.RightCtrlPressed)) != 0
	alt := (e.ControlKeyState & (vtinput.LeftAltPressed | vtinput.RightAltPressed)) != 0
	shift := (e.ControlKeyState & vtinput.ShiftPressed) != 0
	if !ctrl || !shift || alt {
		return false
	}
	return pf.CmdLine != nil && pf.CmdLine.IsVisible() && !pf.CmdLine.IsEmpty()
}

// VetoActionKey reports modal input states in which the panels must see
// the key before the global hotkey dispatcher. During fast find, the keys
// the search keeps belong to the panel's own search input.
func (pf *PanelsFrame) VetoActionKey(e *vtinput.InputEvent) bool {
	if e.Type != vtinput.KeyEventType || !e.KeyDown {
		return false
	}
	// An active AutoCompleteMenu must consume Esc, arrows, and Enter
	// before any global action (such as Esc:EscToggle) can intercept it.
	if vtui.FrameManager != nil {
		if _, isAc := cmdline.AsCompletionMenu(vtui.FrameManager.GetTopFrame()); isAc {
			return true
		}
	}
	// Checked ahead of the panels-visible guard: the command line keeps
	// its selection keys in terminal mode too, where the drive menus are
	// bound in the Terminal area.
	if pf.commandLineOwnsSelection(e) {
		return true
	}
	// Plain deletion is another command-line edit primitive. Keep it ahead of
	// user hotkeys while there is text to delete; with an empty line the normal
	// hotkey path remains available.
	if pf.commandLineOwnsDeletion(e) {
		return true
	}
	if pf.commandLineOwnsCopy(e) {
		return true
	}
	if !pf.ShowPanels {
		return false
	}
	fsp := pf.GetActivePanel()
	if fsp != nil && fsp.ProviderOpenTask != nil {
		ctrl := (e.ControlKeyState & (vtinput.LeftCtrlPressed | vtinput.RightCtrlPressed)) != 0
		alt := (e.ControlKeyState & (vtinput.LeftAltPressed | vtinput.RightAltPressed)) != 0
		shift := (e.ControlKeyState & vtinput.ShiftPressed) != 0
		if alt && !ctrl && !shift && (e.VirtualKeyCode == vtinput.VK_LEFT || e.VirtualKeyCode == vtinput.VK_RIGHT) {
			// History navigation is safe while a cache-first provider restore is
			// pending: it cancels that restore and uses persistentPath, not the
			// source VFS hidden beneath the cached rows.
			return false
		}
		// Cached rows from the destination are visible immediately, but the old
		// VFS remains installed until the asynchronous provider restore succeeds.
		// Route keys through the panel so file actions cannot accidentally target
		// the old filesystem. Cursor/workspace UI remains responsive; Esc cancels.
		return true
	}
	if fsp == nil || !fsp.FastFindMode {
		// The global hotkey dispatcher runs after this veto but before the
		// normal PanelsFrame.ProcessKey path. A focused alt panel gets its
		// own keys first: F2 toggles wrap in quick view and must not fire
		// Panel.UserMenu, and every panel names the rest of its keys
		// (altPanelKeyOwner). Without that the player's Ctrl+Up moved the
		// split. A panel with no file under a cursor keeps the file keys too:
		// F5, F6 and F8 in the quick view or the info panel copied, moved and
		// deleted a file of the panel hidden behind it.
		if pf.ActiveIdx >= 0 && pf.ActiveIdx < len(pf.AltPanels) {
			if a := pf.AltPanels[pf.ActiveIdx]; a != nil && a.IsFocused() {
				if e.VirtualKeyCode == vtinput.VK_F2 {
					return true
				}
				if owner, ok := a.(altPanelKeyOwner); ok && owner.OwnsKey(e) {
					return true
				}
				if !altPanelListsFiles(a) && plainFileKey(e) {
					return true
				}
			}
		}
		return false
	}
	// The open search keeps its keys from the hotkey table: Esc must not
	// become Panel.Toggle, F2 Panel.UserMenu, Ctrl+Enter
	// Panel.InsertFileName (fastfind_keys.go).
	return fsp.fastFindKeeps(e)
}

// processKey is ProcessKey without the command-line selection bookkeeping
// (frame_copy_cmdline.go).
func (pf *PanelsFrame) processKey(e *vtinput.InputEvent) bool {
	pf.updateConsoleOverlayModifiers(e)
	if pf.userScreenKey(e) {
		return true
	}
	if pf.consumeHostConsoleReply(e) {
		return true
	}
	if pf.cmdlinePasteKey(e) {
		return true
	}
	ctrl := (e.ControlKeyState & (vtinput.LeftCtrlPressed | vtinput.RightCtrlPressed)) != 0
	alt := (e.ControlKeyState & (vtinput.LeftAltPressed | vtinput.RightAltPressed)) != 0
	shift := (e.ControlKeyState & vtinput.ShiftPressed) != 0
	if pf.ShowPanels && e.KeyDown && alt && shift && !ctrl {
		if fsp := pf.GetActivePanel(); fsp != nil {
			if temp, ok := fsp.Vfs.(*TempPanelVFS); ok {
				if e.VirtualKeyCode == vtinput.VK_F3 {
					temp.showSelectedOnPassive(pf)
					return true
				}
				if slot, ok := tempPanelSlotKey(e); ok {
					return temp.switchToSlot(pf, fsp, slot)
				}
			}
		}
	}

	// Plain Esc on a highlighted mouse selection only dismisses the
	// highlight (#881). The key is consumed instead of reaching the shell,
	// so a selection can be backed out of without the running command
	// seeing an escape (readline/zsh treat it as a line reset, much like
	// Ctrl+C). The matching key-up is swallowed too, so win32-input-mode
	// and kitty-protocol apps never receive a release without its press.
	if !pf.ShowPanels && e.Type == vtinput.KeyEventType &&
		e.VirtualKeyCode == vtinput.VK_ESCAPE && !ctrl && !alt && !shift {
		if e.KeyDown && pf.TermView.HasSelection() {
			pf.TermView.ClearSelection()
			pf.termSelEscHeld = true
			if vtui.FrameManager != nil {
				vtui.FrameManager.Redraw()
			}
			return true
		}
		if !e.KeyDown && pf.termSelEscHeld {
			pf.termSelEscHeld = false
			return true
		}
	}

	// A keyboard action starts a new terminal interaction. Clear the old
	// mouse highlight before forwarding the key to a shell or terminal app;
	// otherwise it remains painted until another mouse click.
	if !pf.ShowPanels && e.Type == vtinput.KeyEventType && e.KeyDown && pf.TermView.HasSelection() {
		pf.TermView.ClearSelection()
		if vtui.FrameManager != nil {
			vtui.FrameManager.Redraw()
		}
	}

	// Workspace switching is global and must remain reachable while a child
	// process owns the terminal. Returning false lets FrameManager handle both
	// directions instead of forwarding the key to an AltScreen application or
	// to a busy ordinary terminal.PTY such as the Python REPL.
	//
	// Ctrl+Shift+Tab (Previous) is always ours: nothing below can tell it
	// apart from Ctrl+Tab anyway without an advanced protocol, so claiming it
	// unconditionally never costs a terminal app a key it could otherwise use.
	// Plain Ctrl+Tab (Next) is only ours without an advanced protocol
	// negotiated (Win32InputMode or the kitty keyboard protocol): a legacy
	// terminal cannot distinguish Ctrl+Tab from plain Tab, so grabbing it
	// there would take Tab itself away from whatever runs in the terminal. An
	// app that negotiated the advanced protocol gets Ctrl+Tab for itself
	// instead (far2l's own panel switch, for one) — its own Ctrl+Shift+Tab
	// still goes to f4 (f4#128).
	if e.Type == vtinput.KeyEventType && e.VirtualKeyCode == vtinput.VK_TAB && ctrl && !alt {
		advanced := pf.TermView.Win32InputMode || pf.TermView.KittyFlags.Load() != 0
		if shift || !advanced {
			return false
		}
	}
	// Ctrl+N normally forks the active panels into a new workspace. Terminal
	// applications may use that key themselves, so this interception is a
	// default-on preference rather than an unconditional global shortcut.
	if e.Type == vtinput.KeyEventType && e.KeyDown && !pf.ShowPanels &&
		e.VirtualKeyCode == vtinput.VK_N && ctrl && !alt && !shift && config.App.TerminalCtrlNWorkspace {
		return false
	}

	// Raw input mode check at the very top. If an interactive AltScreen app is active (e.g. mc, htop),
	// we forward all non-global keys to terminal.PTY.
	if !pf.ShowPanels && pf.TermView.OnAltScreen() {
		if active := pf.GetActivePTY(); active != nil {
			if event := pf.TermView.Far2lInputEvent(e); len(event) != 0 {
				_, _ = pf.WritePTY(active, event)
				return true
			}
		}
		if e.KeyDown || pf.TermView.Win32InputMode || pf.TermView.KittyFlags.Load() != 0 {
			active := pf.GetActivePTY()
			if active != nil {
				if seq := keymap.TranslateInput(e, pf.TermView.Win32InputMode, int(pf.TermView.KittyFlags.Load()), pf.TermView.ApplicationCursorKeys); seq != "" {
					_, _ = pf.WritePTY(active, []byte(seq))
				}
			}
		}
		return true
	}

	// In search-first command focus, Alt+the grave key inserts a literal
	// backtick instead of toggling focus. Always insert the shell character,
	// including when the current keyboard layout reports 'ё'.
	if pf.SearchFirstMode() && pf.ShowPanels && pf.CommandLineFocused && e.KeyDown &&
		isCommandFocusToggleKey(e) && !ctrl && alt && !shift {
		pf.CmdLine.InsertString("`")
		return true
	}

	// Quake-style physical key: ` / ~ / ё toggles the explicit input
	// target in search-first mode and is never inserted as text.
	if pf.SearchFirstMode() && pf.ShowPanels && e.KeyDown && isCommandFocusToggleKey(e) && !ctrl && !alt && !shift {
		pf.SetCommandLineFocus(!pf.CommandLineFocused)
		return true
	}

	// If the active slot is showing a focused alt panel (Ctrl+L info,
	// Ctrl+Q quick-view, later Ctrl+T tree), let it consume its own
	// navigation keys first — plain arrows, PgUp/Dn, Home/End, F2
	// wrap-toggle. Anything the alt doesn't recognise falls through
	// to the normal chain, so Ctrl+L / Ctrl+Q / Tab still work -- except a
	// file key of a panel with no file under a cursor, which the chain would
	// apply to the file panel hidden behind it (altPanelListsFiles).
	if pf.ShowPanels && pf.AltPanels[pf.ActiveIdx] != nil && pf.AltPanels[pf.ActiveIdx].IsFocused() {
		alt := pf.AltPanels[pf.ActiveIdx]
		if alt.ProcessKey(e) {
			return true
		}
		if e.KeyDown && !altPanelListsFiles(alt) && plainFileKey(e) {
			return true
		}
	}

	// The open quick search or autofilter has the first say on a key, ahead
	// of the frame's own keys and the command line's (fastfind_keys.go,
	// #2186): it takes the keys that edit it, and any other key closes it
	// and goes on as if it had never been open. The key router has already
	// closed it for such a key; this covers the events that do not pass the
	// router, a key-bar click or a macro's keys.
	if pf.ShowPanels {
		if fsp := pf.GetActivePanel(); fsp != nil && fsp.FastFindMode {
			if fsp.fastFindKeeps(e) {
				return fsp.ProcessKey(e)
			}
			if fsp.fastFindClosesOn(e) && pf.CancelFastFind() && vtui.FrameManager != nil {
				vtui.FrameManager.Redraw()
			}
		}
	}
	// A non-empty command line gets first refusal for plain deletion. This is
	// intentionally after Fast Find, whose own query has a higher-priority
	// panel-local meaning, and before the active file panel and its actions.
	if pf.commandLineOwnsDeletion(e) || pf.commandLineOwnsCopy(e) {
		return pf.CmdLine.ProcessKey(e)
	}
	// Crash test hotkey: Ctrl+Alt+C. Not while a program owns the terminal:
	// the raw forwarding below hands the key to it, and a chord that belongs
	// to the running program must not bring down f4 together with it (#1376).
	terminalOwnsKeys := !pf.ShowPanels && (pf.IsPtyBusy() || pf.ShellMode == terminal.ShellModeHost)
	if e.VirtualKeyCode == vtinput.VK_C && alt && ctrl && e.KeyDown && !terminalOwnsKeys {
		panic("Manual safe crash triggered by user (Ctrl+Alt+C) for testing!")
	}

	// Ctrl+C on a remote panel that carries a term.PTY-integration hint
	// interrupts whatever is running on the far side, ahead of the
	// Panel.SplitReset action bound to Ctrl+C globally. A user driving
	// a remote command from the panel cmdline reaches for Ctrl+C to
	// stop it; making them switch to the terminal view first (Ctrl+O)
	// just to be heard would be worse than losing the split-reset
	// binding on remote panels.
	if e.KeyDown && ctrl && !alt && !shift && e.VirtualKeyCode == vtinput.VK_C && pf.interruptRemotePTY(nil) {
		return true
	}
	if e.Type == vtinput.FocusEventType {
		if !e.SetFocus {
			pf.CancelQuickSearchOnFocusLost()
		}
		pf.SetFocus(e.SetFocus)
		// Reload macros from disk when regaining focus to share them across instances
		if e.SetFocus && macro.MacroMgr != nil {
			macro.MacroMgr.Load()
		}
		// Propagate application focus without losing the explicit search-first target.
		if pf.SearchFirstMode() {
			pf.CmdLine.SetFocus(e.SetFocus && (pf.CommandLineFocused || !pf.ShowPanels))
		} else {
			pf.CmdLine.SetFocus(e.SetFocus)
		}
		pf.TermView.SetFocus(e.SetFocus)
		// A program that asked for CSI ? 1004 h hears of the window's focus.
		if !pf.ShowPanels {
			if rep := pf.TermView.FocusReport(e.SetFocus); rep != nil {
				if pty := pf.GetActivePTY(); pty != nil {
					_, _ = pf.WritePTY(pty, rep)
				}
			}
		}
		return true
	}

	// Handle bracketed paste for terminal apps
	if e.Type == vtinput.PasteEventType {
		pty := pf.localPTY()
		if !pf.ShowPanels && pf.TermView.BracketedPasteMode && pty != nil {
			if e.PasteStart {
				_, _ = pf.WritePTY(pty, []byte("\x1b[200~"))
			} else {
				_, _ = pf.WritePTY(pty, []byte("\x1b[201~"))
			}
			return true
		}
		// Editor view checks paste events internally, so we let it fall through if panels are shown
	}

	// Ctrl+O (Panel.Toggle) and Esc (Panel.Toggle:EscToggle) are handled
	// by the hotkey dispatcher; F3/F4 for the terminal log are bound in
	// the Terminal area with the TerminalQuiet condition.

	// In SimpleInline mode without panels the console view comes in two
	// flavours. Far style: f4 owns the keyboard, so keys go to its command
	// line and Enter falls through to the command execution path below,
	// leaving the user in the console. mc style: view only, any keypress
	// returns to the panels.
	// Must check e.KeyDown: without it, the trailing KeyUp of the very
	// Ctrl+O press that just hid the panels (handled above by the hotkey
	// dispatcher on its KeyDown) falls through to here unfiltered and
	// immediately flips panels back on — a hide/show flicker on every
	// single Ctrl+O press, most visible under Wine where KeyUp events are
	// reliably delivered as separate events.
	if pf.ShellMode == terminal.ShellModeSimpleInline && !pf.ShowPanels &&
		e.Type == vtinput.KeyEventType && e.KeyDown {
		if pf.consoleStyle() == terminal.ConsoleViewFar {
			vtui.DebugLog("FARKEY: char=%q vk=0x%X before cmdLine.ProcessKey", e.Char, e.VirtualKeyCode)
			if e.VirtualKeyCode != vtinput.VK_RETURN && pf.CmdLine != nil && pf.CmdLine.ProcessKey(e) {
				vtui.DebugLog("FARKEY: cmdLine.ProcessKey handled it, drawing overlay")
				pf.DrawConsoleOverlay()
				return true
			}
			vtui.DebugLog("FARKEY: cmdLine.ProcessKey did NOT handle it (fell through)")
		} else {
			pf.ShowPanels = true
			vtui.SetAltScreen(true)
			pf.SetBusy(false)
			if vtui.FrameManager != nil {
				vtui.FrameManager.HardRefresh()
			}
			return true
		}
	}

	// In Far-style host console with an overlay, route editing keys to CommandLine first.
	// Only while the shell is idle: a running program (pkzipc waiting for a
	// command, Far) owns the keyboard, and the overlay's command line must not
	// swallow what is typed for it (#1674).
	if !pf.ShowPanels && pf.ShellMode == terminal.ShellModeHost && pf.OverlayLines() > 0 && !pf.TerminalOwnsKeyboard() {
		if pf.handleHostConsoleTab(e) {
			return true
		}
		if e.VirtualKeyCode != vtinput.VK_RETURN {
			if pf.CmdLine.ProcessKey(e) {
				pf.drawHostConsoleOverlay()
				return true
			}
		}
	}

	// Char fallbacks for terminals that report Ctrl+\\ / Ctrl+[ / Ctrl+]
	// with an unexpected character or virtual key code. The canonical bindings
	// live in the action registry (Panel.GoRoot / Panel.InsertLeftPath /
	// Panel.InsertRightPath). Keep these before raw terminal forwarding so the
	// f4-owned command line still receives the shortcuts while panels are
	// hidden; a busy terminal process keeps ownership of the key.
	if pf.ShowPanels || !pf.IsPtyBusy() {
		if (e.VirtualKeyCode == vtinput.VK_OEM_5 || e.Char == '\\') && ctrl && !alt && !shift && e.KeyDown {
			if RunAction("Panel.GoRoot") {
				return true
			}
		}
		if (e.VirtualKeyCode == vtinput.VK_OEM_4 || e.Char == '[') && ctrl && !alt && !shift && e.KeyDown {
			if RunAction("Panel.InsertLeftPath") {
				return true
			}
		}
		if (e.VirtualKeyCode == vtinput.VK_OEM_6 || e.Char == ']') && ctrl && !alt && !shift && e.KeyDown {
			if RunAction("Panel.InsertRightPath") {
				return true
			}
		}
	}

	// Raw input mode fallback for active shell commands (non-AltScreen, e.g. ping),
	// and for any interactive shell session when host console mode is active.
	// We forward text and navigation to term.PTY, but let global shortcuts (Ctrl+Alt+Z) fall through.
	if !pf.ShowPanels && (pf.IsPtyBusy() || pf.ShellMode == terminal.ShellModeHost) {
		if active := pf.GetActivePTY(); active != nil {
			if event := pf.TermView.Far2lInputEvent(e); len(event) != 0 {
				_, _ = pf.WritePTY(active, event)
				return true
			}
		}
		if e.KeyDown || pf.TermView.Win32InputMode || pf.TermView.KittyFlags.Load() != 0 {
			active := pf.GetActivePTY()
			if active != nil {
				if seq := keymap.TranslateInput(e, pf.TermView.Win32InputMode, int(pf.TermView.KittyFlags.Load()), pf.TermView.ApplicationCursorKeys); seq != "" {
					_, _ = pf.WritePTY(active, []byte(seq))
				}
			}
		}
		return true
	}

	// Char fallbacks for terminals that report Ctrl+\ / Ctrl+[ / Ctrl+]
	// with an unexpected virtual key code: the canonical bindings live
	// in the action registry (Panel.GoRoot / Panel.InsertLeftPath /
	// Panel.InsertRightPath).
	// Folder bookmarks, far2l's hotkey scheme: [RightCtrl | Ctrl+Alt] + N
	// jumps to slot N, Ctrl+Shift+N stores the current directory there, and
	// [RightCtrl | Ctrl+Alt] + ~ goes home. The ctrl local above merges both
	// Ctrl keys, but here the side matters, so the flags are read directly.
	// Terminals that cannot tell the two Ctrls apart report LeftCtrlPressed
	// for either one — that is what the Ctrl+Alt alias (far2l offers the
	// same pair) is for.
	if e.KeyDown && !keymap.ConfigurableHotkeyOwnsPanelBookmark(keymap.GlobalHotkeysMgr, "Shell", e) {
		rctrl := (e.ControlKeyState & vtinput.RightCtrlPressed) != 0
		lctrl := (e.ControlKeyState & vtinput.LeftCtrlPressed) != 0
		isBookmarkGoto := (rctrl && !shift && !alt) || ((lctrl || rctrl) && alt && !shift)
		isBookmarkSave := (rctrl && shift && !alt) || ((lctrl || rctrl) && alt && shift)

		if e.VirtualKeyCode >= vtinput.VK_0 && e.VirtualKeyCode <= vtinput.VK_9 && (isBookmarkGoto || isBookmarkSave) {
			slot := int(e.VirtualKeyCode - vtinput.VK_0)
			if isBookmarkSave {
				pf.SaveBookmarkSlot(slot)
			} else {
				pf.GoToBookmarkSlot(slot)
			}
			return true
		}

		if e.VirtualKeyCode == vtinput.VK_OEM_3 && isBookmarkGoto {
			pf.GoToHomeFolder()
			return true
		}
		// The global hot keys of the drive-menu links are asked by the
		// application's key router, ahead of the macros and the hotkey table
		// (OpenDriveLinkForKey, f4#2171).
	}

	if !e.KeyDown {
		return false
	}

	// F9 raises the main menu bar (other F-keys are action bindings now).
	// Alt+F9 is term.App.ToggleWindowSize and must not fall through to this.
	//
	// Only the bar comes up, with the active panel's fixed side selected and
	// no dropdown: far2l's FilePanels::ProcessKey calls ShellOptions(0), and
	// only the LastCommand path -- Shift+F10, ShellOptions(1) -- follows the
	// Show() with ProcessKey(KEY_DOWN) (far2l/src/options.cpp). Down, Enter,
	// a letter hotkey or a click opens the dropdown from there, all of which
	// vtui's MenuBar already handles while Active (f4 issue #1144).
	if e.VirtualKeyCode == vtinput.VK_F9 && !alt {
		pos := 0 // Left
		if pf.ActiveIdx == 1 && pf.ShowPanels {
			pos = 4 // Right
		}
		pf.GetMenuBar()
		if len(pf.MenuBar.Items) == 0 {
			// An empty bar has nothing to raise, and vtui indexes Items
			// unconditionally once one is activated.
			return true
		}
		if pos >= len(pf.MenuBar.Items) {
			pos = 0
		}
		pf.MenuBar.Active = true
		pf.MenuBar.SelectPos = pos
		return true
	}
	if e.VirtualKeyCode == vtinput.VK_ESCAPE && pf.escClearsCommandLine() {
		pf.CmdLine.Clear()
		pf.CmdLine.Edit.HistoryPos = -1
		return true
	}
	// In classic navigation, a non-empty command line owns plain horizontal
	// arrows. With an empty line they remain panel navigation keys (including
	// Detailed view's Left/Right page mapping). Search-first uses explicit
	// focus below, while Vim retains its existing routing.
	if config.App.NavigationMode == config.NavigationClassic && pf.ShowPanels && !pf.CmdLine.IsEmpty() &&
		(e.VirtualKeyCode == vtinput.VK_LEFT || e.VirtualKeyCode == vtinput.VK_RIGHT) && !ctrl && !alt {
		return pf.CmdLine.ProcessKey(e)
	}
	// Vim-like hotkeys
	if config.App.NavigationMode == config.NavigationVim && pf.ShowPanels && !alt && !ctrl && !shift && e.Char != 0 && pf.CmdLine.Edit.HistoryPos == -1 {
		isFastFind := false
		if fsp := pf.GetActivePanel(); fsp != nil {
			isFastFind = fsp.FastFindMode
		}

		isChatFocused := false
		if pf.AltPanels[pf.ActiveIdx] != nil && pf.AltPanels[pf.ActiveIdx].Kind() == "ai_chat" && pf.AltPanels[pf.ActiveIdx].IsFocused() {
			isChatFocused = true
		}

		// If fast find or chat is active, Vim hotkeys must be ignored to allow typing 'j', 'k', etc.
		if !isFastFind && !isChatFocused {
			now := time.Now()
			key := e.Char
			cmdLineText := pf.CmdLine.Edit.GetText()

			// Double-press actions (dd, cc, mm)
			if pf.LastKey == key && now.Sub(pf.lastKeyEvent) < 400*time.Millisecond && (cmdLineText == "" || cmdLineText == string(key)) {
				var cmd int
				switch key {
				case 'd':
					cmd = appcmd.CmDelete
				case 'c':
					cmd = appcmd.CmCopy
				case 'm':
					cmd = appcmd.CmMove
				}
				if cmd != 0 {
					pf.CmdLine.Clear()
					vtui.FrameManager.EmitCommand(cmd, nil)
					pf.LastKey = 0
					return true
				}
			}

			// Single-key navigation (strictly only if command line is empty)
			if cmdLineText == "" {
				if fsp := pf.GetActivePanel(); fsp != nil {
					if key == 'j' {
						fsp.ProcessKey(&vtinput.InputEvent{Type: vtinput.KeyEventType, KeyDown: true, VirtualKeyCode: vtinput.VK_DOWN})
						pf.autoplayPlayerForPanel(fsp, &vtinput.InputEvent{KeyDown: true, VirtualKeyCode: vtinput.VK_DOWN})
						return true
					}
					if key == 'k' {
						fsp.ProcessKey(&vtinput.InputEvent{Type: vtinput.KeyEventType, KeyDown: true, VirtualKeyCode: vtinput.VK_UP})
						pf.autoplayPlayerForPanel(fsp, &vtinput.InputEvent{KeyDown: true, VirtualKeyCode: vtinput.VK_UP})
						return true
					}
				}
			}

			// Record current key as a potential prefix for the next event
			if key == 'd' || key == 'c' || key == 'm' {
				pf.LastKey = key
				pf.lastKeyEvent = now
			} else {
				pf.LastKey = 0
			}
		}
	}

	// Ctrl+J, the line feed a terminal driver shows for Ctrl+Enter-like input (K-74)
	if e.VirtualKeyCode == vtinput.VK_J && ctrl && !alt && !shift && e.KeyDown {
		if fsp := pf.GetActivePanel(); fsp != nil {
			if opener, ok := fsp.Vfs.(interface{ OpenInRegedit() error }); ok {
				if err := opener.OpenInRegedit(); err != nil {
					vtui.ShowMessage(" Error ", err.Error(), []string{"&Ok"})
				}
				return true
			}
		}
		pf.InsertSelectedFileName()
		return true
	}

	// Enter handling
	if e.VirtualKeyCode == vtinput.VK_RETURN {
		// The hotkey filter normally handles Ctrl+Enter and Shift+Enter.
		// Keep in-frame fallbacks because platform input and injected events
		// can bypass that filter; under no circumstances should a modified
		// Enter become plain Enter and enter the selected directory or run
		// the command line. Hidden panels are included: an AltScreen app or
		// a busy term.PTY has already been served by the raw-forwarding returns
		// at the top of this function, so reaching this point means f4
		// itself owns the keyboard and the panel cursor is still live.
		if ctrl && !alt && !shift {
			pf.InsertSelectedFileName()
			return true
		}
		if ctrl && shift && !alt {
			pf.InsertPassiveFileName()
			return true
		}
		if shift && !ctrl && !alt {
			RunAction("Panel.SystemExplorer")
			return true
		}
		commandInputActive := !pf.SearchFirstMode() || pf.CommandLineFocused || !pf.ShowPanels
		if commandInputActive && !pf.CmdLine.IsEmpty() {
			cmd := pf.CmdLine.Edit.GetText()
			if cmdline.CommandHasUnmatchedQuote(cmd, terminal.WindowsShellSyntax()) {
				vtui.ShowMessage(" Error ", "Unmatched quote in command. Close the quote and press Enter again.", []string{"&Ok"})
				return true
			}
			pf.AddCommandHistory(cmd)
			pf.CmdLine.Edit.HistoryPos = -1

			trimmedCmd := strings.TrimSpace(cmd)
			lowerCmd := strings.ToLower(trimmedCmd)
			if DispatchCommandPrefix(pf, trimmedCmd) {
				pf.CmdLine.Clear()
				if pf.SearchFirstMode() && !config.App.SearchCommandStayFocused {
					pf.SetCommandLineFocus(false)
				}
				return true
			}
			if lowerCmd == "exit f4" {
				pf.CmdLine.Clear()
				if pf.SearchFirstMode() && !config.App.SearchCommandStayFocused {
					pf.SetCommandLineFocus(false)
				}
				vtui.FrameManager.EmitCommand(vtui.CmQuit, nil)
				return true
			}

			// Intercept directory changes (cd, chdir, drive letters on
			// Windows) so the panel follows them instead of the shell.
			targetPath, isDirChange := parseDirChangeCommand(trimmedCmd)
			if !isDirChange && lowerCmd == "exit" {
				pf.CmdLine.Clear()
				if pf.SearchFirstMode() && !config.App.SearchCommandStayFocused {
					pf.SetCommandLineFocus(false)
				}
				pf.resetLocalShell()
				return true
			}

			// Intercept Far Manager output capturing commands
			if strings.HasPrefix(lowerCmd, "clip:<<") || strings.HasPrefix(lowerCmd, "view:<<") || strings.HasPrefix(lowerCmd, "edit:<<") {
				idx := strings.Index(lowerCmd, ":<<")
				action := lowerCmd[:idx]
				actualCmd := strings.TrimSpace(trimmedCmd[idx+3:])

				pf.CmdLine.Clear()
				if pf.SearchFirstMode() && !config.App.SearchCommandStayFocused {
					pf.SetCommandLineFocus(false)
				}
				executeCapturedCommand(pf, action, actualCmd)
				return true
			}

			// A plain edit:<path> opens the named file. Keep this after
			// edit:<< so captured command output keeps its existing meaning.
			if editPath, ok := parsePlainEditCommand(trimmedCmd); ok {
				pf.CmdLine.Clear()
				if pf.SearchFirstMode() && !config.App.SearchCommandStayFocused {
					pf.SetCommandLineFocus(false)
				}
				editPath = ExpandPathEnv(editPath)
				if fsp := pf.GetActivePanel(); fsp != nil && fileops.IsLocalOSVFS(fsp.Vfs) && !filepath.IsAbs(editPath) {
					editPath = fsp.Vfs.Join(fsp.Vfs.GetPath(), editPath)
				}
				OpenEditFileIn(pf, editPath)
				return true
			}

			// Apply to panel first
			if isDirChange {
				if fsp, ok := pf.Panels[pf.ActiveIdx].(*FileSystemPanel); ok {
					targetPath = ExpandPathEnv(targetPath)
					if pf.NavigateToPath(fsp, targetPath) {
						pf.CmdLine.Clear()
						if pf.SearchFirstMode() && !config.App.SearchCommandStayFocused {
							pf.SetCommandLineFocus(false)
						}

						// Sync the background term.PTY synchronously to satisfy tests and provide immediate state
						confirmed, sent := pf.syncPTYDirectory(fsp.Vfs.GetPath(), fsp.Vfs)
						if confirmed {
							pf.LastPtyPath = fsp.Vfs.GetPath()
							pf.LastPtyVFS = fsp.Vfs
							pf.ptySyncTriedPath, pf.ptySyncTriedVFS = "", nil
						} else if sent {
							pf.ptySyncTriedPath, pf.ptySyncTriedVFS = fsp.Vfs.GetPath(), fsp.Vfs
						}

						return true
					}
				}
			}

			// A remote filesystem may support commands without exposing an
			// interactive term.PTY. Android FISH+ deliberately uses this shape over ADB
			// shell_v2: route the typed command to its job runner instead of falling
			// through to the local Windows shell. SSH-backed FISH+ keeps using its
			// term.PTY below, preserving the full interactive terminal experience.
			if fsp := pf.GetActivePanel(); fsp != nil && !fileops.IsLocalOSVFS(fsp.Vfs) && !vfsHasRemotePTY(fsp.Vfs) {
				if runner, ok := fsp.Vfs.(vfs.CommandRunner); ok {
					pf.CmdLine.Clear()
					pf.CmdLine.Edit.HistoryPos = -1
					if pf.SearchFirstMode() && !config.App.SearchCommandStayFocused {
						pf.SetCommandLineFocus(false)
					}
					showRemoteCommandOutput(pf, runner, fsp.Vfs.GetPath(), cmd)
					return true
				}
			}

			// Fallthrough for regular commands or if directory change failed
			if pf.ShellMode == terminal.ShellModeSimpleInline {
				pf.CmdLine.Clear()
				if pf.SearchFirstMode() && !config.App.SearchCommandStayFocused {
					pf.SetCommandLineFocus(false)
				}
				var dir string
				if fsp, ok := pf.Panels[pf.ActiveIdx].(*FileSystemPanel); ok {
					dir = fsp.Vfs.GetPath()
				}
				pf.RunSimpleInlineCommand(dir, cmd)
				return true
			}

			if pf.ShellMode == terminal.ShellModeSimpleCaptured {
				pf.CmdLine.Clear()
				if pf.SearchFirstMode() && !config.App.SearchCommandStayFocused {
					pf.SetCommandLineFocus(false)
				}
				var dir string
				if fsp, ok := pf.Panels[pf.ActiveIdx].(*FileSystemPanel); ok {
					dir = fsp.Vfs.GetPath()
				}
				pf.RunSimpleCapturedCommand(dir, cmd)
				return true
			}

			activePty := pf.GetActivePTY()
			if activePty != nil {
				var path string
				isWindowsShell := terminal.WindowsShellSyntax()
				var localShellVFS vfs.VFS
				var integration vfs.PtyShellIntegration
				if fsp, ok := pf.Panels[pf.ActiveIdx].(*FileSystemPanel); ok {
					if fileops.IsLocalOSVFS(fsp.Vfs) {
						path = fsp.Vfs.GetPath()
						localShellVFS = fsp.Vfs
					} else if vfsHasRemotePTY(fsp.Vfs) {
						path = fsp.Vfs.GetPath()
						isWindowsShell = false
					}
					// A VFS that carries its own term.PTY-shell templates
					// takes over the wire-command composition. FISH+
					// against a Windows peer takes this branch so the
					// term.PTY (cmd.exe by default) gets syntax cmd actually
					// parses — the bash-shaped OSC-133-wrapped template
					// below would come through as literal noise.
					if integ, ok2 := fsp.Vfs.(vfs.PtyShellIntegration); ok2 {
						integration = integ
					}
				}

				var fullWireCmd string
				isBackground := false
				if !isWindowsShell {
					isBackground = strings.HasSuffix(strings.TrimSpace(cmd), "&")
				}

				if isWindowsShell {
					cmd = cmdline.ResolveWindowsCommand(cmd)
				}

				// The local Unix term.PTY is a persistent shell session. Its current
				// directory must not be reset to the panel path before every
				// command: doing that discards a `cd` performed by an alias. The
				// panel still synchronizes the shell when the panel itself moves;
				// this one-shot check only covers an Enter arriving before the
				// next frame refresh.
				if localShellVFS != nil && !isWindowsShell {
					synced := pf.syncPTYDirectoryOnce(path, localShellVFS)
					// Only drop the panel path from the command about to be
					// composed once the shell is confirmed to be there.
					// syncPTYDirectory reports false when path needs sudo to
					// even be looked at (f4#1255): the plain "cd" it just sent
					// to this unprivileged shell may well have been refused,
					// and blanking path here regardless is exactly what let
					// the command that follows run in the shell's previous,
					// unrelated directory instead. Keeping path non-empty
					// makes the command below carry its own "cd '<path>' &&"
					// again, so a refusal surfaces as the shell's own visible
					// error rather than a silent wrong-directory run.
					if synced {
						path = ""
					}
				}

				if integration != nil {
					if seq := integration.PtyRunCommand(path, cmd); len(seq) > 0 {
						fullWireCmd = string(seq)
						pf.BeginPromptDrivenExecution()
						pf.ReturnToPanels = pf.ShowPanels
					}
				} else if isWindowsShell {
					// Use a combined command for reliable excision in term.AnsiParser: cd /d "path" & command
					if path != "" {
						fullWireCmd = fmt.Sprintf("cd /d \"%s\" & %s\r", path, cmd)
					} else {
						fullWireCmd = fmt.Sprintf("%s\r", cmd)
					}
					pf.BeginPromptDrivenExecution()
					pf.ReturnToPanels = pf.ShowPanels
				} else {
					// Unix
					if isBackground {
						if path != "" {
							sqPath := strings.ReplaceAll(path, "'", "'\\''")
							fullWireCmd = fmt.Sprintf(" set +H; cd '%s' && %s\r", sqPath, cmd)
						} else {
							fullWireCmd = " " + cmd + "\r"
						}
					} else {
						// Managed foreground command.
						//
						// The command runs through eval, and it has to. The
						// wrapper below carries the OSC 133 markers that tell
						// f4 the command is over, and the shell parses the
						// whole line before running any of it: a syntax error
						// anywhere in it -- a bare ">", an unbalanced quote --
						// makes the shell reject the group entire, markers
						// included, and f4 waits forever for a completion that
						// was never going to be printed. eval parses the user's
						// text separately, so a syntax error in it is reported
						// and returns non-zero while the wrapper around it
						// still runs. It also keeps an unterminated quote from
						// putting the shell into PS2 continuation, where it
						// would sit swallowing everything typed next.
						sqCmd := ShellSingleQuote(cmd)
						wrapped := terminal.ManagedForegroundCommand(sqCmd)
						if path != "" {
							sqPath := strings.ReplaceAll(path, "'", "'\\''")
							inDir := terminal.ManagedForegroundCommandInDirectory
							// A folder the panel entered through the sudo
							// helper: run the command there through sudo
							// instead of failing on the refused cd (f4#1255).
							if osfs, isOS := localShellVFS.(*vfs.OSVFS); isOS && osfs.NeedsElevationToEnter(path) {
								inDir = terminal.ManagedForegroundCommandInElevatedDirectory
							}
							fullWireCmd = fmt.Sprintf(" %s\r", inDir("'"+sqPath+"'", sqCmd))
						} else {
							fullWireCmd = fmt.Sprintf(" %s\r", wrapped)
						}
						pf.BeginManagedExecution()
						pf.ReturnToPanels = pf.ShowPanels
					}
				}

				// Print the clean command in the local terminal echo
				// so the user sees what was sent. OSC-133 mute is only
				// safe for the shells that emit the matching D marker
				// — the bash templates above do, cmd.exe and the
				// integration path do not.
				if !isWindowsShell && integration == nil {
					pf.TermView.PrintCleanCommand(cmd)
					if !isBackground {
						pf.TermView.SetMuted(true)
					}
				} else if integration != nil {
					pf.TermView.PrintCleanCommand(cmd)
				}
				pf.workspaceCommandTitle = workspaceCommandName(trimmedCmd)
				_, _ = pf.WritePTY(activePty, []byte(fullWireCmd))
				if isWindowsShell && integration == nil {
					if cmdline.IsBatchCommand(cmd) {
						pf.CmdSession.NoteBatchExecution()
					}
					pf.NoteLocalShellLineSent(activePty)
				}
			}

			pf.CmdLine.Clear()
			if pf.SearchFirstMode() && !config.App.SearchCommandStayFocused {
				pf.SetCommandLineFocus(false)
			}
			pf.HidePanelsForCommand()
			return true
		} else if pf.SearchFirstMode() && pf.CommandLineFocused && pf.ShowPanels {
			// An empty command line must not activate the selected panel item.
			return true
		} else if !pf.ShowPanels {
			activePty := pf.GetActivePTY()
			if activePty != nil {
				_, _ = pf.WritePTY(activePty, []byte("\r"))
			}
			return true
		} else {

			// CommandLine is empty, panels are visible. A focused panel
			// plugin that did not claim Enter leaves it unclaimed: the file
			// under the hidden file panel's cursor must not be entered or
			// executed (vfs.PanelKeyProvider, f4#312).
			if pf.focusedPluginPanel() != nil {
				return true
			}
			if fsp := pf.GetActivePanel(); fsp != nil && !ctrl && !alt && !shift &&
				DispatchPanelAction(pf, vfs.PanelActionActivate, SelectedPanelActionPaths(fsp)) {
				return true
			}

			// 1. Try passing to panel to handle directory entry.
			handled := pf.Active().ProcessKey(e)

			// 2. If panel didn't handle it, it's a file. Execute or open it.
			if !handled {
				fsp := pf.GetActivePanel()
				if fsp == nil {
					return true
				}

				name := fsp.GetSelectedName()
				if name != "" && name != ".." {
					path := fsp.Vfs.Join(fsp.Vfs.GetPath(), name)
					Execute(pf, fsp.Vfs, fsp.Vfs.GetPath(), name, path)
				}
			}
			return true
		}
	}

	// Selection by mask (+, -, *) typed as plain characters on an empty
	// command line. The gray numpad keys are bound to the corresponding
	// actions (Panel.SelectGroup / DeselectGroup / InvertSelection);
	// both paths are suspended while fast find is active. The character
	// path is only a fallback for terminals that do not say which key was
	// pressed (maskCharFallbackApplies, f4#1989).
	if pf.ShowPanels && config.App.NavigationMode != config.NavigationSearchFirst && !alt && !ctrl && pf.CmdLine.IsEmpty() &&
		pf.focusedPluginPanel() == nil {
		if (e.Char == '+' || e.Char == '-' || e.Char == '*') && maskCharFallbackApplies(e) {
			isFastFind := false
			if fsp := pf.GetActivePanel(); fsp != nil && fsp.FastFindMode {
				isFastFind = true
			}
			if !isFastFind {
				switch e.Char {
				case '+':
					RunAction("Panel.SelectGroup")
				case '-':
					RunAction("Panel.DeselectGroup")
				case '*':
					RunAction("Panel.InvertSelection")
				}
				return true
			}
		}
	}
	// 2. Try global hotkeys handled by PanelsFrame
	// Ctrl+Shift+Left / Ctrl+Shift+Right open the drive menu for the
	// corresponding visual panel without changing the active panel — but
	// only while there is no text to select, see commandLineOwnsSelection.
	if (e.VirtualKeyCode == vtinput.VK_LEFT || e.VirtualKeyCode == vtinput.VK_RIGHT) && ctrl && !alt && shift && e.KeyDown && pf.ShowPanels &&
		!pf.commandLineOwnsSelection(e) {
		panelIdx := 0
		if e.VirtualKeyCode == vtinput.VK_RIGHT {
			panelIdx = 1
		}
		pf.ShowDriveMenu(panelIdx)
		return true
	}

	// Tab switches panels
	if e.VirtualKeyCode == vtinput.VK_TAB && !ctrl {
		if pf.ShowPanels && (!pf.SearchFirstMode() || !pf.CommandLineFocused) {
			otherIdx := 1 - pf.ActiveIdx
			otherVisible := pf.Wide || (otherIdx == 0 && pf.ShowLeftPanel) || (otherIdx == 1 && pf.ShowRightPanel)
			if otherVisible {
				pf.ActiveIdx = otherIdx
				if pf.Wide {
					pf.WidePanel = pf.ActiveIdx
					pf.ResizeConsole(pf.LastW, pf.LastH)
					pf.LastKey = 0
					return true
				}
				pf.LastKey = 0
				if pf.SearchFirstMode() {
					pf.SetCommandLineFocus(false)
				}
				return true
			}
		}
		if config.App.CommandLineAutoComplete && !pf.CmdLine.IsEmpty() {
			acMenu := cmdline.NewCompletionMenu(pf.CmdLine.Edit)
			if acMenu.HasMatches() {
				vtui.FrameManager.Push(acMenu)
				return true
			}
		}
		if pf.ShowPanels {
			return true
		}
	}

	// With a non-empty command line, Ctrl+Left/Right are word navigation
	// in the command line; the panel-split resize actions on the same
	// keys are gated by the EmptyCommandLine condition and lose.
	if (e.VirtualKeyCode == vtinput.VK_LEFT || e.VirtualKeyCode == vtinput.VK_RIGHT) && ctrl && !alt && !shift && e.KeyDown && pf.ShowPanels && !pf.CmdLine.IsEmpty() {
		if pf.CmdLine.IsVisible() {
			pf.CmdLine.ProcessKey(e)
			return true
		}
	}

	// Ctrl+Shift+Left/Right extend that selection word by word. This has
	// to run before the injected-event hotkey lookup below, which would
	// otherwise reach the drive menu the same way the filter does.
	if pf.commandLineOwnsSelection(e) {
		pf.CmdLine.ProcessKey(e)
		return true
	}

	// 3. Try Active Panel. Not while a panel plugin owns the keyboard: the
	// FileSystemPanel under it is hidden, and a key the plugin declined
	// (Enter, Ins, Del, a letter...) must not move, mark or open a file the
	// user cannot see (vfs.PanelKeyProvider, f4#312).
	if pf.ShowPanels && (!pf.SearchFirstMode() || !pf.CommandLineFocused) {
		if pf.focusedPluginPanel() == nil && pf.Active().ProcessKey(e) {
			pf.autoplayPlayerForPanel(pf.GetActivePanel(), e)
			return true
		}
	} else {
		// Navigation keys in the command line use command history, whether
		// panels are hidden or search-first focus is explicitly below.
		if e.VirtualKeyCode == vtinput.VK_UP || (e.VirtualKeyCode == vtinput.VK_E && ctrl) {
			pf.CmdLine.Edit.HistoryUp()
			return true
		}
		if e.VirtualKeyCode == vtinput.VK_DOWN || (e.VirtualKeyCode == vtinput.VK_X && ctrl) {
			pf.CmdLine.Edit.HistoryDown()
			return true
		}
	}

	// 4. Injected-event fallback: synthesized key events (a KeyBar mouse
	// click, InjectEvents from a widget) bypass FrameManager.EventFilter
	// and therefore skip the hotkey manager the F-key actions moved into
	// after the KeyBind refactor. Route them through the same lookup so
	// clicking F3/F4/F5/… on the bottom bar still triggers View/Edit/Copy.
	// Real key events reach ProcessKey only when Filter already declined
	// them, so re-checking here is a no-op for those.
	if MacroHotkey(e) {
		return true
	}

	// 5. Fallback: pass to CommandLine (handles text, Backspace, Delete, etc.)
	if (!pf.SearchFirstMode() || pf.CommandLineFocused || !pf.ShowPanels) && pf.CmdLine.ProcessKey(e) {
		pf.CmdLine.SetFocus(true)
		return true
	}

	return false
}

// userScreenKey implements far2l's Ctrl+Alt+Shift hold-to-peek behavior only
// when the child-input protocol negotiated by the shell reports key releases.
func (pf *PanelsFrame) userScreenKey(e *vtinput.InputEvent) bool {
	if e == nil || e.Type != vtinput.KeyEventType || pf.TermView == nil || !pf.TermView.ReportsKeyUp() {
		return false
	}
	modifier := e.VirtualKeyCode == vtinput.VK_LCONTROL || e.VirtualKeyCode == vtinput.VK_RCONTROL ||
		e.VirtualKeyCode == vtinput.VK_LMENU || e.VirtualKeyCode == vtinput.VK_RMENU ||
		e.VirtualKeyCode == vtinput.VK_LSHIFT || e.VirtualKeyCode == vtinput.VK_RSHIFT
	if !modifier {
		return false
	}
	if !e.KeyDown && pf.userScreenChordActive {
		pf.userScreenChordActive = false
		if !pf.ShowPanels {
			pf.TogglePanelsVisibility()
		}
		return true
	}
	ctrl := e.ControlKeyState&(vtinput.LeftCtrlPressed|vtinput.RightCtrlPressed) != 0 ||
		e.VirtualKeyCode == vtinput.VK_LCONTROL || e.VirtualKeyCode == vtinput.VK_RCONTROL
	alt := e.ControlKeyState&(vtinput.LeftAltPressed|vtinput.RightAltPressed) != 0 ||
		e.VirtualKeyCode == vtinput.VK_LMENU || e.VirtualKeyCode == vtinput.VK_RMENU
	shift := e.ControlKeyState&vtinput.ShiftPressed != 0 ||
		e.VirtualKeyCode == vtinput.VK_LSHIFT || e.VirtualKeyCode == vtinput.VK_RSHIFT
	if e.KeyDown && ctrl && alt && shift && pf.ShowPanels {
		pf.userScreenChordActive = true
		pf.TogglePanelsVisibility()
		return true
	}
	return false
}
func (pf *PanelsFrame) HandleBroadcast(cmd int, args any) bool {
	if cmd == appcmd.CmFileChanged {
		pf.RefreshAll()
		return true
	}
	return pf.BaseFrame.HandleBroadcast(cmd, args)
}

// hitAltPanel returns the index (0 or 1) of the alt panel whose
// on-screen area contains (mx, my), or -1 if none. Respects the
// per-side hidden flags so a click over a hidden slot doesn't
// accidentally target its ghost alt panel.
func (pf *PanelsFrame) hitAltPanel(mx, my int) int {
	for i, a := range pf.AltPanels {
		if a == nil {
			continue
		}
		if pf.Wide && i != pf.WidePanel {
			continue
		}
		if !pf.Wide && i == 0 && !pf.ShowLeftPanel {
			continue
		}
		if !pf.Wide && i == 1 && !pf.ShowRightPanel {
			continue
		}
		x1, y1, x2, y2 := a.GetPosition()
		if mx >= x1 && mx <= x2 && my >= y1 && my <= y2 {
			return i
		}
	}
	return -1
}

// handleTerminalMouseSelection implements xterm-style text selection
// over the terminal viewport when panels are hidden and no TUI has
// grabbed the mouse via a tracking-mode escape. LMB starts / extends
// a selection, dbl/triple-click selects word / line, Alt+LMB drag
// switches to a rectangular block, releasing LMB auto-copies to the
// clipboard, RMB pastes clipboard content into the f4 command line when it
// owns the visible input, or into the term.PTY otherwise. Returns true when it
// consumed the event.
func (pf *PanelsFrame) hiddenConsoleCommandLineOwnsInput() bool {
	if pf.ShowPanels || pf.CmdLine == nil || !pf.CmdLine.IsVisible() {
		return false
	}

	// zoin-bot: a visible f4 command line must receive mouse paste through
	// the edit control, otherwise Enter can execute text that was never drawn.
	switch pf.ShellMode {
	case terminal.ShellModeHost:
		return pf.consoleStyle() == terminal.ConsoleViewFar && pf.IsHostConsoleActive() && !pf.TerminalOwnsKeyboard()
	case terminal.ShellModeSimpleInline:
		return pf.consoleStyle() == terminal.ConsoleViewFar && pf.ConsoleViewActive()
	default:
		return pf.TermView != nil && !pf.TermView.OnAltScreen() && !pf.IsPtyBusy()
	}
}

func (pf *PanelsFrame) pasteHiddenConsoleText(text string) {
	if text == "" {
		return
	}
	pf.CmdLine.InsertString(text)
	pf.CmdLine.SetFocus(true)
	if pf.ShellMode == terminal.ShellModeHost {
		pf.drawHostConsoleOverlay()
	} else if vtui.FrameManager != nil {
		vtui.FrameManager.Redraw()
	}
}

func (pf *PanelsFrame) handleTerminalMouseSelection(e *vtinput.InputEvent) bool {
	if e.Type != vtinput.MouseEventType {
		return false
	}
	tv := pf.TermView
	if tv == nil {
		return false
	}
	mx, my := int(e.MouseX), int(e.MouseY)

	// Right button: paste on button-down so the release doesn't paste a second
	// time. The visible command line is handled before terminal hit testing.
	if e.ButtonState == vtinput.RightmostButtonPressed && e.KeyDown {
		if pf.hiddenConsoleCommandLineOwnsInput() {
			pf.pasteHiddenConsoleText(tv.ReadClipboard())
			return true
		}
		if !tv.InTerminalArea(mx, my) {
			return false
		}
		if pty := pf.GetActivePTY(); pty != nil {
			text := tv.ReadClipboard()
			if text != "" {
				if tv.BracketedPasteMode {
					_, _ = pf.WritePTY(pty, []byte("\x1b[200~"+text+"\x1b[201~"))
				} else {
					_, _ = pf.WritePTY(pty, []byte(text))
				}
			}
		}
		return true
	}

	// LMB fresh press — start / promote a selection. Guarded by
	// KeyDown=true and no-MouseMoved so this fires only on the
	// initial button-down (all hosts agree on that shape).
	if e.ButtonState == vtinput.FromLeft1stButtonPressed &&
		e.KeyDown && (e.MouseEventFlags&vtinput.MouseMoved) == 0 {
		if !tv.InTerminalArea(mx, my) {
			return false
		}
		alt := (e.ControlKeyState & (vtinput.LeftAltPressed | vtinput.RightAltPressed)) != 0

		now := time.Now()
		if pf.termSelClickN > 0 &&
			now.Sub(pf.termSelClickAt) < 400*time.Millisecond &&
			pf.termSelClickX == mx && pf.termSelClickY == my {
			pf.termSelClickN++
		} else {
			pf.termSelClickN = 1
		}
		pf.termSelClickAt = now
		pf.termSelClickX, pf.termSelClickY = mx, my

		// A fresh click always drops the previous highlight, so the
		// world resets before we start whatever this click resolves
		// into (single/double/triple).
		tv.ClearSelection()
		switch pf.termSelClickN {
		case 1:
			tv.StartSelection(mx, my, alt)
			pf.termSelDragging = true
		case 2:
			tv.SelectWordAt(mx, my)
			pf.termSelDragging = true
		default: // 3 or more
			tv.SelectLineAt(my)
			pf.termSelDragging = true
			pf.termSelClickN = 0
		}
		vtui.FrameManager.Redraw()
		return true
	}

	// From here on we act only while a drag is in progress; separate
	// motion-vs-release paths so we work across every backend:
	//   * Windows console: every mouse event has KeyDown=true; release
	//     is inferred from ButtonState transitioning to 0.
	//   * Wayland: motion has KeyDown=false, ButtonState=held; release
	//     KeyDown=false, ButtonState=0.
	//   * X11/purex11: motion has KeyDown=false, ButtonState=0; release
	//     KeyDown=false, ButtonState=held (X11 leaves the button code).
	//   * tty SGR: motion KeyDown=true (button+motion bit); release
	//     KeyDown=false, ButtonState=held.
	if !pf.termSelDragging {
		return false
	}

	// Drag — extend selection while the mouse moves with LMB held.
	if (e.MouseEventFlags & vtinput.MouseMoved) != 0 {
		tv.ExtendSelection(mx, my)
		vtui.FrameManager.Redraw()
		return true
	}

	// Release — the button is no longer down under any of the four
	// shapes above.
	releasedWayland := e.ButtonState == 0
	releasedElsewhere := !e.KeyDown
	if releasedWayland || releasedElsewhere {
		pf.termSelDragging = false
		if !tv.SelectionIsEmpty() {
			text := tv.ExtractSelection()
			if text != "" {
				// SetClipboard can hang for seconds behind far2l IPC
				// or xclip/wl-copy — same treatment as the grabber.
				go tv.CopySelectionToClipboard(text)
			}
		}
		vtui.FrameManager.Redraw()
		return true
	}

	return false
}

// processMiddleMouseGesture recognizes exactly one initial middle-button down
// and owns all following move/release events until the gesture is complete.
// The trigger result is true only for that first down.
func (pf *PanelsFrame) processMiddleMouseGesture(e *vtinput.InputEvent) (handled, trigger bool) {
	// Some Windows mice report wheel rotation with the middle-button bit still
	// set while the wheel is held. Rotation is never a click and must continue
	// to the regular wheel-routing path.
	if e.WheelDirection != 0 {
		return false, false
	}
	isMove := e.MouseEventFlags&vtinput.MouseMoved != 0
	if pf.middleMouseDown {
		if !isMove && (e.ButtonState&vtinput.FromLeft2ndButtonPressed == 0 || !e.KeyDown) {
			pf.middleMouseDown = false
		}
		return true, false
	}

	if e.ButtonState&vtinput.FromLeft2ndButtonPressed != 0 && e.KeyDown && !isMove {
		pf.middleMouseDown = true
		return true, true
	}
	return false, false
}

// middleClickKey is the key a wheel click in the panels stands for: Enter
// with the Shift and Ctrl the click was made with, so Shift + wheel click opens
// the system file manager and Ctrl + wheel click puts the file name into the
// command line, as Shift+Enter and Ctrl+Enter do (#2123). Alt is left out.
func middleClickKey(e *vtinput.InputEvent) *vtinput.InputEvent {
	return &vtinput.InputEvent{
		Type:            vtinput.KeyEventType,
		KeyDown:         true,
		VirtualKeyCode:  vtinput.VK_RETURN,
		ControlKeyState: e.ControlKeyState & (vtinput.ShiftPressed | vtinput.LeftCtrlPressed | vtinput.RightCtrlPressed),
	}
}

// terminalWantsMouseEvent applies the DEC mouse-tracking mode selected by
// the terminal application. SGR (1006) chooses the wire format; it does not
// itself request mouse events. In normal tracking mode (1000), applications
// receive button presses and releases only, not hover motion. Button-event
// tracking (1002) adds motion while a button is held; only any-event
// tracking (1003) reports the pointer moving with no button down. Every
// backend now delivers that hover motion (it is what underlines a URL under
// the pointer, #459), so a vim or mc that asked for 1002 must not see it.
func terminalWantsMouseEvent(mode int, e *vtinput.InputEvent) bool {
	if mode == 0 || e == nil {
		return false
	}
	if e.MouseEventFlags&vtinput.MouseMoved == 0 {
		return true
	}
	switch mode {
	case 1000:
		return false
	case 1002:
		return e.ButtonState != 0
	default:
		return true
	}
}

func (pf *PanelsFrame) terminalMouseEventForEncoding(e *vtinput.InputEvent) *vtinput.InputEvent {
	if e == nil || e.Type != vtinput.MouseEventType || e.WheelDirection != 0 ||
		e.MouseEventFlags&vtinput.MouseMoved != 0 {
		return e
	}

	local := *e
	if e.KeyDown && e.ButtonState != 0 {
		switch e.ButtonState {
		case vtinput.FromLeft1stButtonPressed, vtinput.FromLeft2ndButtonPressed, vtinput.RightmostButtonPressed:
			pf.terminalMouseButton = uint32(e.ButtonState)
		}
		return &local
	}

	// Windows keeps KeyDown set on MOUSE_EVENT records, including release
	// records. Its zero ButtonState is therefore the release signal, not a
	// buttonless press. Re-express it as a normal release with the remembered
	// button so SGR can emit the correct button code.
	if e.ButtonState == 0 && pf.terminalMouseButton != 0 {
		local.KeyDown = false
		local.ButtonState = pf.terminalMouseButton
	}
	pf.terminalMouseButton = 0
	return &local
}

func (pf *PanelsFrame) ProcessMouse(e *vtinput.InputEvent) bool {
	trace := menuClickTraced(e)
	if trace {
		vtui.DebugLog("MENUCLICK: frame press at (%d,%d) buttons=%#x flags=%#x mods=%#x showPanels=%v inset=%d always=%v barActive=%v capture=%T middle=%v",
			e.MouseX, e.MouseY, e.ButtonState, e.MouseEventFlags, e.ControlKeyState, pf.ShowPanels,
			vtui.FrameManager.WorkspaceTopInset(), config.App.AlwaysShowMenuBar,
			pf.MenuBar != nil && pf.MenuBar.Active, pf.PanelMouseCapture, pf.middleMouseDown)
	}
	// If panels are hidden, route relevant mouse events to term.PTY immediately
	if !pf.ShowPanels {
		active := pf.GetActivePTY()
		if active != nil {
			if event := pf.TermView.Far2lInputEvent(keymap.RebaseTerminalMouseEvent(
				e, pf.TermView.X1, pf.TermView.Y1, pf.TermView.Width, pf.TermView.Height,
			)); len(event) != 0 {
				_, _ = pf.WritePTY(active, event)
				return true
			}
		}
		mx, my := int(e.MouseX), int(e.MouseY)
		if pf.TermView != nil && e.WheelDirection == 0 {
			if changed := pf.TermView.UpdateURLHover(mx, my); changed {
				vtui.FrameManager.Redraw()
			}
			if viewer.CtrlMouseClick(e) {
				if rawURL, ok := pf.TermView.URLAt(mx, my); ok {
					viewer.OpenExternalURLAsync(rawURL)
					return true
				}
			}
		}
		if pf.TermView.MouseTrackingMode == 0 && e.Type == vtinput.MouseEventType &&
			e.WheelDirection == 0 && e.ButtonState == 0 {
			pf.terminalMouseButton = 0
		}
		if active != nil && terminalWantsMouseEvent(pf.TermView.MouseTrackingMode, e) {
			encoded := pf.terminalMouseEventForEncoding(e)
			seq := keymap.TranslateMouseInputWithMode(keymap.RebaseTerminalMouseEvent(
				encoded,
				pf.TermView.X1, pf.TermView.Y1,
				pf.TermView.Width, pf.TermView.Height,
			), pf.TermView.MouseSGRMode)
			_, _ = pf.WritePTY(active, []byte(seq))
			return true
		}
		// No TUI is grabbing the mouse — treat clicks/drags in the
		// terminal viewport as text selection with auto-copy on
		// release (xterm-style, and matches far2l's AdhocQuickEdit).
		if pf.handleTerminalMouseSelection(e) {
			return true
		}
		// If tracking is off, we still swallow clicks inside AltScreen to prevent hitting hidden panels
		return e.ButtonState != 0 || e.WheelDirection != 0
	}

	mx, my := int(e.MouseX), int(e.MouseY)
	if pf.ProcessDragOutGesture(e, mx, my) {
		if trace {
			vtui.DebugLog("MENUCLICK: taken by the drag-out gesture")
		}
		return true
	}

	// A heading must not activate a panel or synthesize Enter. Captures still
	// process releases below so dragging cannot remain armed.
	if e.WheelDirection == 0 && e.ButtonState != 0 && e.KeyDown &&
		pf.PanelMouseCapture == nil && !pf.middleMouseDown && pf.hitAltPanel(mx, my) < 0 {
		for i, p := range pf.Panels {
			if pf.Wide && i != pf.WidePanel || !pf.Wide && ((i == 0 && !pf.ShowLeftPanel) || (i == 1 && !pf.ShowRightPanel)) {
				continue
			}
			if fp, ok := p.(*FileSystemPanel); ok && fp.groupHeadingAt(mx, my) {
				return true
			}
		}
	}

	// A middle-button gesture that already emitted Enter owns its remaining
	// motion/release events and must not fall through to panels or scrollbars.
	if pf.middleMouseDown && e.WheelDirection == 0 {
		if trace {
			vtui.DebugLog("MENUCLICK: taken by a middle-button gesture")
		}
		pf.processMiddleMouseGesture(e)
		return true
	}

	// Keep every mouse gesture routed to the panel where its initial press
	// occurred. MouseMoved is checked first because some backends report moves
	// with ButtonState=0; releases are the non-move event with no held button
	// (or KeyDown=false on tty/X11 backends).
	if pf.PanelMouseCapture != nil {
		if trace {
			vtui.DebugLog("MENUCLICK: taken by the panel mouse capture %T", pf.PanelMouseCapture)
		}
		captured := pf.PanelMouseCapture
		captured.ProcessMouse(e)
		isMove := e.MouseEventFlags&vtinput.MouseMoved != 0
		isRelease := !isMove && (e.ButtonState == 0 || !e.KeyDown)
		if isRelease {
			pf.PanelMouseCapture = nil
		}
		return true
	}

	if pf.SearchFirstMode() && e.WheelDirection == 0 && e.ButtonState != 0 && e.KeyDown && pf.CmdLine.IsVisible() {
		x1, y1, x2, y2 := pf.CmdLine.GetPosition()
		if mx >= x1 && mx <= x2 && my >= y1 && my <= y2 {
			if trace {
				vtui.DebugLog("MENUCLICK: taken by the search-first command line")
			}
			pf.SetCommandLineFocus(true)
			pf.CmdLine.ProcessMouse(e)
			return true
		}
	}

	if pf.playerHideClick(e, mx, my) || pf.openMenuBarFromClick(e, my) {
		return true
	}

	// Alt panels (Ctrl+L info / Ctrl+Q quick view / …) share the
	// same screen slot as the file panel underneath — the file
	// panel is not drawn, but it still exists logically at the
	// same coordinates. Swallow any button event landing on an
	// alt panel so a double-click or the global middle-click →
	// Enter branch below can't launch a file the user can't see.
	// Wheel events fall through to the wheel branch and its
	// normal alt-panel-first routing.
	if pf.ShowPanels && e.WheelDirection == 0 && e.ButtonState != 0 {
		if i := pf.hitAltPanel(mx, my); i >= 0 {
			// Click on an alt panel activates its side, same as
			// a click on a file panel does.
			if pf.ActiveIdx != i {
				pf.ActiveIdx = i
				pf.LastKey = 0
				vtui.FrameManager.Redraw()
			}
			if pf.SearchFirstMode() {
				pf.SetCommandLineFocus(false)
			}
			// The release of the button has no button held and would not
			// come back here, so the gesture is captured as on a file
			// panel: a drag of the tree's scroll bar never ended, and every
			// later click scrolled the tree by its distance from the middle
			// (mitek1977-coder, f4#1602).
			if e.KeyDown && e.MouseEventFlags&vtinput.MouseMoved == 0 {
				pf.PanelMouseCapture = pf.AltPanels[i]
			}
			// Give the alt panel a chance to handle it (future
			// row-picking, etc.); return true either way — the
			// event does not fall through.
			pf.AltPanels[i].ProcessMouse(e)
			return true
		}
	}

	// Global middle-click (wheel click) intercept for PanelsFrame. Only the
	// initial down emits Enter; held-button MouseMoved events are consumed by
	// the gesture state above.
	if handled, trigger := pf.processMiddleMouseGesture(e); handled {
		if trigger {
			pf.ProcessKey(middleClickKey(e))
		}
		return true
	}

	// Wheel events scroll the hovered panel if panels are visible.
	// When a panel slot is covered by an alt panel (e.g. Ctrl+Q quick-view),
	// we hand the wheel to it. This matches modern GUI and far2l behavior.
	if e.WheelDirection != 0 {
		targetIdx := pf.ActiveIdx

		// 1. If the active slot has an active alt panel, scroll it
		if pf.ShowPanels && pf.AltPanels[targetIdx] != nil {
			if pf.AltPanels[targetIdx].ProcessMouse(e) {
				return true
			}
		}

		// 2. Otherwise, scroll the active regular panel
		if pf.ShowPanels && pf.Panels[targetIdx] != nil {
			if pf.Panels[targetIdx].ProcessMouse(e) {
				return true
			}
		}

		vk := vtinput.VK_DOWN
		if e.WheelDirection > 0 {
			vk = vtinput.VK_UP
		}
		return pf.Active().ProcessKey(&vtinput.InputEvent{
			Type:            vtinput.KeyEventType,
			KeyDown:         true,
			VirtualKeyCode:  uint16(vk),
			ControlKeyState: e.ControlKeyState,
		})
	}

	for i, p := range pf.Panels {
		if p == nil {
			continue
		}
		if pf.Wide && i != pf.WidePanel {
			continue
		}
		if !pf.Wide && i == 0 && !pf.ShowLeftPanel {
			continue
		}
		if !pf.Wide && i == 1 && !pf.ShowRightPanel {
			continue
		}
		x1, y1, x2, y2 := p.GetPosition()
		if mx >= x1 && mx <= x2 && my >= y1 && my <= y2 {
			isInitialPress := e.ButtonState != 0 && e.KeyDown && e.MouseEventFlags&vtinput.MouseMoved == 0
			// Context menus target the clicked side without activating it or
			// moving its cursor.
			if isInitialPress && e.ButtonState&vtinput.RightmostButtonPressed != 0 {
				if fsp, ok := p.(*FileSystemPanel); ok {
					if fsp.pathTitleHitTest(mx, my) {
						pf.ShowDriveMenu(i)
						return true
					}
					if _, header := fsp.headerSortModeAt(mx, my); header {
						SortMenuForPanel(pf, fsp)
						return true
					}
				}
			}
			if pf.ActiveIdx != i && e.ButtonState != 0 {
				pf.ActiveIdx = i
				pf.LastKey = 0
				vtui.FrameManager.Redraw()
			}
			if pf.SearchFirstMode() && e.ButtonState != 0 {
				pf.SetCommandLineFocus(false)
			}
			if isInitialPress {
				pf.PanelMouseCapture = p
			}

			handled := p.ProcessMouse(e)
			if handled && e.KeyDown {
				scrollBarHandled := false
				if fsp, ok := p.(*FileSystemPanel); ok {
					scrollBarHandled = fsp.scrollMouseActive || fsp.headerMouseActive
				}
				isLeftDoubleClick := (e.MouseEventFlags&vtinput.DoubleClick) != 0 && (e.ButtonState&vtinput.FromLeft1stButtonPressed) != 0
				isMiddleClick := (e.ButtonState & vtinput.FromLeft2ndButtonPressed) != 0

				if !scrollBarHandled && (isLeftDoubleClick || isMiddleClick) {
					pf.ProcessKey(&vtinput.InputEvent{Type: vtinput.KeyEventType, KeyDown: true, VirtualKeyCode: vtinput.VK_RETURN})
				}
			}
			return handled || e.ButtonState != 0
		}
	}

	return false
}

func (pf *PanelsFrame) GetActivePanel() *FileSystemPanel {
	if fsp, ok := pf.Active().(*FileSystemPanel); ok {
		return fsp
	}
	return nil
}

func (pf *PanelsFrame) GetInactivePanel() *FileSystemPanel {
	if fsp, ok := pf.Passive().(*FileSystemPanel); ok {
		return fsp
	}
	return nil
}

// autoplayPlayerForPanel follows a file-panel cursor in the player opened
// for that panel. The player is an alternate view in the opposite slot, so
// normal Up/Down navigation still belongs to the file panel underneath it.
func (pf *PanelsFrame) autoplayPlayerForPanel(fsp *FileSystemPanel, e *vtinput.InputEvent) {
	if fsp == nil || e == nil || !e.KeyDown || e.ControlKeyState != 0 {
		return
	}
	switch e.VirtualKeyCode {
	case vtinput.VK_UP, vtinput.VK_DOWN, vtinput.VK_LEFT, vtinput.VK_RIGHT:
	default:
		return
	}
	osv, ok := fsp.Vfs.(*vfs.OSVFS)
	if !ok {
		return
	}
	names, pos := fsp.AudioSiblings()
	if pos < 0 {
		return
	}
	dir := fsp.Vfs.GetPath()
	files := make([]string, 0, len(names))
	for _, name := range names {
		path := filepath.Join(dir, name)
		if abs, err := osv.Abs(path); err == nil {
			path = abs
		}
		files = append(files, path)
	}
	for _, alt := range pf.AltPanels {
		player, ok := alt.(*PlayerPanel)
		if !ok || player.Source() != fsp {
			continue
		}
		if player.AutoPlayFile(files, pos) && vtui.FrameManager != nil {
			vtui.FrameManager.Redraw()
		}
	}
}

// cancelFastFind closes the transient search UI whenever control leaves the
// file panels. It is intentionally frame-wide: only one panel should own Fast
// Find, but clearing both slots prevents a stale inactive search from coming
// back after Tab, a panel swap, or an overlay closes.
func (pf *PanelsFrame) CancelFastFind() bool {
	return pf.cancelFastFind(false)
}

// CancelQuickSearchOnFocusLost closes the cursor-moving quick search when the
// application loses focus -- Alt+Tab or a mouse click into another window --
// but leaves an open autofilter window alone. Unlike the quick search, the
// filter is a window the user opened on purpose, so only a repeat lone Alt or
// Esc is allowed to close it (f4 #1131); a focus change is neither.
func (pf *PanelsFrame) CancelQuickSearchOnFocusLost() bool {
	return pf.cancelFastFind(true)
}

func (pf *PanelsFrame) cancelFastFind(keepAutoFilter bool) bool {
	cancelled := false
	for _, panel := range pf.Panels {
		fsp, ok := panel.(*FileSystemPanel)
		if !ok || !fsp.FastFindMode {
			continue
		}
		if keepAutoFilter && fsp.AutoFilterActive() {
			continue
		}
		fsp.ExitFastFind()
		cancelled = true
	}
	return cancelled
}

func (pf *PanelsFrame) GetPaths() (string, string) {
	l, r := "", ""
	if fsp, ok := pf.Panels[0].(*FileSystemPanel); ok {
		l = fsp.PersistentPath()
	}
	if fsp, ok := pf.Panels[1].(*FileSystemPanel); ok {
		r = fsp.PersistentPath()
	}
	return l, r
}

// QuitConfirmationOpen reports whether the exit confirmation dialog is already
// on the active screen stack. A held Ctrl+W keeps auto-repeating while that
// dialog is up and the repeats are already queued in the event channel: each
// one re-emits CmQuit, and without this check every repeat used to push
// another copy of the dialog, so the user had to press Cancel once per queued
// event.
func QuitConfirmationOpen() bool {
	fm := vtui.FrameManager
	if fm == nil {
		return false
	}
	title := i18n.Msg("Quit.Title")
	if top := fm.GetTopFrame(); top != nil && !top.IsDone() && top.GetTitle() == title {
		return true
	}
	if fm.ActiveIdx < 0 || fm.ActiveIdx >= len(fm.Screens) || fm.Screens[fm.ActiveIdx] == nil {
		return false
	}
	for _, f := range fm.Screens[fm.ActiveIdx].Frames {
		if f != nil && !f.IsDone() && f.GetTitle() == title {
			return true
		}
	}
	return false
}

// QuitNow ends the session the way a confirmed exit does -- operations
// cancelled, the workspace saved, the shell stopped -- without asking.
func (pf *PanelsFrame) QuitNow() {
	CancelOperationsForShutdown()
	SaveSession()
	if pty := pf.takeLocalPTY(); pty != nil {
		_ = pty.Close()
	}
	ShutdownProcessEnvironmentRuntime()
	vtui.FrameManager.Shutdown()
}

// HandleCommand intercepts global commands (like CmQuit or appcmd.CmCopy)
// sent by menus or other views.
func (pf *PanelsFrame) HandleCommand(cmd int, args any) bool {
	switch cmd {
	case vtui.CmQuit:
		// The confirmation is already up: consume the repeat instead of
		// stacking a duplicate dialog for every queued Ctrl+W event.
		if QuitConfirmationOpen() {
			return true
		}
		active := 0
		if fileops.GlobalQueueManager != nil {
			active = fileops.GlobalQueueManager.ActiveTasksCount()
		}
		if config.App.ConfirmExit || active > 0 {
			msg := i18n.Msg("Quit.Confirm")
			if active > 0 {
				msg = fmt.Sprintf("There are %d active background operations!\nIf you exit, they will be aborted.\n\n%s", active, msg)
			}
			dlg := vtui.ShowMessage(i18n.Msg("Quit.Title"), msg, []string{i18n.Msg("Quit.Btn"), i18n.Msg("vtui.Cancel")})
			// When background operations would be aborted the exit is
			// genuinely destructive — flip to the WarnDialog palette.
			// Plain "confirm on exit" stays on the neutral palette.
			if active > 0 {
				dlg.IsWarning = true
			}
			dlg.OnResult = func(code int) {
				if code == 0 {
					pf.QuitNow()
				}
			}
		} else {
			pf.QuitNow()
		}
		return true

	case vtui.CmHelp:
		pf.ShowHelp()
		return true

	case appcmd.CmNew:
		return AppCommand(pf, cmd, args)

	case appcmd.CmView:
		return AppCommand(pf, cmd, args)

	case appcmd.CmEdit:
		return AppCommand(pf, cmd, args)

	case appcmd.CmCopy, appcmd.CmMove:
		return AppCommand(pf, cmd, args)

	case appcmd.CmRename:
		return AppCommand(pf, cmd, args)

	case appcmd.CmMkDir:
		return AppCommand(pf, cmd, args)

	case appcmd.CmDelete:
		return AppCommand(pf, cmd, args)
	case appcmd.CmFindFile:
		return AppCommand(pf, cmd, args)
	case appcmd.CmWorkspaceNew:
		return AppCommand(pf, cmd, args)
	case appcmd.CmWorkspaceClose:
		return WorkspaceClose()

	case appcmd.CmWorkspaceNewTerminal:
		// The side menus' "Terminal in New Workspace" item carried this
		// command with no case to receive it (f4#128): the hotkey worked
		// because it calls the action directly, but selecting the menu item
		// did nothing. Route it the same way CmNew/CmView/... above do.
		return AppCommand(pf, cmd, args)
	case appcmd.CmSwitchToViewer:
		if ev, ok := args.(*editor.EditorView); ok {
			doSwitch := func() {
				path := ev.FilePath
				v := ev.Vfs
				ev.Close()
				OpenViewer(pf, v, path)
			}
			if ev.Modified {
				msg := "The file has been modified.\nDo you want to save it before switching?"
				dlg := vtui.ShowMessage(" Confirm ", msg, []string{"&Save", "&Don't Save", "Cancel"})
				dlg.OnResult = func(code int) {
					switch code {
					case 0:
						ev.SaveToFile(doSwitch)
					case 1:
						doSwitch()
					}
				}
			} else {
				doSwitch()
			}
			return true
		}
		return false
	case appcmd.CmSwitchToEditor:
		if vv, ok := args.(*viewer.ViewerView); ok {
			path := vv.Path
			v := vv.VFS
			vv.Close()
			OpenEditor(pf, v, path)
			return true
		}
		return false
	case appcmd.CmBookmarks:
		ShowBookmarksDialog(pf)
		return true
	case appcmd.CmPanelSettings, appcmd.CmEditorSettings, appcmd.CmColorerSettings,
		appcmd.CmAppearanceSettings, appcmd.CmConfirmationsSettings, appcmd.CmHotkeyConfig,
		appcmd.CmLanguage, appcmd.CmHelpLanguage, appcmd.CmUpdateSettings, appcmd.CmProxySettings,
		appcmd.CmPlugins, appcmd.CmPlugRing:
		return AppCommand(pf, cmd, args)
	case appcmd.CmLeftDriveMenu:
		pf.ShowDriveMenu(0)
		return true
	case appcmd.CmRightDriveMenu:
		pf.ShowDriveMenu(1)
		return true
	case vtui.CmResize: // Used as a hack for 'fork' command from FrameManager
		if s, ok := args.(string); ok && s == "fork" {
			vtui.FrameManager.AddScreen(pf.forkPanelsClone())
			return true
		}

	case appcmd.CmLeftBrief:
		pf.SetPanelViewMode(0, ViewModeBrief)
		return true
	case appcmd.CmLeftMedium:
		pf.SetPanelViewMode(0, ViewModeMedium)
		return true
	case appcmd.CmLeftDetailed:
		pf.SetPanelViewMode(0, ViewModeDetailed)
		return true
	case appcmd.CmLeftWide:
		pf.SetPanelViewMode(0, ViewModeWide)
		return true
	case appcmd.CmRightBrief:
		pf.SetPanelViewMode(1, ViewModeBrief)
		return true
	case appcmd.CmRightMedium:
		pf.SetPanelViewMode(1, ViewModeMedium)
		return true
	case appcmd.CmRightDetailed:
		pf.SetPanelViewMode(1, ViewModeDetailed)
		return true
	case appcmd.CmRightWide:
		pf.SetPanelViewMode(1, ViewModeWide)
		return true
	case appcmd.CmLeftViewMode5, appcmd.CmLeftViewMode6, appcmd.CmLeftViewMode7,
		appcmd.CmLeftViewMode8, appcmd.CmLeftViewMode9, appcmd.CmLeftViewMode0:
		for i, c := range leftViewModeCommands {
			if c == cmd {
				pf.SetPanelViewMode(0, extraViewModes[i])
			}
		}
		return true
	case appcmd.CmRightViewMode5, appcmd.CmRightViewMode6, appcmd.CmRightViewMode7,
		appcmd.CmRightViewMode8, appcmd.CmRightViewMode9, appcmd.CmRightViewMode0:
		for i, c := range rightViewModeCommands {
			if c == cmd {
				pf.SetPanelViewMode(1, extraViewModes[i])
			}
		}
		return true
	case appcmd.CmLeftAIContext:
		if aiCmd, ok := pf.Panels[0].(interface{ AiSetViewMode(string, bool) }); ok {
			aiCmd.AiSetViewMode("ai://ctx", false)
		}
		return true
	case appcmd.CmLeftAIChat:
		if aiCmd, ok := pf.Panels[0].(interface{ AiSetViewMode(string, bool) }); ok {
			aiCmd.AiSetViewMode("ai://chat", true)
		}
		return true
	case appcmd.CmLeftAIOut:
		if aiCmd, ok := pf.Panels[0].(interface{ AiSetViewMode(string, bool) }); ok {
			aiCmd.AiSetViewMode("ai://out", false)
		}
		return true
	case appcmd.CmLeftAIMem:
		if aiCmd, ok := pf.Panels[0].(interface{ AiSetViewMode(string, bool) }); ok {
			aiCmd.AiSetViewMode("ai://mem", false)
		}
		return true
	case appcmd.CmRightAIContext:
		if aiCmd, ok := pf.Panels[1].(interface{ AiSetViewMode(string, bool) }); ok {
			aiCmd.AiSetViewMode("ai://ctx", false)
		}
		return true
	case appcmd.CmRightAIChat:
		if aiCmd, ok := pf.Panels[1].(interface{ AiSetViewMode(string, bool) }); ok {
			aiCmd.AiSetViewMode("ai://chat", true)
		}
		return true
	case appcmd.CmRightAIOut:
		if aiCmd, ok := pf.Panels[1].(interface{ AiSetViewMode(string, bool) }); ok {
			aiCmd.AiSetViewMode("ai://out", false)
		}
		return true
	case appcmd.CmRightAIMem:
		if aiCmd, ok := pf.Panels[1].(interface{ AiSetViewMode(string, bool) }); ok {
			aiCmd.AiSetViewMode("ai://mem", false)
		}
		return true

	case appcmd.CmLeftGroupMenu, appcmd.CmRightGroupMenu:
		index := 0
		if cmd == appcmd.CmRightGroupMenu {
			index = 1
		}
		if fsp, ok := pf.Panels[index].(*FileSystemPanel); ok {
			fsp.ShowGroupMenu()
		}
		return true
	case appcmd.CmLeftSortName:
		if fsp, ok := pf.Panels[0].(*FileSystemPanel); ok {
			fsp.SetSortMode(SortName)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmLeftSortExt:
		if fsp, ok := pf.Panels[0].(*FileSystemPanel); ok {
			fsp.SetSortMode(SortExt)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmLeftSortTime:
		if fsp, ok := pf.Panels[0].(*FileSystemPanel); ok {
			fsp.SetSortMode(SortTime)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmLeftSortSize:
		if fsp, ok := pf.Panels[0].(*FileSystemPanel); ok {
			fsp.SetSortMode(SortSize)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmLeftSortUnsorted:
		if fsp, ok := pf.Panels[0].(*FileSystemPanel); ok {
			fsp.SetSortMode(SortUnsorted)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmRightSortName:
		if fsp, ok := pf.Panels[1].(*FileSystemPanel); ok {
			fsp.SetSortMode(SortName)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmRightSortExt:
		if fsp, ok := pf.Panels[1].(*FileSystemPanel); ok {
			fsp.SetSortMode(SortExt)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmRightSortTime:
		if fsp, ok := pf.Panels[1].(*FileSystemPanel); ok {
			fsp.SetSortMode(SortTime)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmRightSortSize:
		if fsp, ok := pf.Panels[1].(*FileSystemPanel); ok {
			fsp.SetSortMode(SortSize)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmRightSortUnsorted:
		if fsp, ok := pf.Panels[1].(*FileSystemPanel); ok {
			fsp.SetSortMode(SortUnsorted)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmLeftSortGroups:
		if fsp, ok := pf.Panels[0].(*FileSystemPanel); ok {
			fsp.ToggleSortGroups()
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmRightSortGroups:
		if fsp, ok := pf.Panels[1].(*FileSystemPanel); ok {
			fsp.ToggleSortGroups()
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmLeftSortSelectedFirst:
		if fsp, ok := pf.Panels[0].(*FileSystemPanel); ok {
			fsp.ToggleSortSelectedFirst()
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmRightSortSelectedFirst:
		if fsp, ok := pf.Panels[1].(*FileSystemPanel); ok {
			fsp.ToggleSortSelectedFirst()
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmSwapPanels:
		pf.Panels[0], pf.Panels[1] = pf.Panels[1], pf.Panels[0]
		pf.swapPluginPanels()
		pf.ActiveIdx = 1 - pf.ActiveIdx
		if pf.Wide {
			pf.WidePanel = 1 - pf.WidePanel
		}
		pf.swapPanelSizes()
		pf.ResizeConsole(pf.LastW, pf.LastH)
		return true
	case appcmd.CmSortName:
		if fsp := pf.GetActivePanel(); fsp != nil {
			fsp.SetSortMode(SortName)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmSortExt:
		if fsp := pf.GetActivePanel(); fsp != nil {
			fsp.SetSortMode(SortExt)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmSortTime:
		if fsp := pf.GetActivePanel(); fsp != nil {
			fsp.SetSortMode(SortTime)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmSortSize:
		if fsp := pf.GetActivePanel(); fsp != nil {
			fsp.SetSortMode(SortSize)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmSortUnsorted:
		if fsp := pf.GetActivePanel(); fsp != nil {
			fsp.SetSortMode(SortUnsorted)
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmSortGroups:
		if fsp := pf.GetActivePanel(); fsp != nil {
			fsp.ToggleSortGroups()
		}
		pf.UpdateMenuCheckmarks()
		return true
	case appcmd.CmSortSelectedFirst:
		if fsp := pf.GetActivePanel(); fsp != nil {
			fsp.ToggleSortSelectedFirst()
		}
		pf.UpdateMenuCheckmarks()
		return true
	}
	return false
}

func (pf *PanelsFrame) GetKeyLabels() *vtui.KeySet {
	// The panels frame can remain the key-bar provider while a modal frame
	// (notably Help) is on top of it.  CurrentArea() describes that top frame,
	// so using it here made the same F2/F10 bindings fall back to the generic
	// KeyBar.F2/KeyBar.F10 captions as soon as Help opened (#1218).  Resolve
	// the area from the frame that owns these labels instead.
	area := "Shell"
	if !pf.ShowPanels {
		area = "Terminal"
	}

	f2 := i18n.Msg("KeyBar.F2")
	f7 := i18n.Msg("KeyBar.F7")
	overrideF2 := false
	if pf.ShowPanels && pf.ActiveIdx >= 0 && pf.ActiveIdx < len(pf.AltPanels) {
		if q, ok := pf.AltPanels[pf.ActiveIdx].(*QuickViewPanel); ok && q != nil && q.IsFocused() {
			nextCP := vfs.DisplayCodepageName(vfs.GetNextFastSwitchCodepage(q.cacheCodepage))
			return &vtui.KeySet{
				Normal: vtui.KeyBarLabels{
					i18n.Msg("KeyBar.ViewerF1"),
					func() string {
						if q.Wrap {
							return i18n.Msg("KeyBar.ViewerF2")
						}
						return i18n.Msg("KeyBar.F2Wrap")
					}(),
					i18n.Msg("KeyBar.ViewerF3"), i18n.Msg("KeyBar.ViewerF4"),
					"", "", i18n.Msg("KeyBar.ViewerF7"), nextCP, "", i18n.Msg("KeyBar.ViewerF10"),
				},
				Shift: vtui.KeyBarLabels{"", "", "", "", "", "", i18n.Msg("KeyBar.ViewerF7"), i18n.Msg("Codepage.Title"), "", "", "", ""},
			}
		}
	}
	if pf.FocusedPlayer() != nil {
		// The file keys do nothing in the player; F7 and F8 make and remove
		// playlist folders and items (#2185).
		return &vtui.KeySet{Normal: vtui.KeyBarLabels{
			i18n.Msg("KeyBar.F1"), "", "", "", "", "", i18n.Msg("KeyBar.Player.F7"), i18n.Msg("KeyBar.Player.F8"),
			i18n.Msg("KeyBar.F9"), i18n.Msg("KeyBar.F10"), i18n.Msg("KeyBar.F11"), i18n.Msg("KeyBar.F12"),
		}}
	}
	if pf.ShowPanels && pf.ActiveIdx >= 0 && pf.ActiveIdx < len(pf.AltPanels) {
		if fsp := pf.GetActivePanel(); fsp != nil {
			if _, ok := fsp.Vfs.(*TempPanelVFS); ok {
				f7 = i18n.Msg("TempPanel.Remove")
			}
		}
		if a := pf.AltPanels[pf.ActiveIdx]; a != nil && a.IsFocused() && a.Kind() == "quick_view" {
			if q, ok := a.(*QuickViewPanel); ok {
				if q.Wrap {
					f2 = i18n.Msg("KeyBar.F2Unwrap")
				} else {
					f2 = i18n.Msg("KeyBar.F2Wrap")
				}
				overrideF2 = true
			}
		}
	}

	fallbacks := &vtui.KeySet{
		Normal: vtui.KeyBarLabels{
			i18n.Msg("KeyBar.F1"), f2, i18n.Msg("KeyBar.F3"), i18n.Msg("KeyBar.F4"),
			i18n.Msg("KeyBar.F5"), i18n.Msg("KeyBar.F6"), f7, i18n.Msg("KeyBar.F8"),
			i18n.Msg("KeyBar.F9"), i18n.Msg("KeyBar.F10"), i18n.Msg("KeyBar.F11"), i18n.Msg("KeyBar.F12"),
		},
		// Shift+F1..F3 belong to the built-in archive plugin, which registers
		// them as global hotkeys rather than HotkeyManager bindings, so nothing
		// would name them below. far2l labels all three in the Shift row too.
		Shift: vtui.KeyBarLabels{
			i18n.Msg("KeyBar.ShiftF1"), i18n.Msg("KeyBar.ShiftF2"), i18n.Msg("KeyBar.ShiftF3"),
			"", "", i18n.Msg("KeyBar.ShiftF6"), "", "", i18n.Msg("KeyBar.ShiftF9"), "", "", "",
		},
		Alt: vtui.KeyBarLabels{
			i18n.Msg("KeyBar.AltF1"), i18n.Msg("KeyBar.AltF2"), i18n.Msg("KeyBar.AltF3"), "",
			"", "", i18n.Msg("KeyBar.AltF7"), i18n.Msg("KeyBar.AltF8"), "", "", "", i18n.Msg("KeyBar.AltF12"),
		},
		Ctrl: vtui.KeyBarLabels{
			i18n.Msg("KeyBar.CtrlF1"), i18n.Msg("KeyBar.CtrlF2"), i18n.Msg("KeyBar.CtrlF3"), i18n.Msg("KeyBar.CtrlF4"), i18n.Msg("KeyBar.CtrlF5"), i18n.Msg("KeyBar.CtrlF6"), i18n.Msg("KeyBar.CtrlF7"), "", "", "", i18n.Msg("KeyBar.CtrlF11"), i18n.Msg("KeyBar.CtrlF12"),
		},
	}
	if pf.PanelsLocked() {
		// A terminal-only workspace (Ctrl+Shift+O) has no panels to copy,
		// move or delete in: the key bar said 5Copy, 7MkDir, 8Delete and
		// 10Quit there although those keys do nothing (montoner0, #128).
		// Only what still works is named -- help, the window list and the
		// menu, plus the Terminal bindings that resolve below (F3/F4, the
		// terminal log).
		fallbacks = &vtui.KeySet{Normal: vtui.KeyBarLabels{
			i18n.Msg("KeyBar.F1"), "", "", "", "", "", "", "", i18n.Msg("KeyBar.F9"), "", "", i18n.Msg("KeyBar.F12"),
		}}
	}
	if inst := pf.focusedPluginPanel(); inst != nil {
		return pf.pluginPanelKeyLabels(inst, fallbacks)
	}
	res := keymap.KeyBarLabelsForArea(area, fallbacks)
	if overrideF2 {
		res.Normal[1] = f2
	}
	return res
}

func (pf *PanelsFrame) GetType() vtui.FrameType { return vtui.TypeUser + 1 }

func (pf *PanelsFrame) SetExitCode(code int) { pf.Done = true; pf.ExitCode = code }
func (pf *PanelsFrame) ShowDummyOpDialog() {
	msg := i18n.Msg("Op.DummyText")
	lines := vtui.WrapText(msg, 50-4)

	dlg := vtui.NewCenteredDialog(50, 11+len(lines)-1, i18n.Msg("Op.DummyTitle"))
	vbox := vtui.NewVBoxLayout(dlg.X1+2, dlg.Y1+2, 50-4, (11+len(lines)-1)-4)

	for _, l := range lines {
		t := vtui.NewText(0, 0, l, vtui.Palette[vtui.ColDialogText])
		dlg.AddItem(t)
		vbox.Add(t, vtui.Margins{}, vtui.AlignLeft)
	}

	modes := []string{i18n.Msg("Op.DummyQueue"), i18n.Msg("Op.DummyBackground"), i18n.Msg("Op.DummyForeground")}
	comboMode := vtui.NewComboBox(0, 0, 32, modes)
	comboMode.DropdownOnly = true
	comboMode.Menu.SetSelectPos(0)
	comboMode.Edit.SetText(comboMode.Menu.Items[0].Text)

	btnStart := vtui.NewButton(0, 0, i18n.Msg("Op.BtnStart"))
	btnCancel := vtui.NewButton(0, 0, i18n.Msg("vtui.Cancel"))
	dlg.AddItem(btnStart)
	dlg.AddItem(btnCancel)
	dlg.AddItem(comboMode)

	hbox := vtui.NewHBoxLayout(0, 0, 50-4, 1)
	hbox.HorizontalAlign = vtui.AlignCenter
	hbox.Spacing = 2
	hbox.Add(btnStart, vtui.Margins{}, vtui.AlignTop)
	hbox.Add(btnCancel, vtui.Margins{}, vtui.AlignTop)

	// Keep the action row above the operation-mode selector. ComboBox.Open()
	// places its popup below the field, so it cannot cover these buttons.
	vbox.Add(hbox, vtui.Margins{Top: 1}, vtui.AlignFill)
	vbox.Add(comboMode, vtui.Margins{Top: 1}, vtui.AlignCenter)
	vbox.Apply()

	// Set default focus to Start button
	dlg.SetFocusedItem(btnStart)

	btnCancel.OnClick = func() { dlg.Close() }
	btnStart.OnClick = func() {
		mode := comboMode.Menu.SelectPos
		dlg.Close()
		go pf.ExecuteDummyOp(mode)
	}

	vtui.FrameManager.Push(dlg)
}

// RunProgressTask encapsulates the boilerplate for creating a progress dialog,
// running a background task with cancellation, and optionally forking the workspace.
func (pf *PanelsFrame) RunProgressTask(title, startMsg string, forked bool, worker func(ctx context.Context, update func(msg string, percent int)) error, onComplete func(err error)) {
	pf.RunProgressTaskAfter(0, title, startMsg, forked, worker, onComplete)
}

// runProgressTaskAfter starts the worker immediately but postpones showing its
// dialog. A task that completes before delay never creates a visible screen,
// avoiding a one-frame flash for fast remote operations.
// progressBlockedByModal reports whether a modal frame currently owns the
// active screen, so a progress screen must not be placed over it.
func progressBlockedByModal(frames interface{ GetTopFrame() vtui.Frame }) bool {
	top := frames.GetTopFrame()
	if top == nil || !top.IsModal() {
		return false
	}
	// A modal that never waits on the worker (the Settings Center starting
	// an update from its "Check now") lets the progress screen appear over
	// it; otherwise the download would run unseen until that modal closed.
	if host, ok := top.(progressOverlayHost); ok && host.AllowsProgressOverlay() {
		return false
	}
	return true
}

// progressOverlayHost is implemented by a modal frame that can safely sit
// behind a progress screen.
type progressOverlayHost interface{ AllowsProgressOverlay() bool }

// lazyProgressBar is a progress bar that draws nothing until shown is set.
// ScreenObject.Show makes an object visible again on every draw, so hiding it
// with SetVisible does not last (f4#1411, reported again on fb112e4: the bar
// was still there under "Requesting sudo access..."); the draw calls are
// what has to be skipped.
type lazyProgressBar struct {
	*vtui.ProgressBar
	shown bool
}

func (b *lazyProgressBar) Show(scr *vtui.ScreenBuf) {
	if b.shown {
		b.ProgressBar.Show(scr)
	}
}

func (b *lazyProgressBar) DisplayObject(scr *vtui.ScreenBuf) {
	if b.shown {
		b.ProgressBar.DisplayObject(scr)
	}
}

func (pf *PanelsFrame) RunProgressTaskAfter(delay time.Duration, title, startMsg string, forked bool, worker func(ctx context.Context, update func(msg string, percent int)) error, onComplete func(err error)) {
	dlg := vtui.NewCenteredDialog(50, 12, title)
	dlg.AttentionSuppressed = true

	lbl := vtui.NewText(0, 0, startMsg, vtui.Palette[vtui.ColDialogText])
	dlg.AddItem(lbl)

	pb := &lazyProgressBar{ProgressBar: vtui.NewProgressBar(0, 0, 46)}
	// The bar stays hidden until the worker reports a real percentage: a task
	// that only shows a status line (Opening..., Requesting sudo access...)
	// has nothing for it to indicate, and an empty bar reads as stuck (f4#1411).
	dlg.AddItem(pb)

	lblHint := vtui.NewText(0, 0, i18n.Msg("Op.SwitchHint"), vtui.Palette[vtui.ColDialogText])
	dlg.AddItem(lblHint)

	btnCancel := vtui.NewButton(0, 0, i18n.Msg("vtui.Cancel"))
	dlg.AddItem(btnCancel)

	vbox := vtui.NewVBoxLayout(dlg.X1+2, dlg.Y1+2, 50-4, 10-4)
	vbox.Add(lbl, vtui.Margins{}, vtui.AlignCenter)
	vbox.Add(pb, vtui.Margins{Top: 1}, vtui.AlignFill)
	vbox.Add(lblHint, vtui.Margins{Top: 1}, vtui.AlignCenter)
	vbox.Add(btnCancel, vtui.Margins{Top: 1}, vtui.AlignCenter)
	vbox.Apply()

	var taskCtxMu sync.Mutex // protects taskCtx and cancelPending
	var taskCtx *vtui.TaskContext
	cancelPending := false
	btnCancel.OnClick = func() {
		dlg.SetExitCode(1)
	}
	dlg.OnResult = func(code int) {
		taskCtxMu.Lock()
		ctx := taskCtx
		if ctx == nil {
			cancelPending = true
		}
		taskCtxMu.Unlock()
		if ctx != nil {
			ctx.Cancel()
		}
	}

	done := make(chan struct{})
	dialogShown := false // accessed only from UI tasks
	uiFrames := vtui.FrameManager
	var showDialog func()
	// waited is set once the dialog has had to wait for a modal to go. The
	// worker may be finished by the time it is let through, and a dialog shown
	// then is never closed: nothing is left to close it (#1268).
	waited := false
	showDialog = func() {
		if delay > 0 || waited {
			select {
			case <-done:
				return
			default:
			}
		}
		// A worker may ask for a modal dialog (for example, an archive
		// password) before this delayed progress screen is due to appear.
		// Do not put the progress screen on a new active screen while that
		// prompt is waiting on the old one: it would hide the prompt and leave
		// the worker blocked forever. The prompt cycle is also held by the
		// worker itself (vfs.HoldInteractivePrompt), which covers the gap
		// between a rejected answer and the next dialog, when no modal frame
		// is on screen yet. Retry after the prompt is over.
		if vfs.InteractivePromptPending() || progressBlockedByModal(uiFrames) {
			waited = true
			time.AfterFunc(50*time.Millisecond, func() {
				uiFrames.PostTask(showDialog)
			})
			return
		}
		if forked && pf != nil {
			clone := pf.Clone()
			uiFrames.AddScreen(clone)
			uiFrames.Push(dlg)
		} else {
			uiFrames.AddScreenHeadless(dlg)
		}
		dialogShown = true
	}

	var showTimer *time.Timer
	if delay > 0 {
		// Read on the goroutine that starts this work, not inside it: the
		// work outlives the call, and reading the global from it races
		// anything that reassigns vtui.FrameManager meanwhile.
		showTimer = time.AfterFunc(delay, func() {
			uiFrames.PostTask(showDialog)
		})
	} else {
		// Preserve the existing immediate-dialog contract for callers that do
		// not opt into a delay.
		uiFrames.PostTask(showDialog)
	}

	ctx := vtui.RunAsync(func(ctx *vtui.TaskContext) {
		update := func(msg string, percent int) {
			ctx.RunOnUI(func() {
				if msg != "" {
					safeMsg := runewidth.Truncate(msg, 46, "...")
					lbl.SetText(safeMsg)
				}
				if percent >= 0 {
					pb.shown = true
					pb.SetPercent(percent)
					dlg.SetProgress(percent)
				}
				vtui.FrameManager.Redraw()
			})
		}
		err := worker(vfs.WithElevationScope(ctx.Context), update)
		close(done)
		if showTimer != nil {
			showTimer.Stop()
		}
		ctx.RunOnUI(func() {
			if dialogShown {
				dlg.Close()
			}
			if onComplete != nil {
				onComplete(err)
			}
		})
	})
	taskCtxMu.Lock()
	taskCtx = ctx
	cancel := cancelPending
	taskCtxMu.Unlock()
	if cancel {
		ctx.Cancel()
	}
}
func (pf *PanelsFrame) RunAdvancedProgressTask(title string, forked bool, worker func(ctx context.Context, reporter vfs.TaskReporter) error, onComplete func(err error)) {
	dlg := fileops.NewFileOpProgressDialog(title)
	var taskCtx *vtui.TaskContext
	done := make(chan struct{})
	dialogShown := false // accessed only from UI tasks
	dlg.SetOnCancel(func() { dlg.SetExitCode(1) })
	dlg.OnResult = func(code int) {
		if taskCtx != nil {
			taskCtx.Cancel()
		}
	}

	reporter := fileops.NewDialogReporter(dlg)

	uiFrames := vtui.FrameManager
	var showDialog func()
	showDialog = func() {
		select {
		case <-done:
			return
		default:
		}
		// Keep a password or other modal prompt reachable if the worker posts
		// it before this progress screen reaches the UI queue, and stay away
		// while the worker is between two prompts of the same cycle.
		if vfs.InteractivePromptPending() || progressBlockedByModal(uiFrames) {
			time.AfterFunc(50*time.Millisecond, func() {
				uiFrames.PostTask(showDialog)
			})
			return
		}
		if forked && pf != nil {
			clone := pf.Clone()
			uiFrames.AddScreen(clone)
			uiFrames.Push(dlg)
		} else {
			uiFrames.AddScreenHeadless(dlg)
		}
		dialogShown = true
	}
	uiFrames.PostTask(showDialog)

	taskCtx = vtui.RunAsync(func(ctx *vtui.TaskContext) {
		err := worker(vfs.WithElevationScope(ctx.Context), reporter)
		close(done)
		ctx.RunOnUI(func() {
			reporter.Stop()
			if dialogShown {
				dlg.Close()
			}
			if onComplete != nil {
				onComplete(err)
			}
		})
	})
}

type progressTaskReporter struct {
	update func(msg string, percent int)
}

func (p *progressTaskReporter) UpdateScan(currentPath string, files, dirs int64) {
	p.update("Scanning...", 0)
}
func (p *progressTaskReporter) UpdateTransfer(action, filename string, currentPct int, totalText string, totalPct int, speedText string) {
	p.update(fmt.Sprintf("%s: %s", action, filename), totalPct)
}
func (p *progressTaskReporter) IsCancelled() bool { return false }

func (pf *PanelsFrame) ExecuteDummyOp(mode int) {
	desc := "Dummy 5-minute operation"
	runFunc := func(ctx context.Context, reporter fileops.TaskReporter, anchor vtui.Frame) error {
		totalSteps := 300 // 5 minutes = 300 seconds
		for i := 1; i <= totalSteps; i++ {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			time.Sleep(1 * time.Second)
			reporter.UpdateTransfer("Processing", fmt.Sprintf("File %d of %d", i, totalSteps), (i*100)/totalSteps, "Dummy", (i*100)/totalSteps, "1 item/s")
		}
		return nil
	}

	if mode == 0 {
		fileops.GlobalQueueManager.Enqueue(&fileops.QueueTask{
			Type: "Dummy",
			Desc: desc,
			Run:  runFunc,
			OnComplete: func() {
				toast.Show("Dummy operation finished successfully", 3*time.Second)
			},
		})
	} else {
		forked := (mode == 1)
		pf.RunProgressTask(" Processing... ", "Initializing...", forked, func(ctx context.Context, update func(msg string, percent int)) error {
			reporter := &progressTaskReporter{update: update}
			return runFunc(ctx, reporter, nil)
		}, func(err error) {
			if err == nil {
				top := vtui.FrameManager.GetTopFrame()
				vtui.ShowMessageOn(top, " Done ", "Dummy operation finished!", []string{"&Ok"})
			}
		})
	}
}

// toggleAltPanel drives the Ctrl+L / Ctrl+Q / (future) Ctrl+T
// keystrokes. Given a Kind and a factory, it closes the active-side
// alt if it already matches Kind, else closes the passive-side one
// if it matches, else creates a new alt on the passive side via the
// factory (fed the current active FileSystemPanel as source).
func (pf *PanelsFrame) ToggleAltPanel(kind string, factory func(src *FileSystemPanel) AltPanel) {
	if !pf.ShowPanels {
		return
	}
	opp := 1 - pf.ActiveIdx
	switch {
	case pf.AltPanels[pf.ActiveIdx] != nil && pf.AltPanels[pf.ActiveIdx].Kind() == kind:
		pf.closeAltPanelAsking(pf.ActiveIdx, nil)
	case pf.AltPanels[opp] != nil && pf.AltPanels[opp].Kind() == kind:
		pf.closeAltPanelAsking(opp, nil)
	default:
		fsp, ok := pf.Panels[pf.ActiveIdx].(*FileSystemPanel)
		if !ok {
			break
		}
		open := func() {
			pf.AltPanels[opp] = factory(fsp)
			// If the opposite side is currently hidden (Ctrl+F1/F2), un-hide
			// it — otherwise the alt panel installs into an invisible slot
			// and Ctrl+L / Ctrl+Q look like a no-op.
			if opp == 0 {
				pf.ShowLeftPanel = true
			} else {
				pf.ShowRightPanel = true
			}
		}
		if pf.AltPanels[opp] != nil {
			pf.closeAltPanelAsking(opp, open)
			return
		}
		open()
	}
	pf.ResizeConsole(pf.LastW, pf.LastH)
	vtui.FrameManager.HardRefresh()
}

// altPanelCloseAsker is an alternative panel that may ask before the user
// closes it: the player while music plays, whether to go on playing it in
// the background (#2185). AskClose calls proceed once the panel may close,
// and never when the user thinks better of it.
type altPanelCloseAsker interface {
	AskClose(proceed func())
}

// closeAltPanelAsking closes the alternative panel in slot, once it has asked
// if it asks, and does then after it.
func (pf *PanelsFrame) closeAltPanelAsking(slot int, then func()) {
	a := pf.AltPanels[slot]
	proceed := func() {
		if pf.AltPanels[slot] == a { // not closed or replaced while the question was open
			pf.closeAltPanel(slot, then)
		}
	}
	if asker, ok := a.(altPanelCloseAsker); ok {
		asker.AskClose(proceed)
		return
	}
	proceed()
}

// closeAltPanel closes the alternative panel in slot without asking, and does
// then after it.
func (pf *PanelsFrame) closeAltPanel(slot int, then func()) {
	if c, ok := pf.AltPanels[slot].(interface{ Close() }); ok {
		c.Close()
	}
	pf.AltPanels[slot] = nil
	if then != nil {
		then()
	}
	pf.ResizeConsole(pf.LastW, pf.LastH)
	vtui.FrameManager.HardRefresh()
}

func (pf *PanelsFrame) RefreshAll() {
	if pf == nil {
		return
	}
	for _, p := range pf.Panels {
		if fsp, ok := p.(*FileSystemPanel); ok {
			fsp.ReadDirectory()
		}
	}
}
func (pf *PanelsFrame) Message(title, msg string, buttons []string) int {
	resChan := make(chan int, 1)
	vtui.FrameManager.PostTask(func() {
		dlg := vtui.ShowMessageOn(pf, title, msg, buttons)
		dlg.OnResult = func(code int) { resChan <- code }
	})
	return <-resChan
}

// InputBox prompts the user. The third argument is the text the field opens
// with, not a history bucket name -- matching Host.InputBox in the SDK, where
// the same value travels as InputBoxReq.Default.
func (pf *PanelsFrame) InputBox(title, prompt, defaultText string, callback func(string)) {
	vtui.FrameManager.PostTask(func() {
		vtui.InputBoxOn(pf, title, prompt, defaultText, callback)
	})
}

type menuKeyLabelsFrame struct {
	*vtui.VMenu
	keyLabels *vtui.KeySet
	// pluginMenu marks the F11 plugins menu. The other key-labelled menus
	// are ordinary dropdown/context menus, which never take the extra outer
	// border the DialogOuterBorder setting paints, so the wrapper needs to
	// say which of the two it is (see IsPluginMenuFrame).
	pluginMenu bool
	usbEject   bool
}

func (f *menuKeyLabelsFrame) GetKeyLabels() *vtui.KeySet { return f.keyLabels }

func (f *menuKeyLabelsFrame) ProcessKey(e *vtinput.InputEvent) bool {
	if e == nil {
		return false
	}
	if f.usbEject && e.KeyDown && !e.TextInput && e.VirtualKeyCode == vtinput.VK_DELETE {
		switch keymap.EventToHotkeyString(e) {
		case "Del", "NumDel":
			return f.VMenu.ProcessKey(nativeKeyEvent("Enter"))
		}
	}
	handled := f.VMenu.ProcessKey(e)
	// VMenu compares FrameManager.GetTopFrame with its embedded menu when
	// deciding whether Esc/F10 is consumed. The wrapper is the actual frame,
	// so complete the same contract after forwarding the event.
	if e.KeyDown && f.IsDone() &&
		(e.VirtualKeyCode == vtinput.VK_ESCAPE || e.VirtualKeyCode == vtinput.VK_F10) {
		return true
	}
	return handled
}

// IsPluginMenuFrame reports whether frame is the F11 plugins menu. The menu
// itself is a vtui.VMenu under the hood and shares its GetType with every
// other menu, so menuCore flags the wrapper it pushes it as, and callers
// outside the menu construction path ask here.
func IsPluginMenuFrame(frame vtui.Frame) bool {
	f, ok := frame.(*menuKeyLabelsFrame)
	return ok && f.pluginMenu
}

func (pf *PanelsFrame) Menu(title string, items []string, callback func(int)) {
	menuItems := make([]vtui.MenuItem, 0, len(items))
	for _, item := range items {
		menuItems = append(menuItems, vtui.MenuItem{Text: item})
	}
	pf.menuItems(title, menuItems, nil, callback)
}

func (pf *PanelsFrame) ShowUSBEjectMenu(title string, items []vtui.MenuItem, selected int, callback func(int)) {
	pf.menuCore(title, i18n.Msg("USBEject.PickerHint"), items, nil, callback, nil, nil, selected)
}

func (pf *PanelsFrame) menuItems(title string, items []vtui.MenuItem, onKeyDown func(*vtui.VMenu, *vtinput.InputEvent) bool, callback func(int)) {
	pf.menuItemsWithKeyLabels(title, items, onKeyDown, callback, nil)
}

func (pf *PanelsFrame) menuItemsWithKeyLabels(title string, items []vtui.MenuItem, onKeyDown func(*vtui.VMenu, *vtinput.InputEvent) bool, callback func(int), keyLabels *vtui.KeySet) {
	pf.menuItemsWithKeyLabelsAndHint(title, "", items, onKeyDown, callback, keyLabels)
}

// menuItemsWithKeyLabelsAndHint is menuItemsWithKeyLabels with a hint drawn in
// the middle of the menu's lower border.
func (pf *PanelsFrame) menuItemsWithKeyLabelsAndHint(title, bottomHint string, items []vtui.MenuItem, onKeyDown func(*vtui.VMenu, *vtinput.InputEvent) bool, callback func(int), keyLabels *vtui.KeySet) {
	pf.menuCore(title, bottomHint, items, onKeyDown, callback, nil, keyLabels, -1)
}

// MenuCancelable is Menu that also says when the menu was closed without a
// choice: onCancel is called then (and only then), so a caller that waits for
// the answer is not left waiting for a callback that never comes.
func (pf *PanelsFrame) MenuCancelable(title string, items []string, callback func(int), onCancel func()) {
	menuItems := make([]vtui.MenuItem, 0, len(items))
	for _, item := range items {
		menuItems = append(menuItems, vtui.MenuItem{Text: item})
	}
	pf.menuCore(title, "", menuItems, nil, callback, onCancel, nil, -1)
}

// menuHeightLimit is the tallest a menu of the panels frame may be: generic
// menus stay compact on normal screens, while the plugin menu, whose rows only
// grow in number, may take the whole height of the program window (#918).
func menuHeightLimit(bottomHint string, screenH int) int {
	maxH := 15
	if bottomHint == pluginMenuBottomHint && screenH > 0 {
		maxH = screenH
	}
	if screenH > 0 && maxH > screenH {
		maxH = screenH
	}
	if maxH < 3 {
		maxH = 3
	}
	return maxH
}

func (pf *PanelsFrame) menuCore(title, bottomHint string, items []vtui.MenuItem, onKeyDown func(*vtui.VMenu, *vtinput.InputEvent) bool, callback func(int), onCancel func(), keyLabels *vtui.KeySet, usbEjectSelection int) {
	vtui.FrameManager.PostTask(func() {
		menu := vtui.NewVMenu(title)
		usbEject := usbEjectSelection >= 0
		if bottomHint != "" {
			menu.SetBottomTitle(bottomHint)
		}

		// Calculate dynamic width based on items and title. The plugin menu is
		// intentionally only one padding column wider than its longest row:
		// its rows already contain the shortcut column, and the old generous
		// padding made the F11 window much wider than the plugin names.
		padding := 8
		minPadding := 10
		if bottomHint == pluginMenuBottomHint {
			padding = 4
			minPadding = 4
		}
		maxW := runewidth.StringWidth(title) + minPadding
		if hintWidth := runewidth.StringWidth(bottomHint) + minPadding; hintWidth > maxW {
			maxW = hintWidth
		}
		for _, item := range items {
			menu.AddItem(item)
			clean, _, _ := vtui.ParseAmpersandString(item.Text)
			w := runewidth.StringWidth(clean) + runewidth.StringWidth(item.Shortcut) + padding
			if w > maxW {
				maxW = w
			}
		}

		h := len(items) + 2
		maxH := menuHeightLimit(bottomHint, vtui.FrameManager.GetScreenHeight())
		if h > maxH {
			h = maxH
		}

		// Center relative to the PanelsFrame size
		x := (pf.LastW - maxW) / 2
		y := (pf.LastH - h) / 2
		if x < 0 {
			x = 0
		}
		if y < 0 {
			y = 0
		}

		menu.SetPosition(x, y, x+maxW-1, y+h-1)
		if usbEject {
			menu.SetSelectPos(usbEjectSelection)
		}
		if onKeyDown != nil {
			menu.OnKeyDown = func(e *vtinput.InputEvent) bool {
				return onKeyDown(menu, e)
			}
		}

		chosen := false
		menu.OnAction = func(idx int) {
			chosen = true
			menu.Close()
			if callback != nil {
				callback(idx)
			}
		}
		if onCancel != nil {
			// A VMenu says nothing when it is closed without a choice (Esc, a
			// click outside), so look at it from the UI thread until it is.
			// Read here, on the UI thread: the timer runs elsewhere.
			frames := vtui.FrameManager
			var watch func()
			watch = func() {
				switch {
				case chosen:
				case menu.IsDone():
					onCancel()
				default:
					time.AfterFunc(100*time.Millisecond, func() { frames.PostTask(watch) })
				}
			}
			defer watch()
		}
		if keyLabels != nil || usbEject {
			vtui.FrameManager.PushToFrameScreen(pf, &menuKeyLabelsFrame{
				VMenu:      menu,
				keyLabels:  keyLabels,
				pluginMenu: bottomHint == pluginMenuBottomHint,
				usbEject:   usbEject,
			})
		} else {
			vtui.FrameManager.PushToFrameScreen(pf, menu)
		}
	})
}

// syncPTYDirectoryOnce brings the shell to path on v and reports whether it is
// confirmed to be there. A path already confirmed is not sent again, and a
// path whose sync was sent once and could not be confirmed (a folder that
// needs sudo, see syncPTYDirectory) is not sent again either: the shell
// refuses that cd every time, so repeating it per frame or per command only
// prints the refusal over and over (f4#1255). The caller keeps its own cd in
// the command it composes whenever this reports false.
func (pf *PanelsFrame) syncPTYDirectoryOnce(path string, v vfs.VFS) bool {
	if path == pf.LastPtyPath && fileops.SameVFSInstance(v, pf.LastPtyVFS) {
		return true
	}
	if path == pf.ptySyncTriedPath && fileops.SameVFSInstance(v, pf.ptySyncTriedVFS) {
		return false
	}
	confirmed, sent := pf.syncPTYDirectory(path, v)
	if sent && !confirmed {
		pf.ptySyncTriedPath, pf.ptySyncTriedVFS = path, v
	}
	if !confirmed {
		return false
	}
	pf.LastPtyPath = path
	pf.LastPtyVFS = v
	pf.ptySyncTriedPath, pf.ptySyncTriedVFS = "", nil
	return true
}

func (pf *PanelsFrame) syncPTYDirectory(path string, v vfs.VFS) (confirmed, sent bool) {
	isWindowsShell := terminal.WindowsShellSyntax()
	sync := false
	// uncertain is set for a local OSVFS path this same unprivileged process
	// cannot itself open (OSVFS.NeedsElevationToEnter, the same real access
	// check SetPath's own refuseNotListable makes -- not NeedsElevation,
	// which answers a different question and stays false for exactly this,
	// the common "boundary folder" case, e.g. mode 0700 owned by someone
	// else): the persistent shell is this same process's child, so a plain
	// "cd" sent below is refused right there too. Sending it anyway costs
	// nothing on the chance the directory grants search without read, but
	// the caller must not take a plain "yes" for an answer -- it cannot
	// watch the shell's own reply, so it cannot otherwise tell a real cd
	// from a refused one, and trusting a refused cd is exactly what let a
	// typed command silently run in the shell's previous (wrong) directory
	// instead of the one the panel shows (f4#1255).
	uncertain := false
	if osfs, isOS := v.(*vfs.OSVFS); isOS {
		sync = true
		uncertain = osfs.NeedsElevationToEnter(path)
	} else if vfsHasRemotePTY(v) {
		sync = true
		isWindowsShell = false
	}

	if !sync {
		return true, false
	}

	activePty := pf.GetActivePTY()
	if activePty == nil {
		return false, false
	}

	// A VFS that knows what its own term.PTY speaks composes the sync line
	// itself. FISH+ against a Windows peer takes this branch so the
	// term.PTY (cmd.exe by default) sees a "cd /d \"C:\\...\" & rem f4_sync"
	// instead of the bash-shaped one, which cmd treats as a broken
	// argument and complains about at every step.
	if integ, ok := v.(vfs.PtyShellIntegration); ok {
		if seq := integ.PtyChangeDirCommand(path); len(seq) > 0 {
			_, _ = pf.WritePTY(activePty, seq)
		}
		return true, true
	}

	if isWindowsShell && !uncertain && pf.localShellAlreadyIn(path, v, activePty) {
		return true, false
	}

	if isWindowsShell {
		_, _ = pf.WritePTY(activePty, []byte(fmt.Sprintf("cd /d \"%s\" & rem f4_sync\r", path)))
		pf.NoteLocalShellLineSent(activePty)
	} else {
		sqPath := strings.ReplaceAll(path, "'", "'\\''")
		// "&& true f4_sync" instead of "# f4_sync": stock zsh ships with
		// interactive_comments off, so a trailing comment becomes extra cd
		// arguments ("cd: too many arguments"). true ignores its arguments
		// in every POSIX-ish shell including fish.
		_, _ = pf.WritePTY(activePty, []byte(fmt.Sprintf(" cd '%s' && true f4_sync\r", sqPath)))
	}
	return !uncertain, true
}

// localShellAlreadyIn reports that the very first directory sync of a local
// shell has nothing to do: the shell starts in f4's working directory, and when
// the active panel shows that same local directory, typing "cd" only puts an
// echo, a blank line and a second prompt into a console that is still at its
// startup size, where they are the stray path at the top of the console
// (unxed/f4#1673, docs/TERMINAL_JUNK_LOG.md section 4). Later syncs are never
// skipped. Only for cmd.exe, where the stray path was seen; a POSIX shell's
// startup files may move it elsewhere, so it is always told.
func (pf *PanelsFrame) localShellAlreadyIn(path string, v vfs.VFS, pty terminal.PtyBackend) bool {
	if pf.LastPtyPath != "" || pf.LastPtyVFS != nil {
		return false
	}
	if _, local := v.(*vfs.OSVFS); !local || !pf.isLocalPTY(pty) {
		return false
	}
	pf.PtyMutex.Lock()
	start := pf.localShellStartDir
	pf.PtyMutex.Unlock()
	return samePanelDir(start, path)
}

// samePanelDir compares two local directory paths the way the host file
// system does: case-insensitively on Windows.
func samePanelDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func vfsHasRemotePTY(v vfs.VFS) bool {
	if _, ok := v.(vfs.PtyProvider); !ok {
		return false
	}
	if availability, ok := v.(vfs.PtyAvailability); ok {
		return availability.PtyAvailable()
	}
	return true
}

// A host that takes the connection but allows no shell (an SFTP-only service
// answers "This service allows sftp connections only" and closes the channel)
// used to be asked for one again by every call of getActivePTYUnsafe: the
// shell it opened ended at once, its entry was dropped, and the next call
// dialled again, on the interface thread and under PtyMutex. The panel
// lagged more with each cursor step and the console filled with the host's
// answer (unxed/f4#1766). A shell that failed to open, or ended within
// remotePtyShortLived of opening, is not asked for again before the time
// below has passed.
const (
	remotePtyShortLived         = 3 * time.Second
	remotePtyFailedBackoff      = 30 * time.Second
	remotePtyEndedAtOnceBackoff = 10 * time.Minute
)

// holdRemotePty is called with PtyMutex held.
func (pf *PanelsFrame) holdRemotePty(v vfs.VFS, wait time.Duration) {
	if pf.remotePtyRetryAt == nil {
		pf.remotePtyRetryAt = make(map[vfs.VFS]time.Time)
	}
	pf.remotePtyRetryAt[v] = time.Now().Add(wait)
}

func (pf *PanelsFrame) getActivePTYUnsafe() terminal.PtyBackend {
	if pf.RemotePtys == nil {
		pf.RemotePtys = make(map[vfs.VFS]terminal.PtyBackend)
	}

	var activeVfs vfs.VFS
	if fsp := pf.GetActivePanel(); fsp != nil {
		activeVfs = fsp.Vfs
	}

	if pp, ok := activeVfs.(vfs.PtyProvider); ok && vfsHasRemotePTY(activeVfs) {
		if pty, exists := pf.RemotePtys[activeVfs]; exists {
			return pty
		}

		if until, held := pf.remotePtyRetryAt[activeVfs]; held && time.Now().Before(until) {
			return pf.Pty
		}
		res, err := pp.OpenPty(pf.TermView.Width, pf.TermView.Height)
		if err != nil {
			pf.holdRemotePty(activeVfs, remotePtyFailedBackoff)
		}
		if err == nil {
			pty := res.(terminal.PtyBackend)
			openedAt := time.Now()
			vtui.DebugLog("Created new remote term.PTY background session for VFS")
			pf.RemotePtys[activeVfs] = pty

			// Give the VFS one chance to install shell settings before
			// anyone else writes to the term.PTY. FISH+ against a Windows
			// peer sends "prompt $E]133;D$E\$P$G" so cmd's own prompt
			// embeds an OSC 133 D marker on every command completion —
			// otherwise the panel frame never sees "command done" and
			// stays in terminal mode instead of returning to panels.
			if integ, ok := activeVfs.(vfs.PtyShellIntegration); ok {
				if init := integ.PtyInitSequence(); len(init) > 0 {
					pty.Write(init)
				}
			}

			go func() {
				buf := make([]byte, 32768) // Увеличен буфер
				for {
					n, readErr := pty.Read(buf)
					if readErr != nil {
						break
					}

					pf.PtyMutex.Lock()
					shouldProcess := (pf.getActivePTYUnsafe() == pty)
					pf.PtyMutex.Unlock()

					if shouldProcess {
						// A remote shell's line boundaries are not known
						// to survive the trip (a Windows peer runs its own
						// ConPTY), so its output is never reflowed.
						if pf.TermView != nil {
							pf.TermView.SetReflow(false)
						}
						start := time.Now()
						pf.Parser.Process(buf[:n])
						elapsed := time.Since(start)
						if elapsed > 10*time.Millisecond {
							vtui.DebugLog("PTY_PROFILE(Remote): Parsed %d bytes in %v", n, elapsed)
						}
						pf.terminalRedraw.Request()
					}
				}
				pty.Close()
				pf.PtyMutex.Lock()
				delete(pf.RemotePtys, activeVfs)
				if time.Since(openedAt) < remotePtyShortLived {
					pf.holdRemotePty(activeVfs, remotePtyEndedAtOnceBackoff)
				}
				pf.PtyMutex.Unlock()
				// The session that switched these on is gone and cannot
				// switch them off.
				pf.TermView.ResetKeyboardProtocols()
			}()
			return pty
		}
	}
	return pf.Pty
}

// activeReplyPTY names the shell that device queries should be answered
// into. Unlike getActivePTY it never opens a connection: a query arriving
// for a host we have no session with is dropped rather than made to dial
// one, and it must stay callable from the parser's read goroutines.
func (pf *PanelsFrame) activeReplyPTY() terminal.PtyBackend {
	pf.PtyMutex.Lock()
	defer pf.PtyMutex.Unlock()
	var activeVfs vfs.VFS
	if fsp := pf.GetActivePanel(); fsp != nil {
		activeVfs = fsp.Vfs
	}
	if activeVfs != nil && vfsHasRemotePTY(activeVfs) {
		if pty, ok := pf.RemotePtys[activeVfs]; ok && pty != nil {
			return pty
		}
	}
	return nil
}

func (pf *PanelsFrame) GetActivePTY() terminal.PtyBackend {
	pf.PtyMutex.Lock()
	defer pf.PtyMutex.Unlock()
	return pf.getActivePTYUnsafe()
}

// remotePTYInterruptTarget is a side-effect-free snapshot of the remote shell
// that currently owns Ctrl+C. In particular, discovering palette commands must
// not create a remote term.PTY merely to decide whether Interrupt is available.
type remotePTYInterruptTarget struct {
	Panel    *FileSystemPanel
	Pty      terminal.PtyBackend
	sequence string
}

func (target *remotePTYInterruptTarget) Matches(other *remotePTYInterruptTarget) bool {
	return target != nil && other != nil &&
		target.Panel == other.Panel && sameRemotePTYBackend(target.Pty, other.Pty) &&
		target.sequence == other.sequence
}

func sameRemotePTYBackend(left, right terminal.PtyBackend) bool {
	typeOfLeft := reflect.TypeOf(left)
	return typeOfLeft != nil && typeOfLeft == reflect.TypeOf(right) && typeOfLeft.Comparable() && left == right
}

func (pf *PanelsFrame) CurrentRemotePTYInterruptTarget() *remotePTYInterruptTarget {
	if pf == nil || pf.Closed || !pf.ShowPanels {
		return nil
	}
	fsp := pf.GetActivePanel()
	if fsp == nil || fsp.Vfs == nil || fsp.ProviderOpenTask != nil {
		return nil
	}
	integration, ok := fsp.Vfs.(vfs.PtyShellIntegration)
	if !ok {
		return nil
	}
	sequence := integration.PtyInterrupt()
	if len(sequence) == 0 {
		return nil
	}

	pf.PtyMutex.Lock()
	pty := pf.RemotePtys[fsp.Vfs]
	pf.PtyMutex.Unlock()
	if pty == nil {
		return nil
	}
	return &remotePTYInterruptTarget{
		Panel:    fsp,
		Pty:      pty,
		sequence: string(sequence),
	}
}

// interruptRemotePTY writes the integration-defined interrupt sequence only
// when the same panel, VFS and live term.PTY still own the command. expected is nil
// for the physical Ctrl+C path and a discovery snapshot for palette callbacks.
func (pf *PanelsFrame) interruptRemotePTY(expected *remotePTYInterruptTarget) bool {
	target := pf.CurrentRemotePTYInterruptTarget()
	if target == nil || (expected != nil && !target.Matches(expected)) {
		return false
	}
	_, _ = pf.WritePTY(target.Pty, []byte(target.sequence))
	return true
}

func (pf *PanelsFrame) GetTitle() string {
	if !pf.ShowPanels {
		if pf.Executing {
			return "Terminal (executing)"
		}
		if pf.TermView.Title != "" {
			return pf.TermView.Title
		}
		return "Terminal"
	}

	path := ""
	if fsp, ok := pf.Active().(*FileSystemPanel); ok {
		path = fsp.PersistentPath()
		if fsp.ProviderOpenTask == nil {
			if tp, ok := fsp.Vfs.(vfs.TitleProvider); ok {
				if prefix := tp.GetTitle(); prefix != "" {
					if !strings.HasPrefix(path, prefix+":") {
						path = prefix + ":" + path
					}
				}
			}
		}
	}

	if path != "" {
		return "Panels: " + path
	}
	return "Panels"
}

func (pf *PanelsFrame) GetWorkspaceTabTitle() string {
	if !pf.ShowPanels {
		title := "Terminal"
		if pf.Executing && pf.workspaceCommandTitle != "" {
			title = pf.workspaceCommandTitle
		}
		return title
	}

	panelPath := func(panel Panel) string {
		fsp, ok := panel.(*FileSystemPanel)
		if !ok || fsp.Vfs == nil {
			return "—"
		}
		path := fsp.PersistentPath()
		if path == "" {
			return "."
		}
		if fsp.ProviderOpenTask == nil && fsp.Vfs.IsAtRoot() {
			if provider, ok := fsp.Vfs.(vfs.TitleProvider); ok {
				if title := provider.GetTitle(); title != "" {
					return title
				}
			}
			return path
		}
		if name := filepath.Base(path); name != "" && name != "." && name != string(os.PathSeparator) {
			return name
		}
		return path
	}

	return panelPath(pf.Panels[0]) + " ─ " + panelPath(pf.Panels[1])
}

func (pf *PanelsFrame) GetWorkspaceTabMarker() string {
	if pf.ShowPanels {
		return "P"
	}
	return "T"
}

// GetWorkspaceMenuInfo supplies the Screens popup with full panel paths. The
// compact tab title above intentionally uses only leaf directory names.
func (pf *PanelsFrame) GetWorkspaceMenuInfo() vtui.WorkspaceMenuInfo {
	if !pf.ShowPanels {
		title := "Terminal"
		if pf.Executing && pf.workspaceCommandTitle != "" {
			title = pf.workspaceCommandTitle
		}
		return vtui.WorkspaceMenuInfo{Icon: "T", Primary: title}
	}

	panelPath := func(panel Panel) string {
		fsp, ok := panel.(*FileSystemPanel)
		if !ok || fsp.Vfs == nil {
			return "—"
		}
		path := fsp.PersistentPath()
		if fsp.ProviderOpenTask == nil {
			if provider, ok := fsp.Vfs.(vfs.TitleProvider); ok {
				if title := strings.TrimSpace(provider.GetTitle()); title != "" {
					if path == "" || path == "." {
						return title
					}
					if strings.HasPrefix(path, title+":") {
						return path
					}
					return title + ":" + path
				}
			}
		}
		if path == "" {
			return "."
		}
		return path
	}

	return vtui.WorkspaceMenuInfo{
		Icon:      "P",
		Primary:   panelPath(pf.Panels[0]),
		Secondary: panelPath(pf.Panels[1]),
	}
}

// shellSingleQuote wraps s so a POSIX shell passes it through as one literal
// word, closing and reopening the quote around each embedded quote.
func ShellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func workspaceCommandName(command string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		return "Terminal"
	}

	executable := ""
	if command[0] == '"' || command[0] == '\'' {
		quote := command[0]
		if end := strings.IndexByte(command[1:], quote); end >= 0 {
			executable = command[1 : end+1]
		}
	}
	if executable == "" {
		if fields := strings.Fields(command); len(fields) > 0 {
			executable = fields[0]
		}
	}
	executable = strings.TrimSuffix(filepath.Base(executable), filepath.Ext(executable))
	switch strings.ToLower(executable) {
	case "python", "python3", "py":
		return "Python"
	}
	if executable == "" {
		return "Terminal"
	}
	return executable
}

func executeCapturedCommand(pf *PanelsFrame, action string, cmdStr string) {
	var dir string
	if fsp, ok := pf.Panels[pf.ActiveIdx].(*FileSystemPanel); ok {
		if _, isOS := fsp.Vfs.(*vfs.OSVFS); isOS {
			dir = fsp.Vfs.GetPath()
		}
	}

	if action == "clip" {
		vtui.RunAsync(func(ctx *vtui.TaskContext) {
			out, err := terminal.RunLocalCommandCapture(ctx.Context, dir, cmdStr)
			ctx.RunOnUI(func() {
				if err != nil && len(out) == 0 {
					vtui.ShowMessage(" Error ", fmt.Sprintf("Execution failed:\n%v", err), []string{"&Ok"})
					return
				}
				terminal.SetF4Clipboard(string(out))
				toast.Show("Command output copied to clipboard", 3*time.Second)
				pf.RefreshAll()
			})
		})
		return
	}

	pf.RunProgressTask(" Executing ", "Running: "+vtui.TruncateMiddle(cmdStr, 30), false, func(ctx context.Context, update func(msg string, percent int)) error {
		out, err := terminal.RunLocalCommandCapture(ctx, dir, cmdStr)
		if err != nil && len(out) == 0 {
			return err
		}

		vtui.FrameManager.PostTask(func() {
			tmpFile, err := os.CreateTemp("", "f4-capture-*.txt")
			if err != nil {
				vtui.ShowMessage(" Error ", err.Error(), []string{"&Ok"})
				return
			}
			tmpFile.Write(out)
			tmpPath := tmpFile.Name()
			tmpFile.Close()

			v := vfs.NewOSVFS(filepath.Dir(tmpPath))

			if action == "view" {
				vv, err := viewer.NewViewerView(context.Background(), v, tmpPath)
				if err == nil {
					vv.OnCopySelection = terminal.SetClipboardAsync
					vv.OnClose = func() { os.Remove(tmpPath) }
					ShowViewer(pf, vv, tmpPath)
				}
			} else {
				f, err := v.Open(context.Background(), tmpPath)
				if err == nil {
					ShowEditor(pf, v, tmpPath, f)
					if ev, _ := FindOpenedEditor(v, tmpPath); ev != nil {
						ev.OnClose = func() { os.Remove(tmpPath) }
					}
				}
			}
		})
		return nil
	}, func(err error) {
		if err != nil && err != context.Canceled {
			vtui.ShowMessage(" Error ", fmt.Sprintf("Execution failed:\n%v", err), []string{"&Ok"})
		}
		pf.RefreshAll()
	})
}

// forkPanelsClone builds the copy of these panels that gets handed to
// AddScreen as a new workspace. Both Ctrl+N and the terminal-workspace action
// go through it, so the two agree on what a fork looks like.
func (pf *PanelsFrame) forkPanelsClone() *PanelsFrame {
	clone := pf.Clone()
	// Ctrl+N means "fork the panels", including when it is invoked
	// while the terminal is visible. Copying showPanels=false creates
	// two visually identical cmd.exe workspaces and makes a successful
	// switch look like it did nothing. Keep the running terminal in the
	// original workspace and expose the cloned panels in the new one.
	if !pf.ShowPanels {
		clone.ShowPanels = true
		if clone.LastW > 0 && clone.LastH > 0 {
			clone.ResizeConsole(clone.LastW, clone.LastH)
		} else {
			clone.UpdateMenuCheckmarks()
		}
	}
	return clone
}

func (pf *PanelsFrame) Clone() *PanelsFrame {
	clone := NewPanelsFrame()
	if pf.LastW > 0 && pf.LastH > 0 {
		clone.ResizeConsole(pf.LastW, pf.LastH)
	}

	for i, p := range pf.Panels {
		if fsp, ok := p.(*FileSystemPanel); ok {
			cloneFsp, cloneOk := clone.Panels[i].(*FileSystemPanel)
			if !cloneOk {
				clone.Panels[i] = NewFileSystemPanel(fsp.X1, fsp.Y1, fsp.X2-fsp.X1+1, fsp.Y2-fsp.Y1+1, fsp.Vfs.Clone())
				cloneFsp = clone.Panels[i].(*FileSystemPanel)
			}
			// Stop the initial load triggered by NewPanelsFrame to prevent races
			if cloneFsp.CancelLoad != nil {
				cloneFsp.CancelLoad()
			}
			// Important: reset isLoading so the clone doesn't think it's still
			// waiting for that cancelled initial load.
			cloneFsp.IsLoading = false
			cloneFsp.StopLoadingAnimation()

			_ = cloneFsp.Vfs.SetPath(fsp.Vfs.GetPath())
			cloneFsp.SetViewMode(fsp.ViewMode)
			cloneFsp.CursorIdx = fsp.CursorIdx
			cloneFsp.SortMode = fsp.SortMode
			cloneFsp.SortReverse = fsp.SortReverse
			cloneFsp.UseSortGroups = fsp.UseSortGroups
			cloneFsp.SortSelectedFirst = fsp.SortSelectedFirst
			cloneFsp.GroupBy, cloneFsp.GroupReverse, cloneFsp.GroupFoldersSeparately = fsp.GroupBy, fsp.GroupReverse, fsp.GroupFoldersSeparately
			cloneFsp.nextSourceOrder = fsp.nextSourceOrder

			cloneFsp.DirCache = make(map[dirCacheKey]DirCacheEntry)
			for k, v := range fsp.DirCache {
				cloneFsp.DirCache[k] = v
			}

			cloneFsp.SelectedItems = make(map[string]bool)
			for k, v := range fsp.SelectedItems {
				cloneFsp.SelectedItems[k] = v
			}
			// Copying selectedItems without copying the path they
			// belong to would trip readDirectoryEx's "path changed
			// → drop selection" guard: the clone's fsp was
			// constructed against CWD, so its lastLoadedPath is
			// CWD, and the SetPath above moves it elsewhere. Bring
			// the tag over so the clone's next load recognises
			// the map as belonging to the current directory.
			cloneFsp.lastLoadedPath = fsp.lastLoadedPath

			// Copy entries immediately so the visual state is valid before async reload
			cloneFsp.Entries = make([]*FileEntry, len(fsp.Entries))
			for j, e := range fsp.Entries {
				copyEntry := *e
				cloneFsp.Entries[j] = &copyEntry
			}
			cloneFsp.SortEntries()
			cloneFsp.Refresh() // Populate table rows from copied entries

			cloneFsp.readDirectoryEx(true) // ВАЖНО: не удалять скопированные записи при первом чтении
			cloneFsp.Table.SelectPos = fsp.Table.SelectPos
			cloneFsp.Table.SelectCol = fsp.Table.SelectCol
			cloneFsp.Table.TopPos = fsp.Table.TopPos
		}
	}

	clone.ActiveIdx = pf.ActiveIdx
	clone.ShowKeyBar = pf.ShowKeyBar
	clone.ShowPanels = pf.ShowPanels
	clone.ShowLeftPanel = pf.ShowLeftPanel
	clone.ShowRightPanel = pf.ShowRightPanel
	clone.WidePanel = pf.WidePanel
	clone.Wide = pf.Wide
	// clone.ShellMode was already set by NewPanelsFrame() above from the
	// *current* config.App.ConsoleMode/ConsoleOverlayUI. Do not overwrite it
	// with pf.ShellMode here: pf's value was resolved when pf itself was
	// created (at startup, or by an earlier fork) and goes stale the moment
	// the user changes the "Terminal presentation" setting afterwards. Since
	// ResolveShellMode is a pure function of config and environment probes
	// that do not vary within one process, recomputing it fresh for the new
	// workspace is equivalent when nothing changed and correct when it did
	// (f4 discussion #1409: a new workspace kept showing the pre-change
	// display mode until a full restart).

	if pf.TermView != nil && clone.TermView != nil {
		clone.TermView.CloneStateFrom(pf.TermView)
	}
	if clone.LastW > 0 && clone.LastH > 0 {
		clone.ResizeConsole(clone.LastW, clone.LastH)
	} else {
		clone.UpdateMenuCheckmarks()
	}
	for i, p := range pf.Panels {
		if source, ok := p.(*FileSystemPanel); ok {
			if target, ok := clone.Panels[i].(*FileSystemPanel); ok {
				target.Table.SelectPos = source.Table.SelectPos
				target.Table.SelectCol = source.Table.SelectCol
				target.Table.TopPos = source.Table.TopPos
				target.CursorIdx = source.CursorIdx
			}
		}
	}
	return clone
}

func (pf *PanelsFrame) ShowPluginMenu() {
	items := plughost.PluginMenuItemsSnapshot()
	commands := commandsForPluginMenu(plughost.PluginCommandsSnapshot(vfs.PluginCommandPanel, pf))
	if len(items) == 0 && len(commands) == 0 {
		vtui.ShowMessage(" Plugins ", "No plugins registered for F11 menu.", []string{"&Ok"})
		return
	}
	allEntries := buildPluginMenuEntries(items, commands)
	// Entries the user hid in the settings (F9) are left out of the menu but
	// keep their hot keys and their place in the command palette. origin maps
	// a visible row back to its place among all the entries.
	hidden := hiddenPluginMenuEntries()
	entries := make([]PluginMenuEntry, 0, len(allEntries))
	origin := make([]int, 0, len(allEntries))
	for i, entry := range allEntries {
		if !hidden[entry.ActionName] {
			entries = append(entries, entry)
			origin = append(origin, i)
		}
	}
	if len(entries) == 0 {
		// Everything is hidden: the only useful thing left is the window that
		// brings the entries back.
		pf.ShowToolsOptions(nil)
		return
	}
	RefreshPluginMenuEntries(entries)
	shortcutWidth := pluginMenuShortcutWidth(entries)
	menuItems := make([]vtui.MenuItem, 0, len(entries))
	for _, entry := range entries {
		menuItems = append(menuItems, vtui.MenuItem{
			Text: PluginMenuItemText(entry.Label, entry.Shortcut(), shortcutWidth),
		})
	}

	// Assigning or dropping a letter moves it between rows, so the whole menu
	// is rebuilt rather than the single row F4 was pressed on. The hot key
	// lives in the left-hand column only: MenuItem.Shortcut would print it a
	// second time on the right.
	refresh := func(menu *vtui.VMenu) {
		if menu == nil {
			return
		}
		RefreshPluginMenuEntries(entries)
		for i := range entries {
			if i >= len(menu.Items) {
				break
			}
			menu.Items[i].Text = PluginMenuItemText(entries[i].Label, entries[i].Shortcut(), shortcutWidth)
			menu.Items[i].Shortcut = ""
		}
		if vtui.FrameManager != nil {
			vtui.FrameManager.Redraw()
		}
	}

	pf.menuItemsWithKeyLabelsAndHint(" Plugins ", pluginMenuBottomHint, menuItems, func(menu *vtui.VMenu, e *vtinput.InputEvent) bool {
		if !e.KeyDown {
			return false
		}
		idx := menu.SelectPos
		switch e.VirtualKeyCode {
		case vtinput.VK_F9:
			// F9 opens the plugins window on top of this menu: which entries
			// the menu shows, and the settings of each plugin. The menu stays
			// where it is and is rebuilt when Ok stores a new choice (f4#918).
			pf.ShowToolsOptions(func() {
				menu.Close()
				pf.ShowPluginMenu()
			})
			return true
		case vtinput.VK_F4:
			if idx >= 0 && idx < len(entries) {
				assignPluginHotkey(entries[idx].ActionName, entries[idx].Label, func() { refresh(menu) })
			}
			return true
		case vtinput.VK_DELETE:
			// Del always means "take this hot key back", which is why it can
			// never be assigned as one.
			if idx < 0 || idx >= len(entries) {
				return true
			}
			area, key := keymap.ConfiguredHotkeyBinding(keymap.GlobalHotkeysMgr, entries[idx].ActionName)
			if area == "" || key == "" {
				// No assigned key: the plugin's own default, if it has one that
				// was not removed yet, is what Del takes back: its declared
				// shortcut, else the letter its label marks with an ampersand.
				offKey, shown := declaredHotkeyString(entries[idx].Declared), ""
				if offKey != "" && !PluginDefaultKeyOff(offKey) {
					shown = offKey
				} else if r := pluginLabelHotkey(entries[idx].ActionName, entries[idx].Label); r != 0 {
					offKey, shown = pluginLabelHotkeyOffKey(entries[idx].ActionName), string(r)
				}
				if shown == "" {
					return true
				}
				question := pluginHotkeyDeleteQuestion(shown, entries[idx].Label)
				buttons := []string{i18n.Msg("Plugins.HotkeyRemoveBtn"), i18n.Msg("Plugins.HotkeyKeepBtn")}
				vtui.ShowMessageOn(menu, i18n.Msg("Plugins.HotkeyRemoveTitle"), question, buttons).OnResult = func(choice int) {
					if choice != 0 {
						return
					}
					SetPluginDefaultKeyOff(offKey, true)
					refresh(menu)
				}
				return true
			}
			question := pluginHotkeyDeleteQuestion(key, entries[idx].Label)
			buttons := []string{i18n.Msg("Plugins.HotkeyRemoveBtn"), i18n.Msg("Plugins.HotkeyKeepBtn")}
			vtui.ShowMessageOn(menu, i18n.Msg("Plugins.HotkeyRemoveTitle"), question, buttons).OnResult = func(choice int) {
				if choice != 0 || keymap.GlobalHotkeysMgr == nil {
					return
				}
				if !keymap.DeletePluginHotkey(keymap.GlobalHotkeysMgr, area, key) {
					return
				}
				refresh(menu)
			}
			return true
		}
		return false
	}, func(row int) {
		if row < 0 || row >= len(origin) {
			return
		}
		idx := origin[row]
		switch {
		case idx >= 0 && idx < len(items):
			handler := items[idx].Handler
			vtui.FrameManager.PostTask(func() {
				handler(pf)
			})
		case idx >= len(items) && idx < len(items)+len(commands):
			commandID := commands[idx-len(items)].ID
			vtui.FrameManager.PostTask(func() {
				plughost.ExecutePluginCommand(vfs.PluginCommandPanel, commandID, pf)
			})
		}
	}, PluginMenuKeyLabels(pf))
}

func (pf *PanelsFrame) ShowDriveMenu(panelIdx int) {
	pf.showDriveMenuAt(panelIdx, pf.driveMenuDefaultPos(panelIdx))
}

// RevealPanel makes the panel on side (0 left, 1 right) visible, as choosing
// a location for it in Far or Norton Commander does: the drive menu used to
// change a hidden panel's folder blind, and Ctrl+O, Ctrl+F1 or Ctrl+F2 was
// needed to see the result (unxed/f4#1847). Panels hidden as a whole come
// back through the same path as Ctrl+O, but only this side: the other one
// stays hidden, as fromgate asked after trying the first fix (Alt+F1 shows
// the left panel alone, Alt+F2 the right one); a single hidden side is
// shown again.
func (pf *PanelsFrame) RevealPanel(side int) {
	mine, other := &pf.ShowLeftPanel, &pf.ShowRightPanel
	if side == 1 {
		mine, other = &pf.ShowRightPanel, &pf.ShowLeftPanel
	}
	if pf.ShowPanels && *mine {
		return
	}
	if !pf.ShowPanels {
		// Set the sides before Ctrl+O's path brings the panels back, so
		// it lays out this side alone and does not show both.
		wasMine, wasOther := *mine, *other
		*mine, *other = true, false
		pf.TogglePanelsVisibility()
		if !pf.ShowPanels {
			*mine, *other = wasMine, wasOther
			return // panels are locked here (PanelsLocked)
		}
		pf.RefreshAll()
		return
	}
	pf.ExitWide()
	*mine = true
	if pf.LastW > 0 && pf.LastH > 0 {
		pf.ResizeConsole(pf.LastW, pf.LastH)
	}
	if vtui.FrameManager != nil {
		vtui.FrameManager.HardRefresh()
	}
	pf.RefreshAll()
}

// driveMenuDefaultPos returns the drive-menu row the cursor should land on
// when the menu opens. far2l positions the cursor on the drive the active
// panel currently shows; for f4 that means: if the panel is on a real
// filesystem drive that appears in the menu (e.g. a Windows drive letter),
// land on that drive, otherwise keep the historic default — the "Other panel"
// entry at row 0.
func (pf *PanelsFrame) driveMenuDefaultPos(panelIdx int) int {
	fsp, ok := pf.Panels[panelIdx].(*FileSystemPanel)
	if !ok {
		return 0
	}
	osVFS, ok := fsp.Vfs.(*vfs.OSVFS)
	if !ok {
		return 0
	}
	cur := osVFS.GetPath()
	for i, drv := range sysinfo.GetPlatformDrives() {
		if driveMatchesPath(drv, cur) {
			// The platform drives open the menu; "Other panel" and
			// "Temporary panel" sit in the Tools section below (f4#1148).
			return i
		}
	}
	return 0
}

// driveMatchesPath reports whether the platform drive entry drv is the one
// the path cur currently belongs to. Only the Windows drive-letter case is
// matched (the menu entries there carry letters, as the user expects); in
// posix/UNIX mode the first row stays selected.
func driveMatchesPath(drv sysinfo.DriveEntry, cur string) bool {
	if runtime.GOOS != "windows" || hostmode.Posix() {
		return false
	}
	vol := filepath.VolumeName(cur)
	if vol == "" {
		return false
	}
	return strings.HasPrefix(strings.ToUpper(drv.Name), strings.ToUpper(vol))
}

// showDriveMenuAt opens the drive menu with the cursor on selectPos. The
// bookmark keys reopen the menu at the row they acted on, the way far2l
// loops ChangeDiskMenu around its own Pos (panels/panel.cpp:168).
func (pf *PanelsFrame) showDriveMenuAt(panelIdx, selectPos int) {
	menu := vtui.NewVMenu(i18n.Msg("Drive.Title"))

	usedHotkeys := make(map[rune]bool)
	driveHotkeyRows := make(map[int]string)
	// driveHotkeyLabels is the name F4 shows for a row, without the hotkey the
	// row's text carries in front of it (f4#1148).
	driveHotkeyLabels := make(map[int]string)

	// 2. Fixed platform paths (Root, Home, physical disks). The metadata is
	// rendered at menu-open time, just like Far's ChangeDiskMenu, so labels,
	// filesystem types and free space reflect the current state. Collect all
	// rows first: the formatter needs the whole list to align its columns.
	driveMenuOptions := config.App.DriveMenuOptions
	// Every drive is listed; the removable, CD and remote options only hide
	// the parameters of such a drive (driveMenuKindShowsParameters, f4#1148).
	platformDrives := append([]sysinfo.DriveEntry(nil), driveMenuPlatformDrives()...)
	driveSignature := driveListSignature(platformDrives)
	platformNames := DriveMenuPlatformRowsText(func() []DriveMenuPlatformRow {
		rows := make([]DriveMenuPlatformRow, len(platformDrives))
		for i, drv := range platformDrives {
			rows[i] = driveMenuPlatformRowFor(drv, driveMenuOptions)
		}
		return rows
	}(), driveMenuOptions)
	// mountRows maps a menu row to its index in platformDrives, for the
	// live mount-point rows (f4#415) whose DriveEntry.UnmountDevice is set:
	// Del on one of those unmounts it. Populated in the same loop that adds
	// the rows below, the same way bookmarkRows/driveBookmarkRows are.
	mountRows := map[int]int{}
	ejectRows := map[int]string{}
	ejectTargets := map[string]vfs.DriveEjectTarget{}
	var registryDrive *sysinfo.DriveEntry
	registryName := ""
	var physicalDrive *sysinfo.DriveEntry
	for i, drv := range platformDrives {
		factory := drv.Factory
		name := platformNames[i]
		if strings.EqualFold(driveMenuNameWithoutMarker(drv.Name), "Windows Registry") {
			// A tool, not a drive: it is listed in the Tools section (f4#1148).
			registryDrive = &platformDrives[i]
			registryName = driveMenuNameWithoutMarker(drv.Name)
			continue
		}
		if isPhysicalDisksDrive(drv.Name) {
			// A tool as well, the first of them by default (f4#1148).
			physicalDrive = &platformDrives[i]
			continue
		}
		// WINE.md §18.2, "список дисков, Alt+F1": posix personality has no
		// drive letters -- its "/ Root" and "~ Home" rows need the same
		// hotkey treatment as the Linux build's, matching
		// driveMatchesPath's own runtime.GOOS != "windows" || hostmode.Posix()
		// just above.
		if runtime.GOOS != "windows" || hostmode.Posix() {
			if strings.HasPrefix(driveMenuNameWithoutMarker(drv.Name), "/") {
				name = "&" + name
				usedHotkeys['/'] = true
			} else if strings.HasPrefix(driveMenuNameWithoutMarker(drv.Name), "~") {
				name = "&" + name
				usedHotkeys['~'] = true
			}
		} else {
			cleanName := driveMenuNameWithoutMarker(drv.Name)
			if len(cleanName) >= 2 && cleanName[1] == ':' {
				name = "&" + name
				usedHotkeys[unicode.ToLower(rune(cleanName[0]))] = true
			}
		}

		if drv.UnmountDevice != "" {
			mountRows[menu.GetItemCount()] = i
		} else if drv.InfoPath != "" {
			ejectRows[menu.GetItemCount()] = drv.InfoPath
		}
		menu.AddItem(vtui.MenuItem{Text: name, UserData: func(fsp *FileSystemPanel) {
			pf.SwitchToVFS(fsp, factory())
		}})
	}

	// 3. Plugins & custom drives
	drives := []sysinfo.DriveEntry(nil)
	if driveMenuOptionEnabled(driveMenuOptions, config.DriveMenuShowPlugins) {
		drives = sysinfo.DriveRegistrySnapshot()
		if disabled, err := LoadDisabledDriveTools(DriveToolsVisibilityFilePath()); err != nil {
			vtui.DebugLog("DRIVE TOOLS: load visibility failed: %v", err)
		} else {
			drives = FilterVisibleDriveTools(drives, disabled)
		}
		if driveMenuOptionEnabled(driveMenuOptions, config.DriveMenuSortPluginsByHotkey) {
			sort.SliceStable(drives, func(i, j int) bool {
				return strings.ToLower(driveMenuNameWithoutMarker(drives[i].Name)) <
					strings.ToLower(driveMenuNameWithoutMarker(drives[j].Name))
			})
		}
	}
	// toolRows maps a menu row to the key of its tool, for Shift+Up and Shift+Down
	// on the tool rows (#1148). Every row of the Tools section is a tool: the
	// built-in ones (Other panel, Temporary panel, the registry) are ordered
	// together with the plugins', each under a key no plugin name can have.
	toolRows := map[int]string{}
	{
		type toolRow struct {
			key string
			add func()
		}
		// None has an automatic accelerator; F4 can assign one to each, just
		// like to the plugin tools below (f4#1148).
		var rows []toolRow
		if physicalDrive != nil {
			rows = append(rows, toolRow{key: driveToolKeyPhysicalDisks, add: func() {
				physicalAction := DriveToolActionName(driveToolKeyPhysicalDisks)
				label := driveMenuNameWithoutMarker(physicalDrive.Name)
				driveHotkeyRows[menu.GetItemCount()] = physicalAction
				driveHotkeyLabels[menu.GetItemCount()] = label
				physicalFactory := physicalDrive.Factory
				menu.AddItem(vtui.MenuItem{Text: driveMenuAssignableText(physicalAction, label), UserData: func(fsp *FileSystemPanel) {
					pf.SwitchToVFS(fsp, physicalFactory())
				}})
			}})
		}
		rows = append(rows, []toolRow{
			{key: driveToolKeyOtherPanel, add: func() {
				otherAction := DriveToolActionName(driveToolKeyOtherPanel)
				driveHotkeyRows[menu.GetItemCount()] = otherAction
				driveHotkeyLabels[menu.GetItemCount()] = i18n.Msg("Panel.Other")
				menu.AddItem(vtui.MenuItem{Text: driveMenuAssignableText(otherAction, i18n.Msg("Panel.Other")), UserData: func(fsp *FileSystemPanel) {
					otherFsp := pf.Panels[1-panelIdx].(*FileSystemPanel)
					fsp.cancelProviderOpen()
					if fsp.Vfs != nil {
						_ = fsp.Vfs.Close()
					}
					fsp.Vfs = otherFsp.Vfs.Clone()
					fsp.showCurrentVFSLoadingRows()
					fsp.ReadDirectory()
					pf.RefreshAll()
				}})
			}},
			// TempPanel is a native VFS panel, so it is available from the same
			// Alt+F1/Alt+F2 drive menu as far2l's plugin panels.
			{key: driveToolKeyTemporaryPanel, add: func() {
				temporaryAction := DriveToolActionName(driveToolKeyTemporaryPanel)
				driveHotkeyRows[menu.GetItemCount()] = temporaryAction
				driveHotkeyLabels[menu.GetItemCount()] = i18n.Msg("TempPanel.Drive")
				menu.AddItem(vtui.MenuItem{Text: driveMenuAssignableText(temporaryAction, i18n.Msg("TempPanel.Drive")), UserData: func(fsp *FileSystemPanel) {
					pf.SwitchToVFS(fsp, NewTempPanelVFS(nil, GlobalTempPanelStore, 0))
				}})
			}},
		}...)
		if registryDrive != nil {
			rows = append(rows, toolRow{key: driveToolKeyRegistry, add: func() {
				registryAction := DriveToolActionName(driveToolKeyRegistry)
				driveHotkeyRows[menu.GetItemCount()] = registryAction
				driveHotkeyLabels[menu.GetItemCount()] = driveMenuNameWithoutMarker(registryDrive.Name)
				registryFactory := registryDrive.Factory
				menu.AddItem(vtui.MenuItem{Text: driveMenuAssignableText(registryAction, registryName), UserData: func(fsp *FileSystemPanel) {
					pf.SwitchToVFS(fsp, registryFactory())
				}})
			}})
		}
		for _, drv := range drives {
			drv := drv
			rows = append(rows, toolRow{key: drv.Name, add: func() {
				factory := drv.Factory
				cleanName := driveToolCleanName(drv.Name)

				// Tools deliberately have no automatic accelerator. A user can
				// assign one with F4, without it moving randomly when a drive or
				// link takes the same letter.
				actionName := DriveToolActionName(drv.Name)
				driveHotkeyRows[menu.GetItemCount()] = actionName
				driveHotkeyLabels[menu.GetItemCount()] = cleanName

				menu.AddItem(vtui.MenuItem{Text: driveMenuAssignableText(actionName, cleanName), UserData: func(fsp *FileSystemPanel) {
					pf.SwitchToVFS(fsp, factory())
				}})
			}})
		}
		// The order the user chose with Shift+Up / Shift+Down, for every tool;
		// the sorted-by-name option keeps the plugins in name order instead.
		if !driveMenuOptionEnabled(driveMenuOptions, config.DriveMenuSortPluginsByHotkey) {
			if order, err := LoadDriveToolsOrder(DriveToolsOrderFilePath()); err != nil {
				vtui.DebugLog("DRIVE TOOLS: load order failed: %v", err)
			} else if len(order) > 0 {
				keys := make([]sysinfo.DriveEntry, len(rows))
				for i, r := range rows {
					keys[i] = sysinfo.DriveEntry{Name: r.key}
				}
				byKey := map[string]toolRow{}
				for _, r := range rows {
					byKey[r.key] = r
				}
				rows = rows[:0]
				for _, k := range orderDriveTools(keys, order) {
					rows = append(rows, byKey[k.Name])
				}
			}
		}
		// The built-in tools can be hidden on the Tools page too; the
		// plugins' hidden ones are already out of drives (f4#1148).
		hiddenTools := map[string]bool{}
		if disabled, err := LoadDisabledDriveTools(DriveToolsVisibilityFilePath()); err == nil {
			for _, name := range disabled {
				hiddenTools[name] = true
			}
		}
		// The rule of the section only when a tool is left to show (f4#1148).
		toolsCaptioned := false
		for _, r := range rows {
			if hiddenTools[r.key] {
				continue
			}
			if !toolsCaptioned {
				menu.AddItem(vtui.MenuItem{Separator: true, Text: i18n.Msg("Drive.Tools")})
				toolsCaptioned = true
			}
			toolRows[menu.GetItemCount()] = r.key
			r.add()
		}
	}

	// Folder bookmarks, under the tools as the pages of the drive chooser go:
	// Tools, Bookmarks, Links (f4#1148). far2l lists the assigned slots right here in
	// the same menu (panels/panel.cpp, AddBookmarkItems) with the slot
	// digit as the hotkey, so Alt+F1 followed by 6 lands on slot 6.
	// Unassigned slots are left out.
	bookmarkRows := map[int]int{}     // menu row -> slot, for the keys below
	bookmarkPaths := map[int]string{} // menu row -> path, cut to the box once its width is known
	if driveMenuOptionEnabled(driveMenuOptions, config.DriveMenuShowBookmarks) {
		if set, err := LoadBookmarks(BookmarksFilePath()); err == nil {
			firstBookmark := true
			for i := range set {
				if set[i].IsEmpty() {
					continue
				}
				if firstBookmark {
					// Captioned in the rule, as Tools and Links are (f4#1148).
					menu.AddItem(vtui.MenuItem{Separator: true, Text: strings.TrimSpace(i18n.Msg("Bookmarks.Title"))})
					firstBookmark = false
				}
				bookmark := set[i]
				path := bookmark.Path
				usedHotkeys[rune('0'+i)] = true
				bookmarkRows[menu.GetItemCount()] = i
				bookmarkPaths[menu.GetItemCount()] = path
				menu.AddItem(vtui.MenuItem{
					Text: driveMenuBookmarkText(i, path, 64),
					UserData: func(fsp *FileSystemPanel) {
						pf.NavigateToBookmark(fsp, bookmark)
					},
				})
			}
		}
	}

	// 5. Named folder links. These are deliberately separate from
	// bookmarks.ini: the latter is far2l's ten-slot RCtrl bookmark table,
	// while this list is the DiskMenuEditor-style, unbounded drive-menu list.
	// They are shown whatever "Show bookmarks" says: that switch is for the
	// slots above only (f4#1148, list of 16.10, point 4).
	driveBookmarkRows := map[int]int{} // menu row -> named bookmark index
	driveBookmarks, err := LoadDriveBookmarks(DriveBookmarksFilePath())
	if err != nil {
		vtui.DebugLog("DRIVE BOOKMARKS: load %q failed: %v", DriveBookmarksFilePath(), err)
		driveBookmarks = nil
	}
	// The caption sits in the rule itself, as the menu title does, and
	// takes no row of its own (#1148).
	if !driveMenuOptionEnabled(driveMenuOptions, config.DriveMenuHideLinks) {
		menu.AddItem(vtui.MenuItem{Separator: true, Text: i18n.Msg("Drive.Links")})
		for index, bookmark := range driveBookmarks {
			bookmark := bookmark
			driveBookmarkRows[menu.GetItemCount()] = index
			menu.AddItem(vtui.MenuItem{
				Text: DriveBookmarkMenuText(bookmark),
				// The global hot key stands at the right edge, as a menu shows
				// the key of a command (f4#2171).
				Shortcut: keymap.FormatKeyForUI(strings.TrimSpace(bookmark.GlobalHotkey)),
				UserData: func(fsp *FileSystemPanel) {
					pf.NavigateToBookmark(fsp, Bookmark{Path: bookmark.Path})
				},
			})
		}
	}

	// A moved row reopens the menu: the old menu is closed in the same task
	// that opens the new one, so no frame without a menu is drawn between
	// them (the window flickered on every move, mitek1977-coder, f4#1148).
	// Until then moving swallows the keys that still reach the old menu, as
	// a held Shift+Down repeats.
	moving := false
	// Обработка физических клавиш / и ~ (layout-independent)
	menu.OnKeyDown = func(e *vtinput.InputEvent) bool {
		if moving {
			return true
		}
		// far2l binds three keys on the bookmark rows of this menu
		// (panels/panel.cpp:544-600): Ins opens the bookmarks dialog, F4
		// opens it on the slot under the cursor, Del clears that slot.
		// The menu comes back afterwards, as it does there. far2l also
		// binds Del to unmounting on its own mount-point rows; f4#415 adds
		// that here too, for the live mount-point rows GetPlatformDrives
		// appends on Linux (drives_unix.go).
		if isAddItemKey(e) {
			// Ins or Ctrl+N adds a named drive-menu link from any row. The
			// path defaults to the panel directory, while the user chooses
			// the name and optional shortcut in the dialog.
			pos := menu.SelectPos
			reopen := func() { pf.showDriveMenuAt(panelIdx, pos) }
			pf.openDriveBookmarkEditor(panelIdx, menu, driveBookmarks, -1, reopen)
			return true
		}
		// Shift+Up and Shift+Down move the tool row under the cursor, a
		// built-in one or a plugin's, one place up or down within the tools,
		// and the new order is saved (#1148).
		if isDriveMenuMoveKey(e) {
			if key, ok := toolRows[menu.SelectPos]; ok {
				// The sorted-by-name option puts the plugin tools in name order
				// itself, so a move would be undone at once; say so instead of
				// doing nothing.
				if driveMenuOptionEnabled(driveMenuOptions, config.DriveMenuSortPluginsByHotkey) {
					vtui.ShowMessageOn(menu, i18n.Msg("DriveLink.ErrorTitle"), i18n.Msg("Drive.ToolsSortedByName"), []string{"&Ok"})
					return true
				}
				delta := 1
				if e.VirtualKeyCode == vtinput.VK_UP {
					delta = -1
				}
				shown := make([]string, 0, len(toolRows))
				for row := 0; row < menu.GetItemCount(); row++ {
					if k, isTool := toolRows[row]; isTool {
						shown = append(shown, k)
					}
				}
				pos := menu.SelectPos
				if moved, err := moveDriveToolInFile(shown, key, delta); err != nil {
					vtui.ShowMessageOn(menu, i18n.Msg("DriveLink.ErrorTitle"), fmt.Sprintf(i18n.Msg("DriveLink.SaveError"), err), []string{"&Ok"})
				} else if moved {
					moving = true
					vtui.FrameManager.PostTask(func() {
						menu.Close()
						pf.showDriveMenuAt(panelIdx, pos+delta)
					})
				}
				return true
			}
		}
		// Shift+Up and Shift+Down move the link under the cursor one place up
		// or down, and the new order is saved (#1148).
		if isDriveMenuMoveKey(e) {
			if index, ok := driveBookmarkRows[menu.SelectPos]; ok {
				delta := 1
				if e.VirtualKeyCode == vtinput.VK_UP {
					delta = -1
				}
				pos := menu.SelectPos
				if moved, err := moveDriveBookmarkInFile(index, delta); err != nil {
					vtui.ShowMessageOn(menu, i18n.Msg("DriveLink.ErrorTitle"), fmt.Sprintf(i18n.Msg("DriveLink.SaveError"), err), []string{"&Ok"})
				} else if moved {
					moving = true
					vtui.FrameManager.PostTask(func() {
						menu.Close()
						pf.showDriveMenuAt(panelIdx, pos+delta)
					})
				}
				return true
			}
		}
		// Shift+Up and Shift+Down move the folder bookmark under the cursor
		// one place up or down among the listed ones, and the new order is
		// saved (#1148).
		if isDriveMenuMoveKey(e) {
			if slot, ok := bookmarkRows[menu.SelectPos]; ok {
				delta := 1
				if e.VirtualKeyCode == vtinput.VK_UP {
					delta = -1
				}
				pos := menu.SelectPos
				if moved, err := moveBookmarkSlotInFile(slot, delta); err != nil {
					vtui.ShowMessageOn(menu, i18n.Msg("Bookmarks.Title"), fmt.Sprintf(i18n.Msg("Bookmarks.SaveError"), err), []string{"&Ok"})
				} else if moved {
					moving = true
					vtui.FrameManager.PostTask(func() {
						menu.Close()
						pf.showDriveMenuAt(panelIdx, pos+delta)
					})
				}
				return true
			}
		}
		if e.KeyDown && e.ControlKeyState&(vtinput.LeftCtrlPressed|vtinput.RightCtrlPressed|
			vtinput.LeftAltPressed|vtinput.RightAltPressed|vtinput.ShiftPressed) == 0 {
			pos := menu.SelectPos
			driveBookmarkIndex, onDriveBookmark := driveBookmarkRows[pos]
			slot, onBookmark := bookmarkRows[pos]
			mountIndex, onMount := mountRows[pos]
			reopen := func() { pf.showDriveMenuAt(panelIdx, pos) }

			switch e.VirtualKeyCode {
			case vtinput.VK_F9:
				// Far uses F9 for the drive-menu options dialog. Consume it
				// here so the global F9 main-menu action never sees it.
				pf.openDriveMenuTools(panelIdx, menu)
				return true
			case vtinput.VK_F4:
				if onDriveBookmark {
					pf.openDriveBookmarkEditor(panelIdx, menu, driveBookmarks, driveBookmarkIndex, reopen)
					return true
				}
				if onBookmark {
					menu.Close()
					vtui.FrameManager.PostTask(func() { ShowBookmarksDialogAt(pf, slot, reopen) })
					return true
				}
				if actionName, ok := driveHotkeyRows[pos]; ok {
					label := driveHotkeyLabels[pos]
					if label == "" {
						label = menu.Items[pos].Text
					}
					assignPluginHotkey(actionName, label, func() {
						menu.Close()
						vtui.FrameManager.PostTask(reopen)
					})
					return true
				}
			case vtinput.VK_DELETE:
				if onDriveBookmark {
					pf.deleteDriveBookmark(menu, driveBookmarks, driveBookmarkIndex, reopen)
					return true
				}
				if onBookmark {
					pf.clearBookmarkSlot(slot, menu, reopen)
					return true
				}
				if onMount {
					pf.unmountDriveMenuEntry(platformDrives[mountIndex], menu, reopen)
					return true
				}
				if target, ok := ejectTargets[ejectRows[pos]]; ok && plughost.DriveEjectProvider() != nil {
					target.Eject(pf, func() func() {
						frames := vtui.FrameManager
						if menu.IsDone() || !hasDriveMenu(frames.GetActiveFrames(frames.ActiveIdx), menu) {
							return nil
						}
						menu.Close()
						return reopen
					})
					return true
				}
			}

			// Chords and non-Latin keys cannot be represented by VMenu's
			// ampersand accelerator. Match them against the same Far-style
			// spelling captured by the editor.
			key := keymap.EventToHotkeyString(e)
			for row := 0; row < len(menu.Items); row++ {
				index, ok := driveBookmarkRows[row]
				if !ok {
					continue
				}
				if index < len(driveBookmarks) && DriveBookmarkKeyMatches(driveBookmarks[index], key) {
					menu.SetSelectPos(row)
					menu.ProcessKey(&vtinput.InputEvent{Type: vtinput.KeyEventType, KeyDown: true, VirtualKeyCode: vtinput.VK_RETURN})
					return true
				}
			}
		}

		// Explicit F4 assignments are menu-local accelerators. Handle them
		// before VMenu's own ampersand scan so an intentional assignment wins
		// over a built-in drive-letter marker with the same character.
		if e.KeyDown {
			key := keymap.EventToHotkeyString(e)
			if IsPluginMenuHotkey(key) {
				for row, actionName := range driveHotkeyRows {
					if strings.EqualFold(PluginActionConfiguredKey(actionName), key) {
						menu.SetSelectPos(row)
						menu.ProcessKey(&vtinput.InputEvent{Type: vtinput.KeyEventType, KeyDown: true, VirtualKeyCode: vtinput.VK_RETURN})
						return true
					}
				}
			}
		}

		var targetIndex = -1
		if e.VirtualKeyCode == vtinput.VK_OEM_2 { // Клавиша /?
			for i, item := range menu.Items {
				if strings.Contains(item.Text, "/") {
					targetIndex = i
					break
				}
			}
		} else if e.VirtualKeyCode == vtinput.VK_OEM_3 { // Клавиша ~` (ё)
			for i, item := range menu.Items {
				if strings.Contains(item.Text, "~") {
					targetIndex = i
					break
				}
			}
		}

		if targetIndex != -1 {
			menu.SetSelectPos(targetIndex)
			// Симулируем Enter
			menu.ProcessKey(&vtinput.InputEvent{Type: vtinput.KeyEventType, KeyDown: true, VirtualKeyCode: vtinput.VK_RETURN})
			return true
		}
		return false
	}

	menu.SetSelectPos(selectPos)

	// The box is as wide as the Drive, Tools and Links rows with one blank
	// after the longest; the bookmark paths are cut to it instead of
	// widening it (f4#1148).
	w, h := driveMenuBoxWidth(menu.Items, bookmarkRows, i18n.Msg("Drive.Title"), i18n.Msg("Drive.BottomHint")), menu.GetItemCount()+2
	if pf.LastW > 0 && w > pf.LastW-4 {
		w = pf.LastW - 4
	}
	for row, slot := range bookmarkRows {
		menu.Items[row].Text = driveMenuBookmarkText(slot, bookmarkPaths[row], w-driveMenuBoxChrome-2)
	}
	if pf.LastH > 0 && h > pf.LastH-2 {
		h = pf.LastH - 2
	}

	y := (pf.LastH - h) / 2
	x := pf.LastW/4 - w/2
	if panelIdx != 0 {
		x = pf.LastW*3/4 - w/2
	}
	if x+w > pf.LastW {
		x = pf.LastW - w
	}
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	menu.SetPosition(x, y, x+w-1, y+h-1)

	menu.OnAction = func(idx int) {
		menu.Close()
		fsp, ok := pf.Panels[panelIdx].(*FileSystemPanel)
		if !ok {
			return
		}

		if action, ok := menu.Items[idx].UserData.(func(*FileSystemPanel)); ok {
			pf.RevealPanel(panelIdx)
			action(fsp)
		}
	}
	vtui.FrameManager.Push(&DriveMenuFrame{VMenu: menu, bottomHint: i18n.Msg("Drive.BottomHint")})
	pf.watchDriveList(panelIdx, menu, driveSignature)
	watchDriveEjectTargets(menu, len(ejectRows) > 0, func(targets map[string]vfs.DriveEjectTarget) {
		ejectTargets = targets
	})
}

// clearBookmarkSlot empties one slot straight from the drive menu, which
// is what Del does there in far2l (panels/panel.cpp:594), then reopens
// the menu so the row is gone. The table is re-read first: another
// instance may have rewritten the file since the menu was built.
func (pf *PanelsFrame) clearBookmarkSlot(slot int, menu *vtui.VMenu, reopen func()) {
	File := BookmarksFilePath()
	set, err := LoadBookmarks(File)
	if err != nil {
		vtui.DebugLog("BOOKMARKS: load %q failed: %v", File, err)
		return
	}
	if slot < 0 || slot >= len(set) || set[slot].IsEmpty() {
		return
	}
	// Asked first, as Del on a link is (f4#1148).
	question := fmt.Sprintf(i18n.Msg("Bookmarks.DeleteQuestion"), slot, set[slot].Path)
	vtui.ShowMessageOn(menu, i18n.Msg("Bookmarks.DeleteTitle"), question, []string{"&Delete", i18n.Msg("DriveLink.Cancel")}).OnResult = func(choice int) {
		if choice != 0 {
			return
		}
		current, err := LoadBookmarks(File)
		if err != nil {
			vtui.DebugLog("BOOKMARKS: load %q failed: %v", File, err)
			return
		}
		current.DeleteAtSlot(slot)
		if err := SaveBookmarks(File, current); err != nil {
			vtui.DebugLog("BOOKMARKS: save %q failed: %v", File, err)
			return
		}
		menu.Close()
		vtui.FrameManager.PostTask(reopen)
	}
}

// unmountDriveMenuEntry runs Del on a live mount-point row (f4#415): it
// detaches drv.UnmountDevice from drv.InfoPath via vfs.UnmountDevice, then
// reopens the menu so the row is gone once /proc/mounts no longer lists it.
// The unmount itself can block (udisksctl, or a round trip through the sudo
// dispatcher), so it runs off the UI goroutine the way any other blocking
// VFS call would; only the menu-close/reopen and the failure dialog post
// back to it.
func (pf *PanelsFrame) unmountDriveMenuEntry(drv sysinfo.DriveEntry, menu *vtui.VMenu, reopen func()) {
	// vtui.FrameManager is read here, on the goroutine that starts the
	// background work, and only that captured value is used inside it: the
	// global itself is process-wide and tests swap it out between cases, so
	// a background reader that outlives its test would otherwise read the
	// next test's value (see frame_manager_capture_test.go).
	manager := vtui.FrameManager
	if manager == nil {
		return
	}
	device, mountPoint := drv.UnmountDevice, drv.InfoPath
	menu.Close()
	go func() {
		err := vfs.UnmountDevice(context.Background(), device, mountPoint)
		manager.PostTask(func() {
			if err == nil {
				reopen()
				return
			}
			vtui.DebugLog("DRIVE MENU: unmount %s (%s) failed: %v", mountPoint, device, err)
			dlg := vtui.ShowMessage(i18n.Msg("Drive.UnmountFailedTitle"),
				fmt.Sprintf(i18n.Msg("Drive.UnmountFailed"), mountPoint, err), []string{i18n.Msg("vtui.Ok")})
			dlg.IsWarning = true
			dlg.OnResult = func(int) { reopen() }
		})
	}()
}

func (pf *PanelsFrame) SwitchToVFS(fsp *FileSystemPanel, newVFS vfs.VFS) {
	if newVFS != nil {
		fsp.cancelProviderOpen()
		oldVFS := fsp.Vfs
		if temp, ok := newVFS.(*TempPanelVFS); ok {
			// Keep the source VFS alive as TempPanel's parent. This is what
			// makes Ctrl+PgUp return to the exact panel directory instead of
			// reopening it, and is also important for remote VFSes whose Close
			// tears down their session.
			if temp.parent == nil && oldVFS != nil {
				temp.setParent(oldVFS, fsp.GetRawSelectedName())
			}
		}
		keepOldVFS := false
		if temp, ok := newVFS.(*TempPanelVFS); ok {
			keepOldVFS = temp.parent != nil && fileops.SameVFSInstance(temp.parent, oldVFS)
		}
		if oldVFS != nil && !keepOldVFS {
			oldVFS.Close()
			pf.PtyMutex.Lock()
			if pty, ok := pf.RemotePtys[oldVFS]; ok {
				pty.Close()
				delete(pf.RemotePtys, oldVFS)
			}
			pf.PtyMutex.Unlock()
		}
		fsp.ProviderEntryName = ""
		fsp.Vfs = newVFS
		fsp.showCurrentVFSLoadingRows()
		fsp.ReadDirectory()
		pf.RefreshAll()
	}
}
func (pf *PanelsFrame) NavigateToBookmark(fsp *FileSystemPanel, bookmark Bookmark) bool {
	providerID, hasProvider := bookmarkPanelProviderID(bookmark)
	if !hasProvider {
		return pf.NavigateToPath(fsp, ExpandPathEnv(bookmark.Path))
	}
	// A panel-plugin bookmark: go to the directory it covered (when it kept
	// one), then open the plugin panel over it. A directory that is still
	// being mounted asynchronously has no panel to cover yet, so only the
	// directory is restored then.
	if fsp == nil {
		return false
	}
	moved := bookmark.Path == "" || pf.NavigateToPath(fsp, ExpandPathEnv(bookmark.Path))
	if fsp.ProviderOpenTask != nil {
		return moved
	}
	if moved {
		pf.openBookmarkPanelProvider(providerID, bookmark.PluginData)
	}
	return moved
}

// syncPassivePanel opens the active panel's directory in the passive panel,
// like mc's Alt+I (#892). It goes through NavigateToPath so archives, remote
// and provider paths take the same route as folder history and bookmarks.
func (pf *PanelsFrame) SyncPassivePanel() bool {
	src := pf.GetActivePanel()
	dst := pf.GetInactivePanel()
	if src == nil || dst == nil || IsAIPanel(src) || IsAIPanel(dst) {
		return false
	}
	target := src.PersistentPath()
	if target == "" || SameFolderHistoryPath(target, dst.PersistentPath()) {
		return false
	}
	return pf.NavigateToPath(dst, target)
}

func (pf *PanelsFrame) NavigateToPath(fsp *FileSystemPanel, targetPath string) bool {
	var refused error
	if pf.navigateToPath(fsp, targetPath, &refused) {
		return true
	}
	if refused == nil {
		return false
	}
	// The target is a directory the host will not list (#814). Nothing moved;
	// report it the way Enter on that folder does. The change counts as
	// handled, so a typed "cd" is not passed on to the shell.
	fsp.reportNotListableDirectory(refused)
	return true
}

// navigateToPath is NavigateToPath without reporting. When it returns false
// and a route failed only because the target directory cannot be listed, that
// refusal is stored in *refused.
func (pf *PanelsFrame) navigateToPath(fsp *FileSystemPanel, targetPath string, refused *error) bool {
	if targetPath == "" {
		return false
	}
	targetPath = smbTargetFor(fsp.Vfs, targetPath)
	// An explicit command/history navigation supersedes a provider mount that
	// has not installed its child VFS yet.
	providerOpenCanceled := fsp.ProviderOpenTask != nil
	fsp.cancelProviderOpen()

	// 1. Handle "cd .." at the root of a nested VFS (e.g. escaping an archive)
	if targetPath == ".." && fsp.Vfs.IsAtRoot() && fsp.Vfs.ParentVFS() != nil {
		parent := fsp.Vfs.ParentVFS()
		oldPath := fsp.Vfs.GetPath()
		parentSelection := ""
		if temp, ok := fsp.Vfs.(*TempPanelVFS); ok {
			parentSelection = temp.parentSelection
		}

		_ = fsp.Vfs.Close()
		pf.PtyMutex.Lock()
		if pty, ok := pf.RemotePtys[fsp.Vfs]; ok {
			pty.Close()
			delete(pf.RemotePtys, fsp.Vfs)
		}
		pf.PtyMutex.Unlock()

		fsp.Vfs = parent
		fsp.showCurrentVFSLoadingRows()
		if parentSelection != "" {
			fsp.PendingSelection = parentSelection
		} else if fsp.ProviderEntryName != "" {
			fsp.PendingSelection = fsp.ProviderEntryName
			fsp.ProviderEntryName = ""
		} else {
			fsp.PendingSelection = fsp.Vfs.Base(oldPath)
		}
		fsp.ReadDirectory()
		return true
	}

	// A provider-owned visual path (for example Account:\Folder) must be
	// restored before OS path probing. This keeps bookmarks and folder history
	// entirely user-facing while allowing the provider to translate the path to
	// its internal object identity in the asynchronous Open call.
	if fsp.Vfs.IsAbs(targetPath) {
		if err := fsp.SetKnownDirectoryPath(targetPath); err == nil {
			fsp.PendingSelection = ".."
			fsp.ReadDirectory()
			return true
		} else {
			noteNotListableDirectory(refused, err)
		}
	}
	if provider := vfs.FindStandaloneProvider(context.Background(), fsp.Vfs, targetPath); provider != nil {
		sourceVFS := fsp.Vfs
		return fsp.openVFSAsync(
			targetPath,
			func(ctx context.Context) (vfs.VFS, error) {
				return provider.Open(ctx, sourceVFS, targetPath)
			},
			func(newVFS vfs.VFS) { pf.SwitchToVFS(fsp, newVFS) },
			func(err error) {
				if isArchiveProvider(provider) {
					vtui.ShowMessage(" Open Error ", fmt.Sprintf("Failed to open %s:\n%v", targetPath, err), []string{"&Ok"})
				} else {
					vtui.ShowMessage(" Connection Error ", fmt.Sprintf("Failed to open %s:\n%v", targetPath, err), []string{"&Ok"})
				}
			},
		)
	}

	// 2. Handle absolute paths. It could be an OS path, or a path deep inside an archive.
	//
	// hostpath.IsAbs/VolumeName and hostfs.Stat, not the raw filepath/os
	// calls: in posix personality (WINE.md §18.6, "cd /tmp") a path like
	// "/tmp" is exactly what filepath.IsAbs on GOOS=windows says it is
	// not -- it requires a drive letter or UNC prefix -- so this whole
	// branch was never reached for a real POSIX absolute path, and even a
	// relaxed IsAbs alone would not have been enough: bare os.Stat still
	// asks Win32 to resolve "/tmp" against the current drive, not the
	// host's real root. hostpath/hostfs already carry that distinction
	// for OSVFS.SetPath (vfs/os_vfs.go); reduce to the exact same
	// filepath/os call as before in every other personality.
	if hostpath.IsAbs(targetPath) || hostpath.VolumeName(targetPath) != "" {
		// First, check if it's a regular OS directory
		st, err := hostfs.Stat(targetPath)
		if err == nil && st.IsDir() {
			newVfs := vfs.NewOSVFS(targetPath)
			if err := newVfs.SetPath(targetPath); err == nil {
				fsp.PendingSelection = ".."
				pf.SwitchToVFS(fsp, newVfs)
				return true
			} else {
				noteNotListableDirectory(refused, err)
			}
		}

		// If Stat failed with permission denied on a Windows junction (e.g. "Documents and Settings"),
		// still try SetPath — it may resolve the target via Readlink.
		if err != nil && runtime.GOOS == "windows" && os.IsPermission(err) {
			newVfs := vfs.NewOSVFS(targetPath)
			if err := newVfs.SetPath(targetPath); err == nil {
				fsp.PendingSelection = ".."
				pf.SwitchToVFS(fsp, newVfs)
				return true
			} else {
				noteNotListableDirectory(refused, err)
			}
		}

		// If it is a file, it could be an archive itself!
		if err == nil && !st.IsDir() {
			osvfs := vfs.NewOSVFS(filepath.Dir(targetPath))
			if provider := vfs.FindProvider(context.Background(), osvfs, targetPath); provider != nil {
				arcVFS, err := provider.Open(context.Background(), osvfs, targetPath)
				if err == nil {
					if err := arcVFS.SetPath(targetPath); err == nil {
						pf.SwitchToVFS(fsp, arcVFS)
						return true
					}
					arcVFS.Close()
				}
			}
		}

		// It might be a path inside an archive. Walk up the path to find the archive file.
		current := targetPath
		for {
			parentDir := filepath.Dir(current)
			if parentDir == current || parentDir == "." || parentDir == string(filepath.Separator) || parentDir == "" {
				break
			}
			// Windows root check
			if len(current) == 3 && current[1] == ':' && current[2] == '\\' {
				break
			}
			current = parentDir

			st, err := hostfs.Stat(current)
			if err == nil {
				if !st.IsDir() {
					// We found a file, maybe it's an archive!
					osvfs := vfs.NewOSVFS(filepath.Dir(current))
					if provider := vfs.FindProvider(context.Background(), osvfs, current); provider != nil {
						arcVFS, err := provider.Open(context.Background(), osvfs, current)
						if err == nil {
							// Successfully opened the archive, now try to set the internal path
							if err := arcVFS.SetPath(targetPath); err == nil {
								pf.SwitchToVFS(fsp, arcVFS)
								return true
							}
							arcVFS.Close()
						}
					}
				}
				break // We found something that exists, but if it wasn't a valid archive, the subpath is invalid.
			}
		}
	}

	// 3. Persistent virtual-file-system URIs are opened through the provider
	// registered during synchronous built-in plugin initialization. Opening is
	// asynchronous, but a recognized URI counts as accepted immediately so a
	// caller never feeds it to the current OS VFS as a fallback path.
	if provider := vfs.FindURIProvider(targetPath); provider != nil {
		sourceVFS := fsp.Vfs
		return fsp.openVFSAsync(
			targetPath,
			func(ctx context.Context) (vfs.VFS, error) {
				return provider.OpenURI(ctx, sourceVFS, targetPath)
			},
			func(newVFS vfs.VFS) {
				pf.SwitchToVFS(fsp, newVFS)
			},
			func(err error) {
				vtui.ShowMessage(" Connection Error ", fmt.Sprintf("Failed to open %s:\n%v", targetPath, err), []string{"&Ok"})
			},
		)
	}
	if vfs.IsURIPath(targetPath) && !fsp.Vfs.IsAbs(targetPath) {
		// The URI is syntactically valid but its plugin is unavailable. Do not
		// let SetPath reinterpret it as a relative path in the current VFS.
		if providerOpenCanceled {
			fsp.IsLoading = false
			fsp.StopLoadingAnimation()
			fsp.updateTitle(nil)
			vtui.FrameManager.Redraw()
		}
		return false
	}

	// 4. Change path on the current VFS. Remote VFSes may take the optimistic,
	// no-I/O route here; ReadDirectory validates the target in the background
	// while a cached view can become interactive immediately.
	if err := fsp.SetKnownDirectoryPath(targetPath); err == nil {
		fsp.PendingSelection = ".."
		fsp.ReadDirectory()
		return true
	} else {
		noteNotListableDirectory(refused, err)
	}

	if providerOpenCanceled {
		// No replacement VFS/read was started, so restore the manager panel's
		// loading state after superseding its pending provider transition.
		fsp.IsLoading = false
		fsp.StopLoadingAnimation()
		fsp.updateTitle(nil)
		vtui.FrameManager.Redraw()
	}
	return false
}

func SameFolderHistoryPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	uriA, aIsURI := fileops.NormalizedURIIdentity(a)
	uriB, bIsURI := fileops.NormalizedURIIdentity(b)
	if aIsURI || bIsURI {
		return aIsURI && bIsURI && uriA == uriB
	}
	isVisualVirtual := func(value string) bool {
		colon := strings.IndexByte(value, ':')
		return colon > 1 && len(value) > colon+1 && (value[colon+1] == '/' || value[colon+1] == '\\')
	}
	if isVisualVirtual(a) || isVisualVirtual(b) {
		if !isVisualVirtual(a) || !isVisualVirtual(b) {
			return false
		}
		normalize := func(value string) string {
			return nativeVisualCachePath(value)
		}
		return normalize(a) == normalize(b)
	}
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	// WINE.md §18.2, "регистр в сравнениях": posix personality means a real
	// POSIX filesystem underneath, read through hostfs/libwinescape, not
	// Win32 -- case-sensitive like the Linux build, not like native Windows.
	if runtime.GOOS == "windows" && !hostmode.Posix() {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// folderHistoryStep resolves a move in newest-first provider storage.
// direction < 0 means Back (towards older entries), direction > 0 means
// Forward (towards newer entries).
func FolderHistoryStep(history []string, current string, pos, direction int) (int, string, bool) {
	if len(history) == 0 || direction == 0 {
		return pos, "", false
	}
	if pos < 0 || pos >= len(history) || !SameFolderHistoryPath(history[pos], current) {
		pos = -1
		for i, path := range history {
			if SameFolderHistoryPath(path, current) {
				pos = i
				break
			}
		}
	}

	target := pos - 1
	if direction < 0 {
		target = pos + 1
		if pos == -1 {
			target = 0
		}
	} else if pos == -1 {
		return pos, "", false
	}
	if target < 0 || target >= len(history) {
		return pos, "", false
	}
	return target, history[target], true
}

func (pf *PanelsFrame) folderHistoryPanelIndex(fsp *FileSystemPanel) int {
	for i, panel := range pf.Panels {
		if panelFSP, ok := panel.(*FileSystemPanel); ok && panelFSP == fsp {
			return i
		}
	}
	return pf.ActiveIdx
}

// navigateAvailableFolderHistory tries history entries in storage-index order
// until one can actually be opened. A positive step walks towards older MRU
// entries; a negative step walks towards newer entries.
func (pf *PanelsFrame) NavigateAvailableFolderHistory(fsp *FileSystemPanel, history []string, startPos, step int) bool {
	if step == 0 {
		return false
	}
	for pos := startPos; pos >= 0 && pos < len(history); pos += step {
		path := history[pos]
		if fsp == nil || path == "" {
			continue
		}
		fsp.ExitFastFind()
		fsp.SuppressNextFolderHistory(path)
		// An entry whose directory the host will not list cannot be opened
		// either (#814): skip it like any other unavailable entry instead of
		// stopping the walk on an error message.
		if !pf.navigateToPath(fsp, path, nil) {
			fsp.clearFolderHistorySuppression()
			continue
		}
		idx := pf.folderHistoryPanelIndex(fsp)
		if fsp.ProviderOpenTask != nil && SameFolderHistoryPath(fsp.ProviderOpenTarget, path) {
			historySnapshot := append([]string(nil), history...)
			pendingPos := pos
			fsp.providerOpenResult = func(success bool) bool {
				if success {
					if idx >= 0 && idx < len(pf.FolderHistoryPos) {
						pf.FolderHistoryPos[idx] = pendingPos
					}
					return false
				}
				fsp.clearFolderHistorySuppression()
				return pf.NavigateAvailableFolderHistory(fsp, historySnapshot, pendingPos+step, step)
			}
			return true
		}
		if idx >= 0 && idx < len(pf.FolderHistoryPos) {
			pf.FolderHistoryPos[idx] = pos
		}
		return true
	}
	return false
}

// NavigateOpenPluginHistoryEntry resolves a panel-plugin-owned folder-history
// entry (f4#262, see vfs.HistoryPathProvider): it looks only at this frame's
// two panels for one whose VFS is already a live session of vfsType and
// accepts ref, and if so switches focus to it. It never opens a new
// connection or reconnects — an entry whose session is not open on either
// panel is simply reported as unreachable, the same "skip it, do not
// surprise the user" choice NavigateAvailableFolderHistory makes for an
// ordinary entry it cannot open (#814).
func (pf *PanelsFrame) NavigateOpenPluginHistoryEntry(vfsType, ref string) bool {
	if vfsType == "" || ref == "" {
		return false
	}
	for idx, candidate := range pf.Panels {
		fsp, ok := candidate.(*FileSystemPanel)
		if !ok || fsp == nil || fsp.Vfs == nil {
			continue
		}
		if fmt.Sprintf("%T", fsp.Vfs) != vfsType {
			continue
		}
		provider, ok := fsp.Vfs.(vfs.HistoryPathProvider)
		if !ok || !provider.NavigateHistoryEntry(ref) {
			continue
		}
		pf.ActiveIdx = idx
		fsp.PendingSelection = ".."
		fsp.ReadDirectory()
		return true
	}
	return false
}

func (pf *PanelsFrame) MoveFolderHistory(fsp *FileSystemPanel, direction int) bool {
	if fsp == nil || vtui.GlobalHistoryProvider == nil {
		return false
	}
	history := vtui.GlobalHistoryProvider.LoadHistory("folders")
	idx := pf.folderHistoryPanelIndex(fsp)
	pos := -1
	if idx >= 0 && idx < len(pf.FolderHistoryPos) {
		pos = pf.FolderHistoryPos[idx]
	}
	// During a cache-first cross-provider restore, the panel already presents
	// providerOpenTarget while the source VFS remains installed until the
	// asynchronous mount succeeds. History must follow the presented/persisted
	// location; using the source VFS here skips that source entry on Alt+Left.
	current := fsp.PersistentPath()
	TargetPos, _, ok := FolderHistoryStep(history, current, pos, direction)
	if !ok {
		return false
	}
	step := -1
	if direction < 0 {
		step = 1
	}
	return pf.NavigateAvailableFolderHistory(fsp, history, TargetPos, step)
}

// parseDirChangeCommand recognizes the directory-change commands the command
// line intercepts itself rather than handing to the shell: "cd <path>",
// "chdir <path>", "cd /d <path>" (Windows), "cd..", "cd\\", "cd/", a bare
// "cd" (the home directory, outside Windows) and bare
// drive letters ("C:", "D:\\") on Windows. It returns the target path with
// surrounding quotes removed. The user menu uses the same test so that a
// "cd" line inside a multi-command menu item moves the panel exactly like a
// "cd" typed on the command line.
func parseDirChangeCommand(trimmedCmd string) (targetPath string, ok bool) {
	lowerCmd := strings.ToLower(trimmedCmd)
	windowsShell := terminal.WindowsShellSyntax()

	// Drive letter changes (e.g., "C:", "D:\") on Windows
	if windowsShell && len(trimmedCmd) >= 2 && len(trimmedCmd) <= 3 && trimmedCmd[1] == ':' {
		if lowerCmd[0] >= 'a' && lowerCmd[0] <= 'z' {
			targetPath = trimmedCmd
			if len(trimmedCmd) == 2 {
				targetPath += string(os.PathSeparator)
			}
			return targetPath, true
		}
		return "", false
	}

	if strings.HasPrefix(lowerCmd, "cd ") || strings.HasPrefix(lowerCmd, "chdir ") || (windowsShell && strings.HasPrefix(lowerCmd, "cd /d ")) {
		prefixLen := 3
		if windowsShell && strings.HasPrefix(lowerCmd, "cd /d ") {
			prefixLen = 6
		} else if strings.HasPrefix(lowerCmd, "chdir ") {
			prefixLen = 6
		}
		targetPath = strings.TrimSpace(trimmedCmd[prefixLen:])
		// Remove quotes if user typed: cd "C:\My Folder" or cd '/tmp/a b',
		// with or without the separator the path hotkeys append after the
		// closing quote: cd "C:\My Folder"\ or cd '/tmp/a b'/.
		targetPath = stripDirChangeQuotes(targetPath)
		return targetPath, true
	}
	if lowerCmd == "cd.." || lowerCmd == "cd .." {
		return "..", true
	}
	// A bare "cd" in a Unix shell goes to the home directory, as "cd ~" does
	// (f4#1980); the panel has to follow it. cmd.exe only prints the current
	// directory for it, so there it stays the shell's.
	if lowerCmd == "cd" && !windowsShell {
		return "~", true
	}
	if lowerCmd == "cd/" || (windowsShell && lowerCmd == "cd\\") {
		return string(os.PathSeparator), true
	}
	return "", false
}

// stripDirChangeQuotes removes the quotes around a "cd" argument. A single
// separator may follow the closing quote — the path hotkeys append one
// outside the quotes, so cd "C:\My Folder"\ and cd '/tmp/a b'/ both land
// here — and anything else after the closing quote is left untouched for the
// shell to reject.
func stripDirChangeQuotes(path string) string {
	if len(path) < 2 || (path[0] != '"' && path[0] != '\'') {
		return path
	}
	quote := path[0]
	rest := path[1:]
	if rest[len(rest)-1] == quote {
		return unquoteDirChange(rest[:len(rest)-1], quote)
	}
	end := strings.IndexByte(rest, quote)
	if end < 0 {
		return path
	}
	trailer := rest[end+1:]
	if trailer != "/" && trailer != `\` {
		return path
	}
	return unquoteDirChange(rest[:end], quote) + trailer
}

func unquoteDirChange(body string, quote byte) string {
	if quote == '\'' {
		return strings.ReplaceAll(body, `'\''`, "'")
	}
	return body
}

// parsePlainEditCommand recognizes the file-opening form of the edit:
// command. The edit:<< capture form is handled before this helper, but it is
// excluded here as well so the two forms cannot drift into one another.
func parsePlainEditCommand(trimmedCmd string) (path string, ok bool) {
	const prefix = "edit:"
	trimmedCmd = strings.TrimSpace(trimmedCmd)
	if len(trimmedCmd) <= len(prefix) || !strings.EqualFold(trimmedCmd[:len(prefix)], prefix) {
		return "", false
	}

	path = strings.TrimSpace(trimmedCmd[len(prefix):])
	if path == "" || strings.HasPrefix(path, "<<") {
		return "", false
	}
	return path, true
}

func ExpandPathEnv(s string) string {
	s = expandEnvironmentVariables(s)
	if s != "~" && (len(s) <= 1 || s[0] != '~' || (s[1] != '/' && s[1] != '\\')) {
		return s
	}
	home, err := hostmode.UserHomeDir()
	if err != nil || home == "" {
		return s
	}
	if s == "~" {
		return home
	}
	return filepath.Join(home, s[2:])
}

func expandEnvironmentVariables(s string) string {
	var buf strings.Builder
	for i := 0; i < len(s); {
		switch s[i] {
		case '$':
			start, end := i+1, i+1
			if start < len(s) && s[start] == '{' {
				start++
				if close := strings.IndexByte(s[start:], '}'); close >= 0 {
					end = start + close
					if end > start {
						if value, ok := os.LookupEnv(s[start:end]); ok {
							buf.WriteString(value)
						} else {
							buf.WriteString(s[i : end+1])
						}
						i = end + 1
						continue
					}
				}
			} else {
				for end < len(s) && isEnvironmentVariableChar(s[end]) {
					end++
				}
				if end > start {
					if value, ok := os.LookupEnv(s[start:end]); ok {
						buf.WriteString(value)
					} else {
						buf.WriteString(s[i:end])
					}
					i = end
					continue
				}
			}
		case '%':
			if close := strings.IndexByte(s[i+1:], '%'); close > 0 {
				end := i + close + 1
				if value, ok := os.LookupEnv(s[i+1 : end]); ok {
					buf.WriteString(value)
				} else {
					buf.WriteString(s[i : end+1])
				}
				i = end + 1
				continue
			}
		}
		buf.WriteByte(s[i])
		i++
	}
	return buf.String()
}

func isEnvironmentVariableChar(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// smbTargetFor turns a UNC-style name typed on a system without native UNC
// paths (\\host\share, or //host/share on the local file system when no such
// local path exists) into the smb:// URI the SMB provider opens (f4#1702,
// part 3). Anything else is returned unchanged, and so is every name when no
// SMB provider is registered (the lite build).
func smbTargetFor(cur vfs.VFS, target string) string {
	if runtime.GOOS == "windows" || vfs.FindURIProvider("smb://") == nil {
		return target
	}
	_, local := cur.(*vfs.OSVFS)
	allowSlashes := false
	if local && strings.HasPrefix(target, "//") {
		_, err := hostfs.Stat(target)
		allowSlashes = err != nil
	}
	if uri, ok := vfs.UNCToSMBURI(target, allowSlashes); ok {
		return uri
	}
	return target
}

// swapPanelSizes keeps each panel's size when Ctrl+U swaps the panels, as
// far2l does: the split moves to the other side of the middle and the two
// height decrements trade places (f4#1901). The new sizes are the ones saved.
func (pf *PanelsFrame) swapPanelSizes() {
	if pf.WidthDecrement == 0 && pf.LeftHeightDecrement == pf.RightHeightDecrement {
		return
	}
	pf.WidthDecrement = -pf.WidthDecrement
	pf.LeftHeightDecrement, pf.RightHeightDecrement = pf.RightHeightDecrement, pf.LeftHeightDecrement
	config.App.WidthDecrement = pf.WidthDecrement
	config.App.LeftHeightDecrement = pf.LeftHeightDecrement
	config.App.RightHeightDecrement = pf.RightHeightDecrement
	config.RequestSaveConfig()
}

// isDriveMenuMoveKey is Shift+Up or Shift+Down, which move the tool or the
// link under the cursor of the drive menu; the bookmark dialog moves its rows
// with the same keys (mitek1977-coder, f4#1148).
func isDriveMenuMoveKey(e *vtinput.InputEvent) bool {
	return e.KeyDown && (e.VirtualKeyCode == vtinput.VK_UP || e.VirtualKeyCode == vtinput.VK_DOWN) &&
		e.ControlKeyState&vtinput.ShiftPressed != 0 &&
		e.ControlKeyState&(vtinput.LeftCtrlPressed|vtinput.RightCtrlPressed|vtinput.LeftAltPressed|vtinput.RightAltPressed) == 0
}

// maskCharFallbackApplies reports whether a '+', '-' or '*' character on an
// empty command line may select by mask by its character alone. Terminals
// that report the physical key (X11, kitty, win32-input, GUI) send the gray
// numpad keys as VK_ADD/VK_SUBTRACT/VK_MULTIPLY, which are bound to the
// actions; the same character from the main keyboard carries another virtual
// key and belongs to the command line. Only events of the legacy character
// parser, or without any virtual key, take the character path (f4#1989).
func maskCharFallbackApplies(e *vtinput.InputEvent) bool {
	if e.IsLegacy || e.VirtualKeyCode == 0 {
		return true
	}
	switch e.VirtualKeyCode {
	case vtinput.VK_ADD, vtinput.VK_SUBTRACT, vtinput.VK_MULTIPLY:
		return true
	}
	return false
}
