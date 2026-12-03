//go:build windows

package vfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	registryVFSRoot          = "registry://"
	registryDefaultValueName = "(Default)"
)

type registryHive struct {
	name string
	key  registry.Key
}

var registryHives = []registryHive{
	{name: "HKEY_CLASSES_ROOT", key: registry.CLASSES_ROOT},
	{name: "HKEY_CURRENT_USER", key: registry.CURRENT_USER},
	{name: "HKEY_LOCAL_MACHINE", key: registry.LOCAL_MACHINE},
	{name: "HKEY_USERS", key: registry.USERS},
	{name: "HKEY_CURRENT_CONFIG", key: registry.CURRENT_CONFIG},
}

// RegistryVFS exposes the Windows registry as a virtual filesystem. Registry
// keys are directories and registry values are virtual text files. Reads
// always open keys with registry.READ only. Part 2 of f4#242 adds editing an
// existing value's data through the standard EditorView's Save: Create
// re-opens just the parent key with the narrower registry.SET_VALUE access
// for that one write. Keys and values can still not be created, renamed or
// removed — MkDir, Remove and Rename keep refusing every call, and Create
// refuses a path whose value does not already exist. This keeps the
// destructive surface to exactly what f4#242 asked for ("modifying registry
// values"), not to registry structure changes.
type RegistryVFS struct {
	currentPath string
}

func NewRegistryVFS() *RegistryVFS {
	return &RegistryVFS{currentPath: registryVFSRoot}
}

func (v *RegistryVFS) GetPath() string { return v.currentPath }

// OpenInRegedit shows the key this panel currently displays in Regedit.
func (v *RegistryVFS) OpenInRegedit() error {
	return v.OpenInRegeditAt(v.currentPath)
}

// OpenInRegeditAt shows path in Regedit: that key when path names one, or the
// key that holds it when path names a value, with the value selected next to
// the key.
//
// Regedit reads its position only once, when it starts, from
// HKCU\Software\Microsoft\Windows\CurrentVersion\Applets\Regedit\LastKey, so a
// running editor ignores any change to that value. With no Regedit running,
// LastKey is recorded and Regedit is started with it; with one already
// running, the live window is steered through its own address bar instead
// (navigateRegedit). Both paths address the key by name only, so they behave
// the same on every UI language and need nothing injected into the editor.
func (v *RegistryVFS) OpenInRegeditAt(path string) error {
	keyPath, valueName, err := v.regeditTarget(path)
	if err != nil {
		return err
	}
	if err := setRegeditLastKey(keyPath); err != nil {
		return err
	}
	if hwnd := findRegeditWindow(); hwnd != 0 {
		if err := navigateRegedit(hwnd, keyPath); err != nil {
			return err
		}
		selectRegeditValue(hwnd, valueName)
		return nil
	}
	cmd := exec.Command("regedit.exe")
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting Regedit: %w", err)
	}
	if err := cmd.Process.Release(); err != nil {
		return fmt.Errorf("starting Regedit: %w", err)
	}
	if valueName == "" {
		return nil
	}
	// LastKey only places the editor on the key. A value has to be selected
	// once there is an editor showing that key, so a start that went through
	// the registry is completed here; an editor that never appears (a UAC
	// prompt behind f4) is left alone, since the key is already right.
	if hwnd := waitForRegeditWindow(); hwnd != 0 {
		if navigateRegedit(hwnd, keyPath) == nil {
			selectRegeditValue(hwnd, valueName)
		}
	}
	return nil
}

// regeditTarget returns the key path Regedit has to end up at for a VFS path,
// together with the value to select under that key, if any.
//
// A key is used as it is; a value, which the panel lists as a file next to the
// keys, sends the editor to the key that holds it, since Regedit can only be
// pointed at keys and selects the value inside one. The root, which has no key
// of its own, is rejected.
func (v *RegistryVFS) regeditTarget(path string) (string, string, error) {
	if path == "" {
		path = v.currentPath
	}
	segments, err := registryPathSegments(path)
	if err != nil {
		return "", "", err
	}
	if len(segments) == 0 {
		// Ctrl+J on the root asks for a key that does not exist: the root lists
		// the hives but is not one of them.
		return "", "", fmt.Errorf("registry: the registry root is not a key Regedit can show: %w", os.ErrInvalid)
	}
	if key, owned, keyErr := openRegistryKey(segments); keyErr == nil {
		if owned {
			_ = key.Close()
		}
		return strings.Join(segments, `\`), "", nil
	} else if !errors.Is(keyErr, os.ErrNotExist) {
		return "", "", keyErr
	}
	if len(segments) < 2 {
		return "", "", fmt.Errorf("registry: %s is not a key Regedit can show: %w", path, os.ErrInvalid)
	}
	return strings.Join(segments[:len(segments)-1], `\`), registryDisplayName(segments[len(segments)-1]), nil
}

// setRegeditLastKey records the key a freshly started Regedit opens at.
func setRegeditLastKey(keyPath string) error {
	key, _, err := registry.CreateKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Applets\Regedit`, registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("opening Regedit settings: %w", err)
	}
	if err := key.SetStringValue("LastKey", keyPath); err != nil {
		_ = key.Close()
		return fmt.Errorf("selecting registry key in Regedit: %w", err)
	}
	if err := key.Close(); err != nil {
		return fmt.Errorf("closing Regedit settings: %w", err)
	}
	return nil
}

// Window messages and controls of the Regedit side of the navigation.
const (
	regeditWindowClass     = "RegEdit_RegEdit"
	regeditAddressBarClass = "Edit"
	regeditValueListClass  = "SysListView32"

	regeditWMSetText = 0x000C
	regeditWMGetText = 0x000D
	regeditWMKeyDown = 0x0100
	regeditWMKeyUp   = 0x0101
	regeditWMChar    = 0x0102

	regeditVKReturn = 0x0D

	// The scan code and repeat count Regedit expects in the lParam of an Enter
	// key message; the address bar only acts on a press that looks real.
	regeditReturnDown = 0x001C0001
	regeditReturnUp   = 0xC01C0001

	// List view messages used to read Regedit's values pane. They carry no
	// structure and so survive the trip to another process, unlike
	// LVM_GETITEMTEXT and friends, which the system does not marshal.
	regeditLVMFirst        = 0x1000
	regeditLVMGetItemCount = regeditLVMFirst + 4
	regeditLVMGetNextItem  = regeditLVMFirst + 12
	regeditLVNISelected    = 0x0002

	// How long a navigation may take to show up in the address bar before it
	// is reported as refused, and how long an editor started by f4 may take to
	// appear with the value list of its key filled.
	regeditNavigateTimeout  = 2 * time.Second
	regeditNavigateInterval = 20 * time.Millisecond
	regeditLaunchTimeout    = 3 * time.Second
)

var (
	regeditUser32        = syscall.NewLazyDLL("user32.dll")
	regeditFindWindow    = regeditUser32.NewProc("FindWindowW")
	regeditFindWindowEx  = regeditUser32.NewProc("FindWindowExW")
	regeditSendMessage   = regeditUser32.NewProc("SendMessageW")
	regeditSetForeground = regeditUser32.NewProc("SetForegroundWindow")
	regeditSetFocus      = regeditUser32.NewProc("SetFocus")
	regeditAttachThread  = regeditUser32.NewProc("AttachThreadInput")
	regeditGetThreadID   = regeditUser32.NewProc("GetWindowThreadProcessId")
)

var regeditKernel32 = syscall.NewLazyDLL("kernel32.dll")
var regeditCurrentThread = regeditKernel32.NewProc("GetCurrentThreadId")

// findRegeditWindow returns the handle of the Regedit main window, or 0 when
// no Regedit is running.
func findRegeditWindow() windows.HWND {
	class, err := windows.UTF16PtrFromString(regeditWindowClass)
	if err != nil {
		return 0
	}
	hwnd, _, _ := regeditFindWindow.Call(uintptr(unsafe.Pointer(class)), 0)
	return windows.HWND(hwnd)
}

// navigateRegedit makes an already running Regedit select keyPath by typing it
// into the editor's address bar, exactly as a user would: the bar accepts a
// full key path, expands the tree down to that key and selects it. The result
// is read back from the bar, because the address is the only part of the
// editor's state that can be queried across processes without accessibility
// APIs.
func navigateRegedit(hwnd windows.HWND, keyPath string) error {
	address, err := regeditAddressBarHandle(hwnd)
	if err != nil {
		return err
	}
	if !regeditSetText(address, keyPath) {
		return fmt.Errorf("selecting %s in Regedit: the editor is running at a higher privilege level; run f4 as administrator", keyPath)
	}
	regeditSendMessage.Call(uintptr(address), regeditWMKeyDown, regeditVKReturn, regeditReturnDown)
	regeditSendMessage.Call(uintptr(address), regeditWMKeyUp, regeditVKReturn, regeditReturnUp)

	deadline := time.Now().Add(regeditNavigateTimeout)
	for {
		current := regeditGetText(address)
		if regeditSameKey(current, keyPath) {
			// The editor is already where it belongs; bring it forward so the
			// user sees the key instead of an unchanged console.
			regeditSetForeground.Call(uintptr(hwnd))
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("selecting %s in Regedit: the editor still shows %q; run f4 as administrator", keyPath, current)
		}
		time.Sleep(regeditNavigateInterval)
	}
}

// regeditChildWindow returns a direct child of the Regedit window by class.
// The controls of a window are created after the window itself, so an editor
// that has only just appeared is waited for rather than reported as broken.
func regeditChildWindow(hwnd windows.HWND, class string) (windows.HWND, error) {
	className, err := windows.UTF16PtrFromString(class)
	if err != nil {
		return 0, err
	}
	deadline := time.Now().Add(regeditNavigateTimeout)
	for {
		child, _, _ := regeditFindWindowEx.Call(uintptr(hwnd), 0, uintptr(unsafe.Pointer(className)), 0)
		if child != 0 {
			return windows.HWND(child), nil
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("regedit: %s not found", class)
		}
		time.Sleep(regeditNavigateInterval)
	}
}

// waitForRegeditWindow waits for the editor f4 started to show its window.
// It returns 0 when none appeared, which is what a start behind a UAC prompt
// looks like from here.
func waitForRegeditWindow() windows.HWND {
	deadline := time.Now().Add(regeditLaunchTimeout)
	for {
		if hwnd := findRegeditWindow(); hwnd != 0 {
			return hwnd
		}
		if time.Now().After(deadline) {
			return 0
		}
		time.Sleep(regeditNavigateInterval)
	}
}

// selectRegeditValue selects name in the values pane of the key the editor
// shows, the way a user selects a row: by typing the start of its name. The
// list views Regedit's right-hand pane is built on select the first matching
// row on their own, and WM_CHAR carries no pointer, so this works across
// processes without touching the editor's memory.
func selectRegeditValue(hwnd windows.HWND, name string) bool {
	if name == "" {
		return false
	}
	list, err := regeditChildWindow(hwnd, regeditValueListClass)
	if err != nil {
		return false
	}
	// The pane is filled when the key is opened; typing into an empty list
	// would select nothing.
	deadline := time.Now().Add(regeditNavigateTimeout)
	for {
		count, _, _ := regeditSendMessage.Call(uintptr(list), regeditLVMGetItemCount, 0, 0)
		if int32(count) > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(regeditNavigateInterval)
	}
	for _, r := range name {
		regeditSendMessage.Call(uintptr(list), regeditWMChar, uintptr(r), 1)
	}
	// The list view holds the selection, but Regedit keeps the keyboard focus
	// on the address bar after Enter, so the highlighted row is only visible
	// once the focus moves into the values pane.
	regeditFocusControl(list)
	// A selected row is the only confirmation available here: reading the row's
	// text would need a structure the editor cannot see.
	_, ok := regeditSelectedRow(list)
	return ok
}

// regeditFocusControl moves the keyboard focus into a control of another
// process. SetFocus only works for windows owned by the calling thread, so the
// two threads are attached for the duration of the call.
func regeditFocusControl(hwnd windows.HWND) bool {
	targetThread, _, _ := regeditGetThreadID.Call(uintptr(hwnd), 0)
	if targetThread == 0 {
		return false
	}
	currentThread, _, _ := regeditCurrentThread.Call()
	if currentThread != targetThread {
		regeditAttachThread.Call(currentThread, targetThread, 1)
		defer regeditAttachThread.Call(currentThread, targetThread, 0)
	}
	ret, _, _ := regeditSetFocus.Call(uintptr(hwnd))
	return ret != 0
}

// regeditSelectedRow returns the row selected in a list view of another
// process and whether there is one. The message carries no structure, so it
// survives the trip to the other process.
func regeditSelectedRow(list windows.HWND) (int32, bool) {
	selected, _, _ := regeditSendMessage.Call(uintptr(list), regeditLVMGetNextItem, ^uintptr(0), regeditLVNISelected)
	row := int32(selected)
	return row, row >= 0
}

// regeditAddressBarHandle returns the Edit control the address bar is drawn in.
func regeditAddressBarHandle(hwnd windows.HWND) (windows.HWND, error) {
	return regeditChildWindow(hwnd, regeditAddressBarClass)
}

// regeditSetText writes text into a control of another process and reports
// whether the control accepted it. Windows drops such a cross-process message
// when f4 runs at a lower integrity level than Regedit, so a refused write is
// the signal that the editor is out of reach rather than a plain failure.
func regeditSetText(hwnd windows.HWND, text string) bool {
	value, err := windows.UTF16PtrFromString(text)
	if err != nil {
		return false
	}
	ok, _, _ := regeditSendMessage.Call(uintptr(hwnd), regeditWMSetText, 0, uintptr(unsafe.Pointer(value)))
	return ok != 0
}

// regeditGetText reads a control's text from another process. GetWindowText
// cannot do this for controls that belong to a different process, so the
// control itself is asked for its text.
func regeditGetText(hwnd windows.HWND) string {
	var buf [1024]uint16
	n, _, _ := regeditSendMessage.Call(uintptr(hwnd), regeditWMGetText, uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])))
	if n == 0 {
		return ""
	}
	return windows.UTF16ToString(buf[:n])
}

// regeditSameKey reports whether an address bar value shows keyPath. Regedit
// stores the address with its localized root word in front of it
// ("Компьютер\HKEY_CURRENT_USER\..."), so that leading word is dropped before
// the comparison.
func regeditSameKey(address, keyPath string) bool {
	if i := strings.IndexByte(address, '\\'); i >= 0 && !strings.HasPrefix(strings.ToUpper(address), "HKEY_") {
		address = address[i+1:]
	}
	return strings.EqualFold(address, keyPath)
}

func (v *RegistryVFS) IsAbs(p string) bool {
	return strings.HasPrefix(p, registryVFSRoot)
}

func (v *RegistryVFS) IsAtRoot() bool {
	return v.currentPath == registryVFSRoot
}

func (v *RegistryVFS) SetPath(p string) error {
	if p == "" || p == "/" {
		p = registryVFSRoot
	}
	segments, err := registryPathSegments(p)
	if err != nil {
		return err
	}
	if len(segments) == 0 {
		v.currentPath = registryVFSRoot
		return nil
	}
	key, owned, err := openRegistryKey(segments)
	if err != nil {
		return err
	}
	if owned {
		defer key.Close()
	}
	v.currentPath = registryPath(segments)
	return nil
}

func (v *RegistryVFS) ReadDir(ctx context.Context, p string, onChunk func([]VFSItem)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	segments, err := registryPathSegments(p)
	if err != nil {
		return err
	}

	if len(segments) == 0 {
		items := make([]VFSItem, 0, len(registryHives))
		for _, hive := range registryHives {
			items = append(items, VFSItem{
				Name:        hive.name,
				IsDir:       true,
				NoExtension: true,
			})
		}
		if onChunk != nil {
			onChunk(items)
		}
		return nil
	}

	key, owned, err := openRegistryKey(segments)
	if err != nil {
		return err
	}
	if owned {
		defer key.Close()
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	subkeys, err := key.ReadSubKeyNames(0)
	if err != nil {
		return registryVFSMapError(err)
	}
	values, err := key.ReadValueNames(0)
	if err != nil {
		return registryVFSMapError(err)
	}
	sort.Strings(subkeys)
	sort.Strings(values)

	items := make([]VFSItem, 0, len(subkeys)+len(values))
	for _, name := range subkeys {
		if err := ctx.Err(); err != nil {
			return err
		}
		items = append(items, VFSItem{
			Name:        name,
			IsDir:       true,
			NoExtension: true,
		})
	}
	for _, name := range values {
		if err := ctx.Err(); err != nil {
			return err
		}
		item, err := registryValueItem(key, name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// A value can disappear while the key is being listed.
				continue
			}
			return err
		}
		items = append(items, item)
	}
	if len(items) > 0 && onChunk != nil {
		onChunk(items)
	}
	return nil
}

func (v *RegistryVFS) Stat(ctx context.Context, p string) (VFSItem, error) {
	if err := ctx.Err(); err != nil {
		return VFSItem{}, err
	}
	segments, err := registryPathSegments(p)
	if err != nil {
		return VFSItem{}, err
	}
	if len(segments) == 0 {
		return VFSItem{Name: "Registry", IsDir: true, NoExtension: true}, nil
	}

	key, owned, keyErr := openRegistryKey(segments)
	if keyErr == nil {
		if owned {
			defer key.Close()
		}
		info, err := key.Stat()
		if err != nil {
			return VFSItem{}, registryVFSMapError(err)
		}
		return VFSItem{
			Name:        registryDisplayName(segments[len(segments)-1]),
			IsDir:       true,
			MTime:       info.ModTime(),
			NoExtension: true,
		}, nil
	}
	if !errors.Is(keyErr, os.ErrNotExist) {
		return VFSItem{}, keyErr
	}
	if len(segments) < 2 {
		return VFSItem{}, keyErr
	}

	parent, owned, err := openRegistryKey(segments[:len(segments)-1])
	if err != nil {
		return VFSItem{}, err
	}
	if owned {
		defer parent.Close()
	}
	valueName := registryValueName(segments[len(segments)-1])
	data, valueType, err := readRegistryValue(parent, valueName)
	if err != nil {
		return VFSItem{}, registryVFSMapError(err)
	}
	content := formatRegistryValue(valueName, valueType, data)
	return VFSItem{
		Name:        registryDisplayName(segments[len(segments)-1]),
		Size:        int64(len(content)),
		SizeKnown:   true,
		Mode:        registryValueTypeName(valueType),
		NoExtension: true,
		Revision:    registryValueRevision(valueType, data),
	}, nil
}

func (v *RegistryVFS) Join(elem ...string) string {
	segments := make([]string, 0)
	for _, part := range elem {
		if part == "" {
			continue
		}
		if strings.HasPrefix(part, registryVFSRoot) {
			parsed, err := registryPathSegments(part)
			if err != nil {
				return registryVFSRoot
			}
			segments = append(segments, parsed...)
			continue
		}
		switch part {
		case ".":
			continue
		case "..":
			if len(segments) > 0 {
				segments = segments[:len(segments)-1]
			}
		default:
			segments = append(segments, part)
		}
	}
	return registryPath(segments)
}

func (v *RegistryVFS) Abs(p string) (string, error) {
	if p == "" {
		return v.currentPath, nil
	}
	if v.IsAbs(p) {
		segments, err := registryPathSegments(p)
		if err != nil {
			return "", err
		}
		return registryPath(segments), nil
	}
	return v.Join(v.currentPath, p), nil
}

func (v *RegistryVFS) Base(p string) string {
	segments, err := registryPathSegments(p)
	if err != nil || len(segments) == 0 {
		return "Registry"
	}
	return registryDisplayName(segments[len(segments)-1])
}

func (v *RegistryVFS) Dir(p string) string {
	segments, err := registryPathSegments(p)
	if err != nil || len(segments) == 0 {
		return registryVFSRoot
	}
	return registryPath(segments[:len(segments)-1])
}

func (v *RegistryVFS) MkDir(ctx context.Context, _ string) error {
	return registryVFSReadOnlyError(ctx)
}

func (v *RegistryVFS) Remove(ctx context.Context, _ string) error {
	return registryVFSReadOnlyError(ctx)
}

func (v *RegistryVFS) Rename(ctx context.Context, _, _ string) error {
	return registryVFSReadOnlyError(ctx)
}

func (v *RegistryVFS) GetCapabilities() VFSCapabilities {
	return VFSCapabilities{
		HasRandomAccess: true,
		// HasWrite: Create can commit an edited value of a supported type
		// (REG_SZ, REG_EXPAND_SZ, REG_MULTI_SZ, REG_DWORD, REG_QWORD or
		// REG_BINARY) back to the registry. It cannot create a value or key
		// that does not already exist, so this is narrower than most other
		// HasWrite backends; callers still see a precise error for anything
		// outside that scope.
		HasWrite: true,
		// Editing a value updates its data in place; the value's registry
		// identity (its name under its parent key) never changes.
		HasIdentityPreservingWrite: true,
	}
}

func (v *RegistryVFS) Search(context.Context, string, string) (chan int64, error) {
	return nil, nil
}

func (v *RegistryVFS) Open(ctx context.Context, p string) (ReadAtCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	segments, err := registryPathSegments(p)
	if err != nil {
		return nil, err
	}
	if len(segments) < 2 {
		return nil, os.ErrInvalid
	}

	// A key takes precedence over a value with the same name, matching the
	// directory-first presentation in ReadDir.
	if key, owned, keyErr := openRegistryKey(segments); keyErr == nil {
		if owned {
			key.Close()
		}
		return nil, os.ErrInvalid
	} else if !errors.Is(keyErr, os.ErrNotExist) {
		return nil, keyErr
	}

	parent, owned, err := openRegistryKey(segments[:len(segments)-1])
	if err != nil {
		return nil, err
	}
	if owned {
		defer parent.Close()
	}
	data, valueType, err := readRegistryValue(parent, registryValueName(segments[len(segments)-1]))
	if err != nil {
		return nil, registryVFSMapError(err)
	}
	return &registryReader{data: formatRegistryValue(registryValueName(segments[len(segments)-1]), valueType, data)}, nil
}

// Create opens an existing registry value for editing. It never creates a
// new value or a new key: the standard EditorView's Save is the only caller
// this needs to satisfy, and that always targets a value the panel already
// listed. The actual registry write happens in registryValueWriter.Close,
// once the full edited text is known.
func (v *RegistryVFS) Create(ctx context.Context, p string) (io.WriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	segments, err := registryPathSegments(p)
	if err != nil {
		return nil, err
	}
	if len(segments) < 2 {
		return nil, registryVFSReadOnlyError(ctx)
	}

	// A key by this name takes precedence, matching Open and ReadDir: Create
	// never overwrites a key with a value.
	if key, owned, keyErr := openRegistryKey(segments); keyErr == nil {
		if owned {
			key.Close()
		}
		return nil, registryVFSReadOnlyError(ctx)
	} else if !errors.Is(keyErr, os.ErrNotExist) {
		return nil, keyErr
	}

	parent, owned, err := openRegistryKey(segments[:len(segments)-1])
	if err != nil {
		return nil, err
	}
	if owned {
		defer parent.Close()
	}
	name := registryValueName(segments[len(segments)-1])
	if _, _, err := readRegistryValue(parent, name); err != nil {
		return nil, registryVFSMapError(err)
	}
	return &registryValueWriter{segments: append([]string(nil), segments...)}, nil
}

// registryExportMaxDepth bounds the walk of a key exported to .reg; the
// registry itself nests keys at most 512 deep.
const registryExportMaxDepth = 512

var (
	_ TransferNameProvider    = (*RegistryVFS)(nil)
	_ TransferContentProvider = (*RegistryVFS)(nil)
)

// TransferName names the file that a key or a value becomes when it is
// copied out of the registry: "<name>.reg" (f4#242). A hive keeps its name
// and is copied as a folder of .reg files.
func (v *RegistryVFS) TransferName(p string, _ VFS) string {
	segments, err := registryPathSegments(p)
	if err != nil || len(segments) < 2 {
		return ""
	}
	return registryExportFileName(registryDisplayName(segments[len(segments)-1]))
}

// Registry names may contain characters that cannot appear in a Windows file
// name. Escape them before adding the export extension so fileops does not
// fall back to sanitizing the panel label (which would lose the .reg suffix).
func registryExportFileName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r == '#' || r < 0x20 || r == 0x7f || strings.ContainsRune(`<>:"/\\|?*`, r) {
			fmt.Fprintf(&b, "#%02X", r)
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimRight(b.String(), " .") + ".reg"
}

// TransferContent is the .reg file of a key with all its subkeys, or of one
// value under its key, for a copy out of the registry (f4#242).
func (v *RegistryVFS) TransferContent(ctx context.Context, p string, _ VFS) ([]byte, bool, error) {
	segments, err := registryPathSegments(p)
	if err != nil || len(segments) < 2 {
		return nil, false, nil
	}
	hive, ok := registryHiveByName(segments[0])
	if !ok {
		return nil, false, nil
	}
	regPath := func(segments []string) string {
		return strings.Join(append([]string{hive.name}, segments[1:]...), `\`)
	}

	if key, owned, keyErr := openRegistryKey(segments); keyErr == nil {
		var keys []regExportKey
		err := exportRegistryKey(ctx, key, regPath(segments), &keys, 0)
		if owned {
			_ = key.Close()
		}
		if err != nil {
			return nil, false, err
		}
		return encodeRegFile(keys), true, nil
	} else if !errors.Is(keyErr, os.ErrNotExist) {
		return nil, false, keyErr
	}

	parent, owned, err := openRegistryKey(segments[:len(segments)-1])
	if err != nil {
		return nil, false, err
	}
	if owned {
		defer func() { _ = parent.Close() }()
	}
	name := registryValueName(segments[len(segments)-1])
	data, valueType, err := readRegistryValue(parent, name)
	if err != nil {
		return nil, false, registryVFSMapError(err)
	}
	return encodeRegFile([]regExportKey{{
		Path:   regPath(segments[:len(segments)-1]),
		Values: []regExportValue{{Name: name, Type: valueType, Data: data}},
	}}), true, nil
}

// exportRegistryKey appends the key and then its subkeys, each in the order
// of their names, the order regedit exports them in. A value or a subkey
// that disappears during the walk is left out; any other error stops it.
func exportRegistryKey(ctx context.Context, key registry.Key, path string, out *[]regExportKey, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > registryExportMaxDepth {
		return fmt.Errorf("registry key %s is nested too deep", path)
	}
	names, err := key.ReadValueNames(0)
	if err != nil {
		return registryVFSMapError(err)
	}
	sort.Strings(names)
	values := make([]regExportValue, 0, len(names))
	for _, name := range names {
		data, valueType, err := readRegistryValue(key, name)
		if errors.Is(err, registry.ErrNotExist) {
			continue
		}
		if err != nil {
			return registryVFSMapError(err)
		}
		values = append(values, regExportValue{Name: name, Type: valueType, Data: data})
	}
	*out = append(*out, regExportKey{Path: path, Values: values})

	subkeys, err := key.ReadSubKeyNames(0)
	if err != nil {
		return registryVFSMapError(err)
	}
	sort.Strings(subkeys)
	for _, name := range subkeys {
		sub, err := registry.OpenKey(key, name, registry.READ)
		if errors.Is(err, registry.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("%s\\%s: %w", path, name, err)
		}
		err = exportRegistryKey(ctx, sub, path+`\`+name, out, depth+1)
		_ = sub.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (v *RegistryVFS) SetAttributes(ctx context.Context, _ string, _ VFSItem) error {
	return registryVFSReadOnlyError(ctx)
}

func (v *RegistryVFS) ParentVFS() VFS { return nil }

func (v *RegistryVFS) Clone() VFS {
	return &RegistryVFS{currentPath: v.currentPath}
}

func (v *RegistryVFS) Close() error { return nil }

func registryPathSegments(p string) ([]string, error) {
	if p == "" || p == "/" {
		return nil, nil
	}
	if !strings.HasPrefix(p, registryVFSRoot) {
		return nil, os.ErrInvalid
	}
	rest := strings.TrimPrefix(p, registryVFSRoot)
	if rest == "" {
		return nil, nil
	}
	if strings.HasPrefix(rest, "/") {
		return nil, os.ErrInvalid
	}
	encoded := strings.Split(rest, "/")
	segments := make([]string, 0, len(encoded))
	for _, part := range encoded {
		if part == "" {
			return nil, os.ErrInvalid
		}
		decoded, err := url.PathUnescape(part)
		if err != nil || decoded == "" || strings.ContainsRune(decoded, '\x00') {
			return nil, os.ErrInvalid
		}
		segments = append(segments, decoded)
	}
	return segments, nil
}

func registryPath(segments []string) string {
	if len(segments) == 0 {
		return registryVFSRoot
	}
	encoded := make([]string, len(segments))
	for i, segment := range segments {
		encoded[i] = url.PathEscape(segment)
	}
	return registryVFSRoot + strings.Join(encoded, "/")
}

func registryHiveByName(name string) (registryHive, bool) {
	for _, hive := range registryHives {
		if strings.EqualFold(name, hive.name) {
			return hive, true
		}
	}
	return registryHive{}, false
}

// openRegistryKey opens a key with the READ access every listing and value
// read uses. Writing a value re-opens the same path through
// openRegistryKeyAccess with the narrower access that write actually needs,
// rather than widening what every read holds open.
func openRegistryKey(segments []string) (registry.Key, bool, error) {
	return openRegistryKeyAccess(segments, registry.READ)
}

func openRegistryKeyAccess(segments []string, access uint32) (registry.Key, bool, error) {
	if len(segments) == 0 {
		return 0, false, os.ErrInvalid
	}
	hive, ok := registryHiveByName(segments[0])
	if !ok {
		return 0, false, os.ErrNotExist
	}
	if len(segments) == 1 {
		// Predefined hive handles are not opened through OpenKey and carry
		// no access mask of their own to narrow.
		return hive.key, false, nil
	}
	for _, segment := range segments[1:] {
		if strings.ContainsRune(segment, '\\') {
			return 0, false, os.ErrInvalid
		}
	}
	key, err := registry.OpenKey(hive.key, strings.Join(segments[1:], `\`), access)
	if err != nil {
		return 0, false, registryVFSMapError(err)
	}
	return key, true, nil
}

func registryVFSMapError(err error) error {
	if errors.Is(err, registry.ErrNotExist) {
		return os.ErrNotExist
	}
	return err
}

func registryVFSReadOnlyError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.ErrPermission
}

func registryValueName(name string) string {
	if name == registryDefaultValueName {
		return ""
	}
	return name
}

func registryDisplayName(name string) string {
	if name == "" {
		return registryDefaultValueName
	}
	return name
}

func readRegistryValue(key registry.Key, name string) ([]byte, uint32, error) {
	for attempt := 0; attempt < 3; attempt++ {
		n, valueType, err := key.GetValue(name, nil)
		if err != nil && !errors.Is(err, registry.ErrShortBuffer) {
			return nil, valueType, err
		}
		if n < 0 {
			return nil, valueType, os.ErrInvalid
		}
		data := make([]byte, n)
		n, valueType, err = key.GetValue(name, data)
		if errors.Is(err, registry.ErrShortBuffer) {
			continue
		}
		if err != nil {
			return nil, valueType, err
		}
		return data[:n], valueType, nil
	}
	return nil, 0, os.ErrInvalid
}

func registryValueItem(key registry.Key, name string) (VFSItem, error) {
	data, valueType, err := readRegistryValue(key, name)
	if err != nil {
		return VFSItem{}, registryVFSMapError(err)
	}
	return VFSItem{
		Name:        registryDisplayName(name),
		Size:        int64(len(formatRegistryValue(name, valueType, data))),
		SizeKnown:   true,
		Mode:        registryValueTypeName(valueType),
		NoExtension: true,
		Revision:    registryValueRevision(valueType, data),
	}, nil
}

func registryValueRevision(valueType uint32, data []byte) string {
	hash := sha256.New()
	var typeBytes [4]byte
	binary.LittleEndian.PutUint32(typeBytes[:], valueType)
	_, _ = hash.Write(typeBytes[:])
	_, _ = hash.Write(data)
	return hex.EncodeToString(hash.Sum(nil))
}

func formatRegistryValue(name string, valueType uint32, data []byte) []byte {
	var out strings.Builder
	fmt.Fprintf(&out, "Name: %s\nType: %s\n", registryDisplayName(name), registryValueTypeName(valueType))
	switch valueType {
	case registry.SZ, registry.EXPAND_SZ:
		if value, ok := registryUTF16String(data); ok {
			fmt.Fprintf(&out, "Value: %q\n", value)
			break
		}
		fmt.Fprintf(&out, "Data: %s\n", hex.EncodeToString(data))
	case registry.MULTI_SZ:
		if values, ok := registryUTF16Strings(data); ok {
			for i, value := range values {
				fmt.Fprintf(&out, "Value[%d]: %q\n", i, value)
			}
			if len(values) == 0 {
				out.WriteString("Value: \"\"\n")
			}
			break
		}
		fmt.Fprintf(&out, "Data: %s\n", hex.EncodeToString(data))
	case registry.DWORD:
		if len(data) == 4 {
			value := binary.LittleEndian.Uint32(data)
			fmt.Fprintf(&out, "Value: %d (0x%08X)\n", value, value)
			break
		}
		fmt.Fprintf(&out, "Data: %s\n", hex.EncodeToString(data))
	case registry.DWORD_BIG_ENDIAN:
		if len(data) == 4 {
			value := binary.BigEndian.Uint32(data)
			fmt.Fprintf(&out, "Value: %d (0x%08X)\n", value, value)
			break
		}
		fmt.Fprintf(&out, "Data: %s\n", hex.EncodeToString(data))
	case registry.QWORD:
		if len(data) == 8 {
			value := binary.LittleEndian.Uint64(data)
			fmt.Fprintf(&out, "Value: %d (0x%016X)\n", value, value)
			break
		}
		fmt.Fprintf(&out, "Data: %s\n", hex.EncodeToString(data))
	default:
		fmt.Fprintf(&out, "Data: %s\n", hex.EncodeToString(data))
	}
	return []byte(out.String())
}

func registryUTF16String(data []byte) (string, bool) {
	if len(data)%2 != 0 {
		return "", false
	}
	words := make([]uint16, len(data)/2)
	for i := range words {
		words[i] = binary.LittleEndian.Uint16(data[i*2:])
	}
	return strings.TrimRight(string(utf16.Decode(words)), "\x00"), true
}

func registryUTF16Strings(data []byte) ([]string, bool) {
	value, ok := registryUTF16String(data)
	if !ok {
		return nil, false
	}
	if value == "" {
		return nil, true
	}
	parts := strings.Split(value, "\x00")
	return parts, true
}

func registryValueTypeName(valueType uint32) string {
	switch valueType {
	case registry.NONE:
		return "REG_NONE"
	case registry.SZ:
		return "REG_SZ"
	case registry.EXPAND_SZ:
		return "REG_EXPAND_SZ"
	case registry.BINARY:
		return "REG_BINARY"
	case registry.DWORD:
		return "REG_DWORD"
	case registry.DWORD_BIG_ENDIAN:
		return "REG_DWORD_BIG_ENDIAN"
	case registry.LINK:
		return "REG_LINK"
	case registry.MULTI_SZ:
		return "REG_MULTI_SZ"
	case registry.RESOURCE_LIST:
		return "REG_RESOURCE_LIST"
	case registry.FULL_RESOURCE_DESCRIPTOR:
		return "REG_FULL_RESOURCE_DESCRIPTOR"
	case registry.RESOURCE_REQUIREMENTS_LIST:
		return "REG_RESOURCE_REQUIREMENTS_LIST"
	case registry.QWORD:
		return "REG_QWORD"
	default:
		return fmt.Sprintf("REG_%d", valueType)
	}
}

// registryValueTypeByName is the inverse of registryValueTypeName. It
// accepts every name that function can produce, including the "REG_<n>"
// fallback for a numeric type with no defined constant, so a value's own
// unmodified "Type:" line always round-trips.
func registryValueTypeByName(name string) (uint32, bool) {
	switch name {
	case "REG_NONE":
		return registry.NONE, true
	case "REG_SZ":
		return registry.SZ, true
	case "REG_EXPAND_SZ":
		return registry.EXPAND_SZ, true
	case "REG_BINARY":
		return registry.BINARY, true
	case "REG_DWORD":
		return registry.DWORD, true
	case "REG_DWORD_BIG_ENDIAN":
		return registry.DWORD_BIG_ENDIAN, true
	case "REG_LINK":
		return registry.LINK, true
	case "REG_MULTI_SZ":
		return registry.MULTI_SZ, true
	case "REG_RESOURCE_LIST":
		return registry.RESOURCE_LIST, true
	case "REG_FULL_RESOURCE_DESCRIPTOR":
		return registry.FULL_RESOURCE_DESCRIPTOR, true
	case "REG_RESOURCE_REQUIREMENTS_LIST":
		return registry.RESOURCE_REQUIREMENTS_LIST, true
	case "REG_QWORD":
		return registry.QWORD, true
	default:
		var n uint32
		if _, err := fmt.Sscanf(name, "REG_%d", &n); err == nil {
			return n, true
		}
		return 0, false
	}
}

type registryReader struct {
	mu     sync.Mutex
	data   []byte
	offset int64
	closed bool
}

func (r *registryReader) Size() int64 { return int64(len(r.data)) }

func (r *registryReader) Read(ctx context.Context, p []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, os.ErrClosed
	}
	if r.offset >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.offset:])
	r.offset += int64(n)
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r *registryReader) ReadAt(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, os.ErrInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, os.ErrClosed
	}
	if off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r *registryReader) Close() error {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	return nil
}

// registryValueWriter buffers the editor's full save of a value and commits
// it to the registry only once Close has the complete text, mirroring how
// other in-place VFS writers in this codebase (e.g. plugins/netfox's
// netfoxWriter) stage a whole-file save before validating and applying it.
type registryValueWriter struct {
	segments []string // full path, including the value's own segment
	buf      bytes.Buffer
	closed   bool
}

func (w *registryValueWriter) Write(p []byte) (int, error) {
	if w.closed {
		return 0, os.ErrClosed
	}
	return w.buf.Write(p)
}

func (w *registryValueWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	parentSegments := w.segments[:len(w.segments)-1]
	name := registryValueName(w.segments[len(w.segments)-1])
	parent, owned, err := openRegistryKeyAccess(parentSegments, registry.SET_VALUE)
	if err != nil {
		return err
	}
	if owned {
		defer parent.Close()
	}
	return writeRegistryValue(parent, name, w.buf.Bytes())
}

// writeRegistryValue parses the text formatRegistryValue produces (or a
// user's edit of it) and commits it with the one typed setter that matches
// the value's own type. golang.org/x/sys/windows/registry exposes no generic
// "set raw type+bytes" call, only SetStringValue, SetExpandStringValue,
// SetStringsValue, SetDWordValue, SetQWordValue and SetBinaryValue, so only
// REG_SZ, REG_EXPAND_SZ, REG_MULTI_SZ, REG_DWORD, REG_QWORD and REG_BINARY
// can be edited this way; every other type (including REG_DWORD_BIG_ENDIAN,
// which the read side already formats) is rejected with a specific error
// rather than silently attempted.
func writeRegistryValue(key registry.Key, name string, text []byte) error {
	valueType, lines, err := parseRegistryValueHeader(text)
	if err != nil {
		return err
	}
	switch valueType {
	case registry.SZ:
		s, err := parseRegistryStringValue(lines)
		if err != nil {
			return err
		}
		return key.SetStringValue(name, s)
	case registry.EXPAND_SZ:
		s, err := parseRegistryStringValue(lines)
		if err != nil {
			return err
		}
		return key.SetExpandStringValue(name, s)
	case registry.MULTI_SZ:
		values, err := parseRegistryMultiStringValue(lines)
		if err != nil {
			return err
		}
		return key.SetStringsValue(name, values)
	case registry.DWORD:
		n, err := parseRegistryIntValue(lines, 32)
		if err != nil {
			return err
		}
		return key.SetDWordValue(name, uint32(n))
	case registry.QWORD:
		n, err := parseRegistryIntValue(lines, 64)
		if err != nil {
			return err
		}
		return key.SetQWordValue(name, n)
	case registry.BINARY:
		data, err := parseRegistryBinaryValue(lines)
		if err != nil {
			return err
		}
		return key.SetBinaryValue(name, data)
	default:
		return fmt.Errorf("registry: editing %s values is not supported", registryValueTypeName(valueType))
	}
}

// parseRegistryValueHeader finds the "Type:" line formatRegistryValue always
// writes and returns the type it names together with every line of text, so
// each type-specific parser below can scan for the field it needs.
func parseRegistryValueHeader(text []byte) (uint32, []string, error) {
	normalized := strings.ReplaceAll(string(text), "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	for _, line := range lines {
		rest, ok := strings.CutPrefix(line, "Type: ")
		if !ok {
			continue
		}
		valueType, ok := registryValueTypeByName(strings.TrimSpace(rest))
		if !ok {
			return 0, nil, fmt.Errorf("registry: unrecognized type %q", rest)
		}
		return valueType, lines, nil
	}
	return 0, nil, errors.New("registry: missing Type: line")
}

// parseRegistryStringValue reads back a REG_SZ/REG_EXPAND_SZ value written
// by formatRegistryValue: the quoted "Value:" line it emits for a decodable
// UTF-16 string, or the hex "Data:" fallback it emits otherwise.
func parseRegistryStringValue(lines []string) (string, error) {
	for _, line := range lines {
		if rest, ok := strings.CutPrefix(line, "Value: "); ok {
			s, err := strconv.Unquote(rest)
			if err != nil {
				return "", fmt.Errorf("registry: invalid Value line: %w", err)
			}
			return s, nil
		}
		if rest, ok := strings.CutPrefix(line, "Data: "); ok {
			data, err := hex.DecodeString(strings.TrimSpace(rest))
			if err != nil {
				return "", fmt.Errorf("registry: invalid Data line: %w", err)
			}
			s, ok := registryUTF16String(data)
			if !ok {
				return "", errors.New("registry: Data is not a valid UTF-16 string")
			}
			return s, nil
		}
	}
	return "", errors.New("registry: missing Value/Data line")
}

// parseRegistryMultiStringValue reads back a REG_MULTI_SZ value: the
// "Value[i]:" lines formatRegistryValue emits in order for a non-empty list,
// the single "Value: \"\"" line it emits for an empty one, or the hex
// "Data:" fallback.
func parseRegistryMultiStringValue(lines []string) ([]string, error) {
	type indexedValue struct {
		index int
		value string
	}
	var indexed []indexedValue
	for _, line := range lines {
		if rest, ok := strings.CutPrefix(line, "Value["); ok {
			closeIdx := strings.Index(rest, "]: ")
			if closeIdx < 0 {
				continue
			}
			idx, err := strconv.Atoi(rest[:closeIdx])
			if err != nil {
				continue
			}
			s, err := strconv.Unquote(rest[closeIdx+len("]: "):])
			if err != nil {
				return nil, fmt.Errorf("registry: invalid Value[%d] line: %w", idx, err)
			}
			indexed = append(indexed, indexedValue{idx, s})
			continue
		}
		if rest, ok := strings.CutPrefix(line, "Value: "); ok && len(indexed) == 0 {
			s, err := strconv.Unquote(rest)
			if err != nil {
				return nil, fmt.Errorf("registry: invalid Value line: %w", err)
			}
			if s == "" {
				return []string{}, nil
			}
			continue
		}
		if rest, ok := strings.CutPrefix(line, "Data: "); ok {
			data, err := hex.DecodeString(strings.TrimSpace(rest))
			if err != nil {
				return nil, fmt.Errorf("registry: invalid Data line: %w", err)
			}
			values, ok := registryUTF16Strings(data)
			if !ok {
				return nil, errors.New("registry: Data is not a valid UTF-16 multi-string")
			}
			return values, nil
		}
	}
	if len(indexed) == 0 {
		return nil, errors.New("registry: missing Value[]/Value/Data line")
	}
	sort.Slice(indexed, func(i, j int) bool { return indexed[i].index < indexed[j].index })
	result := make([]string, len(indexed))
	for i, entry := range indexed {
		result[i] = entry.value
	}
	return result, nil
}

// parseRegistryIntValue reads back a REG_DWORD/REG_QWORD value: the decimal
// count before the " (0x...)" annotation formatRegistryValue emits, or the
// little-endian hex "Data:" fallback for a value of the wrong byte width.
func parseRegistryIntValue(lines []string, bitSize int) (uint64, error) {
	for _, line := range lines {
		if rest, ok := strings.CutPrefix(line, "Value: "); ok {
			decimal := rest
			if sp := strings.IndexByte(rest, ' '); sp >= 0 {
				decimal = rest[:sp]
			}
			n, err := strconv.ParseUint(decimal, 10, bitSize)
			if err != nil {
				return 0, fmt.Errorf("registry: invalid Value line: %w", err)
			}
			return n, nil
		}
		if rest, ok := strings.CutPrefix(line, "Data: "); ok {
			data, err := hex.DecodeString(strings.TrimSpace(rest))
			if err != nil {
				return 0, fmt.Errorf("registry: invalid Data line: %w", err)
			}
			switch bitSize {
			case 32:
				if len(data) != 4 {
					return 0, errors.New("registry: Data must be 4 bytes for a DWORD")
				}
				return uint64(binary.LittleEndian.Uint32(data)), nil
			case 64:
				if len(data) != 8 {
					return 0, errors.New("registry: Data must be 8 bytes for a QWORD")
				}
				return binary.LittleEndian.Uint64(data), nil
			}
		}
	}
	return 0, errors.New("registry: missing Value/Data line")
}

// parseRegistryBinaryValue reads back a REG_BINARY value: the hex "Data:"
// line formatRegistryValue always emits for this type.
func parseRegistryBinaryValue(lines []string) ([]byte, error) {
	for _, line := range lines {
		if rest, ok := strings.CutPrefix(line, "Data: "); ok {
			data, err := hex.DecodeString(strings.TrimSpace(rest))
			if err != nil {
				return nil, fmt.Errorf("registry: invalid Data line: %w", err)
			}
			return data, nil
		}
	}
	return nil, errors.New("registry: missing Data line")
}
