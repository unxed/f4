package archive

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/unxed/archives"
	"github.com/unxed/f4/vfs"
	"github.com/unxed/sevenzip"
	"github.com/unxed/vtinput"
	"github.com/unxed/vtui"
	"github.com/unxed/zip"
	"github.com/unxed/zipper/archive"
)

var activeOps sync.Map

const (
	archiveAddCommandID     = "archive.add"
	archiveExtractCommandID = "archive.extract"
)

type ArchivePlugin struct {
	registrations []vfs.Registration
}

// archiveHostAPI lets archive commands trigger built-in panel actions, such
// as copying the selected members out of an opened archive.
var archiveHostAPI vfs.HostAPI

func (p *ArchivePlugin) Init(api vfs.HostAPI) error {
	archiveHostAPI = api
	if contributions, ok := api.(vfs.ContributionHost); ok {
		addRegistration, err := contributions.RegisterPluginCommand(vfs.PluginCommand{
			ID:              archiveAddCommandID,
			Location:        vfs.PluginCommandPanel,
			Label:           "Add to archive",
			LabelKey:        "Archive.Command.Add",
			MenuPath:        "Files",
			Shortcut:        "Shift+F1",
			NotInPluginMenu: true,
			Description:     "Create an archive from the selected files",
			DescriptionKey:  "Archive.Command.Add.Desc",
			SearchKeys:      []string{"Attributes.Archive"},
			Enabled:         canAddArchive,
			Run:             actionAddArchive,
		})
		if err != nil {
			return fmt.Errorf("archive: register add command: %w", err)
		}

		extractRegistration, err := contributions.RegisterPluginCommand(vfs.PluginCommand{
			ID:              archiveExtractCommandID,
			Location:        vfs.PluginCommandPanel,
			Label:           "Extract files",
			LabelKey:        "Archive.Command.Extract",
			MenuPath:        "Files",
			Shortcut:        "Shift+F2",
			NotInPluginMenu: true,
			Description:     "Extract the selected archive to the passive panel",
			DescriptionKey:  "Archive.Command.Extract.Desc",
			SearchKeys:      []string{"Attributes.Archive"},
			Enabled:         canOperateOnArchive,
			Run:             actionExtractArchive,
		})
		if err != nil {
			addRegistration.Unregister()
			return fmt.Errorf("archive: register extract command: %w", err)
		}
		p.registrations = append(p.registrations, addRegistration, extractRegistration)
	}

	api.RegisterVFSProvider(&ArchiveProvider{})

	// Keep far2l's Files-menu shortcuts: direct archive operations are
	// Shift+F1/Shift+F2, while Shift+F3 tests the selected archive directly.
	api.RegisterGlobalHotkey(vtinput.VK_F1, vtinput.ShiftPressed, actionAddArchive)
	api.RegisterGlobalHotkey(vtinput.VK_F2, vtinput.ShiftPressed, actionExtractArchive)
	api.RegisterGlobalHotkey(vtinput.VK_F3, vtinput.ShiftPressed, actionTestArchive)

	return nil
}

// resolveLocalArchivePath returns the absolute path of the archive to operate
// on when the active panel is a local filesystem or a local ArchiveVFS.
func resolveLocalArchivePath(app vfs.App) (string, bool) {
	srcVfs := app.GetActivePanelVFS()
	if srcVfs == nil {
		return "", false
	}
	if archiveVFS, ok := srcVfs.(*ArchiveVFS); ok {
		return archiveVFS.LocalArchivePath()
	}
	name := app.GetSelectedName()
	if name == "" || name == ".." {
		return "", false
	}
	osvfs, ok := srcVfs.(*vfs.OSVFS)
	if !ok {
		return "", false
	}
	srcPath, _ := osvfs.Abs(srcVfs.Join(srcVfs.GetPath(), name))
	return srcPath, true
}

// canOperateOnArchive reports whether "Extract files"/"Test archive"
// (Shift+F2/Shift+F3) have an archive to act on: either the active panel
// already is one (ArchiveVFS), where Extract copies the selected members and
// Test verifies the archive itself, or the cursor sits on a local-filesystem
// file whose format ArchiveProvider recognizes as an archive -- the same
// recognition Enter already relies on to decide whether to browse into a
// file (its CanOpen backs FindProvider, see vfs/vfs.go). Before this,
// resolveLocalArchivePath's local-filesystem branch accepted any selected
// name at all, regardless of its format, and only the extraction/testing
// machinery itself discovered a bad target, well after Shift+F2/Shift+F3
// had already committed to running it.
//
// This backs archive.extract's PluginCommand.Enabled, which dims the Files
// menu row and command-palette entry, and it also guards the raw
// actionExtractArchive/actionTestArchive handlers directly: their Shift+F2/
// Shift+F3 hotkeys are registered through RegisterGlobalHotkey rather than
// through the plugin-command dispatch that PluginCommand.Enabled gates, so a
// press still reached them unconditionally (f4#1356).
func canOperateOnArchive(app vfs.App) bool {
	srcVfs := app.GetActivePanelVFS()
	if srcVfs == nil {
		return false
	}
	if _, ok := srcVfs.(*ArchiveVFS); ok {
		return true
	}
	if _, ok := srcVfs.(*vfs.OSVFS); !ok {
		return false
	}
	name := app.GetSelectedName()
	if name == "" || name == ".." {
		return false
	}
	// Join, not Abs: CanOpen resolves the path itself (it is what
	// File.EnterDirectory's own isArchive check hands FindProvider too, see
	// internal/app/actions_table.go), and OSVFS.Abs is idempotent on an
	// already-absolute path in any case.
	path := srcVfs.Join(srcVfs.GetPath(), name)
	return (&ArchiveProvider{}).CanOpen(context.Background(), srcVfs, path)
}

// canAddArchive reports whether "Add to archive" (Shift+F1) has something to
// add: at least one marked/selected item besides the ".." navigation row.
// actionAddArchive already filters exactly this before it opens its name
// prompt; canAddArchive mirrors that filter without the prompt's side
// effects, so it can back both the archive.add PluginCommand's Enabled
// (dims the Files menu row/palette entry) and the Shift+F1 global hotkey,
// which bypasses PluginCommand.Enabled the same way Shift+F2/Shift+F3 do
// (see canOperateOnArchive).
func canAddArchive(app vfs.App) bool {
	if app.GetActivePanelVFS() == nil {
		return false
	}
	for _, name := range app.GetSelectedNames() {
		if name != ".." {
			return true
		}
	}
	return false
}

// actionExtractArchive runs on the UI thread as a global hotkey handler, so
// every blocking prompt (app.Message waits for the UI loop) must run on a
// separate goroutine. Calling app.Message synchronously here deadlocked f4
// on Shift+F2 inside an archive.
func actionExtractArchive(app vfs.App) {
	if !canOperateOnArchive(app) {
		// Neither an archive panel nor a recognized archive under the
		// cursor: a dimmed Files-menu row/palette entry would refuse this
		// through PluginCommand.Enabled, and Shift+F2 refuses it the same
		// way here, silently, instead of the "Extraction supported only
		// from local filesystem" dialog this used to show for any target
		// (f4#1356).
		return
	}
	srcVfs := app.GetActivePanelVFS()
	dstVfs := app.GetPassivePanelVFS()
	if srcVfs == nil || dstVfs == nil {
		return
	}

	if _, ok := srcVfs.(*ArchiveVFS); ok {
		// Inside an archive, "Extract files" means copying the selected
		// members to the passive panel, which is exactly the built-in copy.
		if archiveHostAPI != nil {
			go archiveHostAPI.RunAction("File.Copy")
		}
		return
	}

	srcPath, ok := resolveLocalArchivePath(app)
	if !ok {
		return
	}
	destDir := dstVfs.GetPath()
	app.Menu(" Extract files ", []string{"&Choose destination...", "&Create folder named after archive..."}, func(choice int) {
		if choice < 0 || choice > 1 {
			return
		}
		if choice == 1 {
			destDir = dstVfs.Join(destDir, archiveFolderName(srcPath))
		}
		app.InputBox(" Extract files ", "Destination directory:", destDir, func(selectedDir string) {
			if strings.TrimSpace(selectedDir) == "" {
				return
			}
			go extractArchiveAsync(app, srcPath, selectedDir)
		})
	})
}

// archiveFolderName returns the archive's base name without its format suffix,
// including common compound suffixes. It is used for the explicit
// "extract into a folder" choice; the folder is still editable in the
// destination prompt.
func archiveFolderName(srcPath string) string {
	name := filepath.Base(srcPath)
	lower := strings.ToLower(name)
	for _, suffix := range []string{".tar.gz", ".tar.bz2", ".tar.xz", ".tar.zst"} {
		if strings.HasSuffix(lower, suffix) {
			return name[:len(name)-len(suffix)]
		}
	}
	if ext := filepath.Ext(name); ext != "" {
		name = strings.TrimSuffix(name, ext)
	}
	return name
}

func extractArchiveAsync(app vfs.App, srcPath, destDir string) {
	isBusy := false
	if _, active := activeOps.Load(srcPath); active {
		isBusy = true
	} else if !vfs.GlobalArchiveLockManager.TryLock(srcPath) {
		isBusy = true
	} else {
		// TryLock succeeded, meaning it was NOT busy. We must unlock it here
		// so that the background worker can safely Lock() it later.
		vfs.GlobalArchiveLockManager.Unlock(srcPath)
	}

	waitLock := true
	if isBusy {
		res := app.Message(" Archive Busy ", "This archive is currently being processed.\nRunning multiple operations simultaneously may severely degrade performance.", []string{"&Queue", "&Parallel", "&Cancel"})
		if res == 2 || res < 0 {
			return
		}
		waitLock = (res == 0)
	}

	app.RunAdvancedProgressTask(" Extracting... ", false, func(ctx context.Context, reporter vfs.TaskReporter) error {
		if waitLock {
			reporter.UpdateTransfer("Waiting", "in queue...", -1, "", -1, "")
			vfs.GlobalArchiveLockManager.Lock(srcPath)
			defer vfs.GlobalArchiveLockManager.Unlock(srcPath)
		}
		reporter.UpdateTransfer("Extracting", "files...", -1, "", -1, "")
		return extractArchiveWithPasswordPrompt(ctx, srcPath, destDir, reporter)

	}, func(err error) {
		if err != nil && err != context.Canceled {
			go app.Message(" Error ", fmt.Sprintf("Extraction failed:\n%v", err), []string{"&Ok"})
		}
		app.RefreshAll()
	})
}

func extractArchiveWithPasswordPrompt(ctx context.Context, srcPath, destDir string, reporter vfs.TaskReporter) error {
	// A self-extracting archive is read from the same private copy panel
	// entry uses, prepared once rather than again for every password attempt.
	backingPath, backing, err := localArchiveBacking(srcPath)
	if err != nil {
		return err
	}
	if backing != nil {
		defer func() { _ = backing.Close() }()
	}

	var password string
	for {
		err := rarPasswordError(backingPath, password, extractArchiveOnce(ctx, backingPath, destDir, password, reporter))
		if err == nil || !isArchivePasswordRetryError(err) {
			return err
		}
		password, err = promptArchivePasswordForRetry(ctx, filepath.Base(srcPath))
		if err != nil {
			return err
		}
	}
}

// markedNamesApp is satisfied by an App whose active panel exposes the
// explicitly marked items, without GetSelectedNames' fallback to the cursor
// entry. That fallback would make "nothing marked" indistinguishable from
// "the cursor item is marked", which is exactly the distinction
// actionTestArchive needs (f4#1250).
type markedNamesApp interface {
	GetMarkedNames() []string
}

// actionTestArchive verifies every regular member of the selected archive by
// reading it to completion, without writing anything to the panels. Password
// prompts behave like everywhere else in the plugin.
//
// When the archive is browsed with some of its members marked, only those
// members (and, for a marked directory, everything under it) are tested --
// the same restriction Shift+F2 already applies to extraction. With nothing
// marked the whole archive is tested, exactly as before (f4#1250).
func actionTestArchive(app vfs.App) {
	if !canOperateOnArchive(app) {
		// Same guard as actionExtractArchive, and for the same reason: Test
		// archive has no menu entry to dim at all (it is only ever reached
		// through the Shift+F3 global hotkey), so refusing silently here is
		// the only place this class of fix can land for it (f4#1356).
		return
	}
	srcPath, ok := resolveLocalArchivePath(app)
	if !ok {
		return
	}
	// Inside the archive, test with the password it was entered with: the
	// user has already typed it once, and extraction from the same panel
	// does not ask again either (#1250). The dialog still comes back if the
	// password does not open everything.
	var password string
	var selected map[string]bool
	if archiveVFS, ok := app.GetActivePanelVFS().(*ArchiveVFS); ok {
		password = archiveVFS.installedPassword()
		if marker, ok := app.(markedNamesApp); ok {
			selected = archiveVFS.selectedTestPaths(marker.GetMarkedNames())
		}
	}
	go func() {
		app.RunAdvancedProgressTask(" Testing... ", false, func(ctx context.Context, reporter vfs.TaskReporter) error {
			reporter.UpdateTransfer("Testing", filepath.Base(srcPath), -1, "", -1, "")
			return testArchiveStartingWith(withArchiveTestSelection(ctx, selected), srcPath, password, reporter)
		}, func(err error) { finishArchiveTest(app, srcPath, err) })
	}()
}

// finishArchiveTest reports how a test of the archive ended. A test the user
// stopped is not a failed one: the cancellation reaches here wrapped with the
// name of the member being read and joined with those of the other workers, so
// it is recognised by what it is and not by comparing the error (#1250).
func finishArchiveTest(app vfs.App, srcPath string, err error) {
	name := filepath.Base(srcPath)
	switch {
	case err == nil:
		go app.Message(" Test archive ", fmt.Sprintf("%s\nNo errors found.", name), []string{"&Ok"})
	case errors.Is(err, context.Canceled):
		go app.Message(" Test archive ", fmt.Sprintf("Test for %s has been interrupted by user.", name), []string{"&Ok"})
	default:
		go showArchiveTestFailure(app, srcPath, err)
	}
}

func testArchiveWithPasswordPrompt(ctx context.Context, srcPath string, reporter vfs.TaskReporter) error {
	return testArchiveStartingWith(ctx, srcPath, "", reporter)
}

// testArchiveStartingWith tests the archive with password first, and asks for
// another one only when that is missing or rejected.
func testArchiveStartingWith(ctx context.Context, srcPath, password string, reporter vfs.TaskReporter) error {
	// See extractArchiveWithPasswordPrompt: an SFX is tested from the copy
	// panel entry reads, so "enters fine" and "tests fine" cannot disagree.
	backingPath, backing, err := localArchiveBacking(srcPath)
	if err != nil {
		return err
	}
	if backing != nil {
		defer func() { _ = backing.Close() }()
	}

	for {
		err := rarPasswordError(backingPath, password, testArchiveOnce(ctx, srcPath, backingPath, password, reporter))
		if err == nil || !isArchivePasswordRetryError(err) {
			return err
		}
		password, err = promptArchivePasswordForRetry(ctx, filepath.Base(srcPath))
		if err != nil {
			return err
		}
	}
}

type archiveTestingReader struct {
	io.Reader
	read int64
}

func (r *archiveTestingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	atomic.AddInt64(&r.read, int64(n))
	return n, err
}

type archiveTestingReaderAtSeeker struct {
	*archiveTestingReader
	io.ReaderAt
	io.Seeker
}

func (r *archiveTestingReaderAtSeeker) ReadAt(p []byte, offset int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, offset)
	atomic.AddInt64(&r.read, int64(n))
	return n, err
}

func archiveTestingPercent(current, total int64) int {
	if total <= 0 {
		return -1
	}
	pct := int(float64(current) * 100 / float64(total))
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

// archiveTestingTotalPercent keeps the overall bar on screen for an archive
// that holds no data at all -- one of only empty files, say. Its testing pass
// is finished rather than of unknown length, which is what a hidden bar would
// otherwise say.
func archiveTestingTotalPercent(done, total int64, known bool) int {
	if known && total <= 0 {
		return 100
	}
	return archiveTestingPercent(done, total)
}

// archiveTestTotals is what the overall progress bar counts against: the
// uncompressed volume the archive says it holds, taken from the archive's own
// directory before anything is decoded. known is false when no such figure
// could be obtained, and the testing pass then falls back to a coarser
// measure.
type archiveTestTotals struct {
	bytes int64
	files int64
	known bool
}

// archiveTestSelectionKey carries the optional "test only these members"
// restriction through the context a test run already threads through every
// helper below. A context value is used instead of a parameter so that
// testArchiveStartingWith, testArchiveOnce, testZipOnce and
// collectArchiveTestTotals keep the signature every existing caller (and
// test) already uses, with the common case -- nothing marked, test
// everything -- unaffected (f4#1250).
type archiveTestSelectionKey struct{}

// withArchiveTestSelection attaches a "test only these members" restriction
// to ctx. A nil or empty selected means no restriction, matching today's
// "test the whole archive" behavior.
func withArchiveTestSelection(ctx context.Context, selected map[string]bool) context.Context {
	if len(selected) == 0 {
		return ctx
	}
	return context.WithValue(ctx, archiveTestSelectionKey{}, selected)
}

// archiveTestSelectionFromContext returns the restriction withArchiveTestSelection
// attached to ctx, or nil when the whole archive is being tested.
func archiveTestSelectionFromContext(ctx context.Context) map[string]bool {
	selected, _ := ctx.Value(archiveTestSelectionKey{}).(map[string]bool)
	return selected
}

// archiveTestMemberSelected reports whether the archive member named
// nameInArchive should be tested given the restriction ctx carries. It mirrors
// how copyBulkFrom's extractors decide which member a marked extraction
// copies: cleanArchiveExtractionPath rejects an unsafe name outright, and
// archiveExtractionPathSelected matches a marked directory's whole subtree,
// not only the directory entry itself.
func archiveTestMemberSelected(ctx context.Context, nameInArchive string) bool {
	selected := archiveTestSelectionFromContext(ctx)
	if selected == nil {
		return true
	}
	cleanName, err := cleanArchiveExtractionPath(nameInArchive)
	if err != nil || cleanName == "." || cleanName == "" {
		return false
	}
	return archiveExtractionPathSelected(cleanName, selected)
}

// archiveFormatListsWithoutDecoding reports whether a format can enumerate its
// members from a directory or a header instead of by decoding payloads: zip
// keeps a central directory, 7z a header, and rar a chain of file block
// headers that is walked by skipping over packed data. Tar has none of that,
// and neither do the compressed-tar combinations built on it, so listing one
// costs a full decode -- the testing pass must not pay for that twice just to
// label its progress bar.
func archiveFormatListsWithoutDecoding(format archives.Format) bool {
	switch format.(type) {
	case archives.Zip, *archives.Zip,
		archives.SevenZip, *archives.SevenZip,
		archives.Rar, *archives.Rar:
		return true
	}
	return false
}

// openArchiveTestStream opens srcPath and identifies it with the same password
// and RAR volume configuration the rest of the plugin applies, so that the
// listing pass and the testing pass see the same archive. The caller owns the
// returned file.
func openArchiveTestStream(ctx context.Context, srcPath, password string) (*archive.Input, archives.Format, io.Reader, error) {
	// archive.OpenInput reads the volumes of a split archive (name.7z.001,
	// name.7z.002, ...) as one stream; the first volume alone ends before the
	// 7z header does (issue #1179).
	f, err := archive.OpenInput(srcPath)
	if err != nil {
		return nil, nil, nil, err
	}
	format, stream, err := archives.Identify(ctx, srcPath, f)
	if err != nil {
		_ = f.Close() // Identification failed; nothing was read out of the archive.
		return nil, nil, nil, err
	}
	if configured, ok := configureRARArchiveFormat(format, srcPath, password); ok {
		format = configured
	} else {
		format, _ = archivePasswordFormat(format, password)
	}
	return f, format, stream, nil
}

// collectArchiveTestTotals adds up the size of every regular member the
// archive lists. Only a format that can be listed without decoding is walked,
// so this costs a header read rather than a second decompression pass.
//
// A password error is passed back so the caller can ask for one and retry.
// Every other failure only leaves the totals unknown: testing a damaged
// archive is precisely what the operation is for, and it has to run even when
// the directory cannot be read.
func collectArchiveTestTotals(ctx context.Context, srcPath, password string) (archiveTestTotals, error) {
	f, format, stream, err := openArchiveTestStream(ctx, srcPath, password)
	if err != nil {
		if isArchivePasswordRetryError(err) {
			return archiveTestTotals{}, err
		}
		return archiveTestTotals{}, nil
	}
	defer func() { _ = f.Close() }()

	extractor, ok := format.(archives.Extractor)
	if !ok || !archiveFormatListsWithoutDecoding(format) {
		return archiveTestTotals{}, nil
	}

	var (
		mu      sync.Mutex
		totals  archiveTestTotals
		unsized bool
	)
	// 7z reports its members from several goroutines at once, one per
	// compression stream, so the accumulator below is locked.
	err = extractor.Extract(ctx, stream, func(ctx context.Context, info archives.FileInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !archiveTestMemberSelected(ctx, info.NameInArchive) {
			return nil
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			return nil
		}
		size := info.Size()
		mu.Lock()
		if size < 0 {
			unsized = true
		} else {
			totals.bytes += size
			totals.files++
		}
		mu.Unlock()
		return nil
	})
	if err != nil {
		if isArchivePasswordRetryError(err) {
			return archiveTestTotals{}, err
		}
		return archiveTestTotals{}, nil
	}
	if unsized {
		return archiveTestTotals{}, nil
	}
	totals.known = true
	return totals, nil
}

// testZipOnce tests every member of a zip archive through unxed/zip, the
// reader the panel uses for zip everywhere else. Its reader checks each member
// against the checksum the archive stores for it, joins the volumes of a split
// archive by the name of any one of them, and reads an archive that sits
// behind an executable stub where it lies.
func testZipOnce(ctx context.Context, srcPath, backingPath, password string, reporter vfs.TaskReporter) error {
	reader, err := zip.OpenReaderWithPassword(backingPath, password)
	if err != nil {
		return err
	}
	defer func() { _ = reader.Close() }()

	var total int64
	for _, member := range reader.File {
		if member.FileInfo().IsDir() || !archiveTestMemberSelected(ctx, member.Name) {
			continue
		}
		// #nosec G115 -- a size above MaxInt64 does not fit in the archive
		total += int64(member.UncompressedSize64)
	}

	var tested int64
	startTime := time.Now()
	reportProgress := func(name string, current, size int64) {
		elapsed := time.Since(startTime)
		speed := int64(0)
		if elapsed > 0 {
			speed = int64(float64(tested) / elapsed.Seconds())
		}
		reporter.UpdateTransfer("Testing", name, archiveTestingPercent(current, size),
			fmt.Sprintf("Total: %s / %s", formatSize(tested), formatSize(total)),
			archiveTestingTotalPercent(tested, total, true), formatSize(speed)+"/s")
	}
	reportProgress(filepath.Base(srcPath), 0, 1)

	var failures []error
	buf := make([]byte, 128*1024)
	for _, member := range reader.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !archiveTestMemberSelected(ctx, member.Name) {
			continue
		}
		if member.FileInfo().IsDir() {
			reportProgress(member.Name, -1, 0)
			continue
		}
		// #nosec G115 -- see above
		memberSize := int64(member.UncompressedSize64)
		rc, openErr := member.Open()
		if openErr != nil {
			reportProgress(member.Name, 0, memberSize)
			failures = append(failures, fmt.Errorf("%s: %w", member.Name, openErr))
			continue
		}
		var memberBytes int64
		var readErr error
		for {
			if err := ctx.Err(); err != nil {
				readErr = err
				break
			}
			n, err := rc.Read(buf)
			if n > 0 {
				memberBytes += int64(n)
				tested += int64(n)
				reportProgress(member.Name, memberBytes, memberSize)
			}
			if err != nil {
				if err != io.EOF {
					readErr = err
				}
				break
			}
		}
		closeErr := rc.Close()
		if failure := errors.Join(readErr, closeErr); failure != nil {
			failures = append(failures, fmt.Errorf("%s: %w", member.Name, failure))
		}
	}
	if len(failures) == 0 {
		if total < tested {
			total = tested
		}
		reporter.UpdateTransfer("Testing", filepath.Base(srcPath), 100,
			fmt.Sprintf("Total: %s / %s", formatSize(tested), formatSize(total)), 100, "")
	}
	return errors.Join(failures...)
}

// testArchiveOnce tests the archive stored at backingPath. srcPath is the
// archive as the user sees it and only names it in progress updates; the two
// differ for a self-extracting archive (see localArchiveBacking).
func testArchiveOnce(ctx context.Context, srcPath, backingPath, password string, reporter vfs.TaskReporter) error {
	if archive.DetectFormat(backingPath) == "zip" {
		return testZipOnce(ctx, srcPath, backingPath, password, reporter)
	}

	totals, err := collectArchiveTestTotals(ctx, backingPath, password)
	if err != nil {
		return err
	}

	f, format, stream, err := openArchiveTestStream(ctx, backingPath, password)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	archiveSize := f.Size()

	extractor, ok := format.(archives.Extractor)
	if !ok {
		return fmt.Errorf("format %T does not support testing", format)
	}

	countedReader := &archiveTestingReader{Reader: stream}
	var countedStream io.Reader = countedReader
	if readerAt, ok := stream.(io.ReaderAt); ok {
		if seeker, ok := stream.(io.Seeker); ok {
			countedStream = &archiveTestingReaderAtSeeker{
				archiveTestingReader: countedReader,
				ReaderAt:             readerAt,
				Seeker:               seeker,
			}
		}
	}
	// testedBytes counts the data read out of the members themselves. That is
	// what the overall bar shows whenever the archive told us how much it
	// holds; counting consumed archive bytes instead pins the bar at 100% on
	// formats whose decoder re-reads and seeks around its input, 7z among
	// them. 7z also hands members to several goroutines at once, so the
	// counter is atomic.
	var testedBytes int64
	overallProgress := func() (done, total int64) {
		if totals.known {
			return atomic.LoadInt64(&testedBytes), totals.bytes
		}
		// Nothing to count against: fall back to how much of the archive file
		// has been consumed. The formats that land here are read front to
		// back, so that figure still climbs steadily.
		return atomic.LoadInt64(&countedReader.read), archiveSize
	}
	startTime := time.Now()
	// Reading the counter and delivering the update are two separate steps,
	// and 7z runs this callback on one goroutine per compression stream. The
	// counter itself only grows, but without a lock around both steps a
	// goroutine that read the smaller figure can still reach the reporter
	// last, and the overall bar then jumps backwards even though nothing was
	// un-tested. Holding one lock across the read and the call makes the
	// order the reporter sees the order the counter actually went through.
	var reportMu sync.Mutex
	reportProgress := func(name string, current, size int64) {
		reportMu.Lock()
		defer reportMu.Unlock()
		done, total := overallProgress()
		elapsed := time.Since(startTime)
		speed := int64(0)
		if elapsed > 0 {
			speed = int64(float64(done) / elapsed.Seconds())
		}
		totalText := fmt.Sprintf("Total: %s / %s", formatSize(done), formatSize(total))
		reporter.UpdateTransfer("Testing", name, archiveTestingPercent(current, size), totalText,
			archiveTestingTotalPercent(done, total, totals.known), formatSize(speed)+"/s")
	}
	reportProgress(filepath.Base(srcPath), 0, 1)

	var failuresMu sync.Mutex
	var failures []error
	addFailure := func(failure error) {
		failuresMu.Lock()
		failures = append(failures, failure)
		failuresMu.Unlock()
	}
	err = extractor.Extract(ctx, countedStream, func(ctx context.Context, info archives.FileInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !archiveTestMemberSelected(ctx, info.NameInArchive) {
			return nil
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			reportProgress(info.NameInArchive, -1, 0)
			return nil
		}

		member, openErr := info.Open()
		if openErr != nil {
			reportProgress(info.NameInArchive, 0, info.Size())
			addFailure(fmt.Errorf("%s: %w", info.NameInArchive, openErr))
			return nil
		}

		memberSize := info.Size()
		var memberBytes int64
		var readErr error
		buf := make([]byte, 128*1024)
		for {
			if err := ctx.Err(); err != nil {
				readErr = err
				break
			}
			n, err := member.Read(buf)
			if n > 0 {
				memberBytes += int64(n)
				atomic.AddInt64(&testedBytes, int64(n))
				reportProgress(info.NameInArchive, memberBytes, memberSize)
			}
			if err != nil {
				if err != io.EOF {
					readErr = err
				}
				break
			}
		}
		closeErr := member.Close()
		if failure := errors.Join(readErr, closeErr); failure != nil {
			addFailure(fmt.Errorf("%s: %w", info.NameInArchive, failure))
		}
		return nil
	})
	if err != nil {
		addFailure(err)
	}
	failuresMu.Lock()
	defer failuresMu.Unlock()
	if len(failures) == 0 {
		done, total := overallProgress()
		if !totals.known {
			done = archiveSize
		}
		if total < done {
			// A member that held more data than its header promised: report
			// what was actually read rather than a bar past its own end.
			total = done
		}
		reportMu.Lock()
		reporter.UpdateTransfer("Testing", filepath.Base(srcPath), 100,
			fmt.Sprintf("Total: %s / %s", formatSize(done), formatSize(total)), 100, "")
		reportMu.Unlock()
	}
	return errors.Join(failures...)
}

// archiveTestFailureButtons are the choices of the test failure report. Each
// needs a hotkey of its own: with "&Copy list" and "&Close" both on C, the key
// could only ever copy and never close (issue #1179).
var archiveTestFailureButtons = []string{"Copy &list", "&Close"}

func showArchiveTestFailure(app vfs.App, srcPath string, err error) {
	report := formatArchiveTestFailure(srcPath, err)
	if app.Message(" Test archive ", report, archiveTestFailureButtons) == 0 {
		go vtui.SetClipboard(report)
	}
}

func formatArchiveTestFailure(srcPath string, err error) string {
	return fmt.Sprintf("Test failed for %s:\n%s", filepath.Base(srcPath), err)
}

func extractArchiveOnce(ctx context.Context, srcPath, destDir, password string, reporter vfs.TaskReporter) error {
	ex, err := archive.NewExtractor(srcPath, destDir, archive.Options{Xattrs: false, SafeWrites: true, Password: password})
	if err != nil {
		return err
	}
	defer func() {
		_ = ex.Close() // Extraction is complete; the archive input is read-only.
	}()

	done := make(chan struct{})
	tickerDone := make(chan struct{})
	defer func() {
		close(done)
		<-tickerDone
	}()
	startTime := time.Now()

	showProgress := func() {
		bytes, entries := ex.Written()
		elapsed := time.Since(startTime)
		speed := float64(0)
		if elapsed.Seconds() > 0 {
			speed = float64(bytes) / elapsed.Seconds()
		}
		speedStr := formatSize(int64(speed)) + "/s"

		elapsedStr := fmt.Sprintf("Time: %02d:%02d:%02d", int(elapsed.Hours()), int(elapsed.Minutes())%60, int(elapsed.Seconds())%60)

		// Нам также нужно поправить и второе вхождение в actionAddArchive:
		timeSpeedText := fmt.Sprintf("%-16s %-21s %15s", elapsedStr, "", speedStr)

		totalText := fmt.Sprintf("Total: %s", formatSize(bytes))

		currFile := fmt.Sprintf("%d files", entries)
		if fp, ok := ex.(interface{ CurrentFile() string }); ok {
			if name := fp.CurrentFile(); name != "" {
				currFile = name
			}
		}

		reporter.UpdateTransfer("Extracting", currFile, -1, totalText, -1, timeSpeedText)
	}
	showProgress()

	go func() {
		defer close(tickerDone)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				showProgress()
			}
		}
	}()

	if err := ex.Extract(ctx); err != nil {
		return err
	}
	return validateExtracted7z(ctx, srcPath, destDir, password)
}

// validateExtracted7z checks the uncompressed size and CRC recorded in a 7z
// header against the files written by zipper.  7z permits encrypting payloads
// while leaving headers visible; with a wrong password some small stored files
// can therefore be produced as an empty, successful extraction.  The normal
// extractor has no error to trigger a retry in that case, while the header
// checksum gives us a reliable postcondition for the password attempt.
func validateExtracted7z(ctx context.Context, srcPath, destDir, password string) error {
	// The first volume of a split archive, name.7z.001, is a 7z archive too.
	name := srcPath
	if filepath.Ext(name) == ".001" {
		name = strings.TrimSuffix(name, ".001")
	}
	if !strings.EqualFold(filepath.Ext(name), ".7z") {
		return nil
	}

	f, err := archive.OpenInput(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()

	format, stream, err := archives.Identify(ctx, srcPath, f)
	if err != nil {
		return err
	}
	format, _ = archivePasswordFormat(format, password)
	extractor, ok := format.(archives.Extractor)
	if !ok {
		return nil
	}

	return extractor.Extract(ctx, stream, func(ctx context.Context, info archives.FileInfo) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			return nil
		}

		var header sevenzip.FileHeader
		switch value := info.Header.(type) {
		case sevenzip.FileHeader:
			header = value
		case *sevenzip.FileHeader:
			if value == nil {
				return nil
			}
			header = *value
		default:
			return nil
		}
		target, err := validatedArchiveOutputPath(destDir, info.NameInArchive)
		if err != nil {
			return err
		}
		stat, err := os.Stat(target)
		if err != nil {
			return fmt.Errorf("%w: output file is missing: %v", newArchivePasswordValidationError("%s", info.NameInArchive), err)
		}
		if stat.Size() != int64(header.UncompressedSize) {
			return newArchivePasswordValidationError("%s: extracted %d bytes, want %d", info.NameInArchive, stat.Size(), header.UncompressedSize)
		}
		if header.CRC32 == 0 {
			return nil
		}

		out, err := os.Open(target)
		if err != nil {
			return err
		}
		h := crc32.NewIEEE()
		_, copyErr := io.Copy(h, out)
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if h.Sum32() != header.CRC32 {
			return newArchivePasswordValidationError("%s: extracted data checksum does not match", info.NameInArchive)
		}
		return nil
	})
}

func validatedArchiveOutputPath(destDir, name string) (string, error) {
	cleanName := filepath.Clean(filepath.FromSlash(name))
	if cleanName == "." || filepath.IsAbs(cleanName) || cleanName == ".." || strings.HasPrefix(cleanName, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("unsafe archive entry path %q", name)
	}

	base, err := filepath.Abs(destDir)
	if err != nil {
		return "", fmt.Errorf("resolve extraction destination: %w", err)
	}
	target, err := filepath.Abs(filepath.Join(base, cleanName))
	if err != nil {
		return "", fmt.Errorf("resolve extraction target: %w", err)
	}
	relative, err := filepath.Rel(base, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("archive entry path escapes extraction destination: %q", name)
	}
	return target, nil
}

func actionAddArchive(app vfs.App) {
	activeVfs := app.GetActivePanelVFS()
	if activeVfs == nil {
		return
	}

	names := app.GetSelectedNames()
	// The parent row is navigation, not an archive input. Treating ".." as a
	// selected file opened the archive prompt for an invalid operation and
	// could leave a modal overlay without a useful target (#983).
	validNames := make([]string, 0, len(names))
	for _, name := range names {
		if name != ".." {
			validNames = append(validNames, name)
		}
	}
	names = validNames
	if len(names) == 0 {
		return
	}

	// GetSelectedNames already folds "nothing marked" into the item under the
	// cursor (see its doc comment), so a single name here covers both "one
	// item marked" and "nothing marked" -- in either case the suggested
	// archive name should be that item's own name, not the panel directory's
	// (f4#1504). Only an explicit multi-selection keeps the old directory-
	// derived suggestion, since there is no single item to name it after.
	var arcName string
	sourceIsFile := false
	if len(names) == 1 {
		arcName = names[0]
		if info, err := activeVfs.Stat(context.Background(), activeVfs.Join(activeVfs.GetPath(), names[0])); err == nil {
			sourceIsFile = !info.IsDir
		}
	} else {
		arcName = activeVfs.Base(activeVfs.GetPath())
		if arcName == "." || arcName == "" {
			arcName = "archive"
		}
	}
	arcName += ".zip"

	// What was marked is unmarked once it is in the archive, as after a
	// copy (f4#2002).
	selection := captureAddArchiveSelection(app, names)

	// The window with the format, level, method and solid (f4#2002) in
	// place of the plain name prompt.
	showAddArchiveDialog(app, arcName, sourceIsFile, func(settings addArchiveSettings) {
		name := settings.Name
		opts := settings.options()
		fullArcPath := activeVfs.Join(activeVfs.GetPath(), name)

		go func() {
			var absArcPath string
			if osvfs, ok := activeVfs.(*vfs.OSVFS); ok {
				absArcPath, _ = osvfs.Abs(fullArcPath)
			} else {
				absArcPath = fullArcPath
			}

			isBusy := false
			if _, active := activeOps.Load(absArcPath); active {
				isBusy = true
			} else if !vfs.GlobalArchiveLockManager.TryLock(absArcPath) {
				isBusy = true
			} else {
				vfs.GlobalArchiveLockManager.Unlock(absArcPath)
			}

			waitLock := true
			if isBusy {
				res := app.Message(" Archive Busy ", "This archive is currently being processed.\nRunning multiple operations simultaneously may severely degrade performance.", []string{"&Queue", "&Parallel", "&Cancel"})
				if res == 2 || res < 0 {
					return
				}
				waitLock = (res == 0)
			}

			if _, err := activeVfs.Stat(context.Background(), settings.archiveFile(fullArcPath)); err == nil {
				msg := "The target archive already exists.\nDo you want to overwrite it?"
				if app.Message(" Warning ", msg, []string{"&Yes", "&No"}) != 0 {
					return
				}
			}

			// archived is what went into the archive and skipped what could
			// not be read, for "Delete files after archiving" and "Skip files
			// that cannot be read" (f4#2002, part 4).
			var archived map[string]os.FileInfo
			var walkedDirs []string
			skipped := 0
			writeArchive := func(ctx context.Context, reporter vfs.TaskReporter) (retErr error) {
				if waitLock {
					reporter.UpdateTransfer("Waiting", "in queue...", -1, "", -1, "")
					vfs.GlobalArchiveLockManager.Lock(absArcPath)
					defer vfs.GlobalArchiveLockManager.Unlock(absArcPath)
				}
				reporter.UpdateTransfer("Archiving", "files...", -1, "", -1, "")

				fileMap := make(map[string]os.FileInfo)
				var totalBytes int64
				for _, n := range names {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					reporter.UpdateScan(n, int64(len(fileMap)), 0)

					fullPath := activeVfs.Join(activeVfs.GetPath(), n)
					if osvfs, ok := activeVfs.(*vfs.OSVFS); ok {
						absPath, _ := osvfs.Abs(fullPath)
						if err := filepath.Walk(absPath, func(p string, fi os.FileInfo, e error) error {
							if e == nil && settings.SkipUnreadable && fi.Mode().IsRegular() {
								e = checkReadable(p)
							}
							if e != nil {
								if !settings.SkipUnreadable {
									return e
								}
								skipped++
								if fi != nil && fi.IsDir() && p != absPath {
									return filepath.SkipDir
								}
								return nil
							}
							if fi.IsDir() {
								walkedDirs = append(walkedDirs, p)
							}
							if !settings.wants(fi) {
								return nil
							}
							fileMap[p] = fi
							if !fi.IsDir() {
								totalBytes += fi.Size()
							}
							return nil
						}); err != nil {
							return fmt.Errorf("scan %q for archiving: %w", n, err)
						}
					}
				}

				archived = fileMap
				a, err := archive.NewArchiver(fullArcPath, activeVfs.GetPath(), opts)
				if err != nil {
					return err
				}
				defer func() {
					retErr = joinArchiveCloseError(retErr, a.Close())
				}()

				done := make(chan struct{})
				defer close(done)
				startTime := time.Now()

				showProgress := func() {
					bytes, entries := a.Written()
					elapsed := time.Since(startTime)
					speed := float64(0)
					if elapsed.Seconds() > 0 {
						speed = float64(bytes) / elapsed.Seconds()
					}

					pct := -1
					if totalBytes > 0 {
						pct = int((bytes * 100) / totalBytes)
					}
					if pct > 100 {
						pct = 100
					}

					speedStr := formatSize(int64(speed)) + "/s"

					etaStr := "Remaining: ??:??:??"
					if totalBytes > 0 && bytes > 0 && elapsed.Seconds() > 0.5 {
						ratio := float64(bytes) / float64(totalBytes)
						etaSecs := (elapsed.Seconds() / ratio) - elapsed.Seconds()
						if etaSecs >= 0 && etaSecs < 3600*100 {
							etaDur := time.Duration(etaSecs * float64(time.Second))
							etaStr = fmt.Sprintf("Remaining: %02d:%02d:%02d", int(etaDur.Hours()), int(etaDur.Minutes())%60, int(etaDur.Seconds())%60)
						}
					}

					elapsedStr := fmt.Sprintf("Time: %02d:%02d:%02d", int(elapsed.Hours()), int(elapsed.Minutes())%60, int(elapsed.Seconds())%60)
					timeSpeedText := fmt.Sprintf("%-16s %-21s %15s", elapsedStr, etaStr, speedStr)

					totalText := fmt.Sprintf("Total: %s / %s", formatSize(bytes), formatSize(totalBytes))

					reporter.UpdateTransfer("Archiving", fmt.Sprintf("%d files", entries), -1, totalText, pct, timeSpeedText)
				}
				showProgress()

				go func() {
					ticker := time.NewTicker(100 * time.Millisecond)
					defer ticker.Stop()
					for {
						select {
						case <-ctx.Done():
							return
						case <-done:
							return
						case <-ticker.C:
							showProgress()
						}
					}
				}()

				return a.Archive(ctx, fileMap)
			}
			app.RunAdvancedProgressTask(" Archiving... ", false, func(ctx context.Context, reporter vfs.TaskReporter) error {
				if err := writeArchive(ctx, reporter); err != nil {
					return err
				}
				// A format whose archiver writes no volumes is cut into
				// them once it is complete (f4#2002, part 3).
				if settings.postSplit() {
					reporter.UpdateTransfer("Archiving", "volumes...", -1, "", -1, "")
					if err := splitIntoVolumes(ctx, absArcPath, settings.VolumeSize); err != nil {
						return err
					}
				} else if settings.VolumeSize > 0 {
					if err := collapseSingleVolume(absArcPath); err != nil {
						return err
					}
				}
				if settings.DeleteAfter {
					reporter.UpdateTransfer("Archiving", "deleting...", -1, "", -1, "")
					return deleteArchived(archived, walkedDirs)
				}
				return nil
			}, func(err error) {
				if err != nil && err != context.Canceled {
					go app.Message(" Error ", fmt.Sprintf("Archiving failed:\n%v", err), []string{"&Ok"})
				} else if err == nil && skipped > 0 {
					go app.Message(vtui.Msg("Archive.Add.Title"), fmt.Sprintf(vtui.Msg("Archive.Add.Skipped"), skipped), []string{"&Ok"})
				}
				if err == nil {
					target := settings.archiveFile(name)
					if _, statErr := os.Stat(absArcPath); statErr == nil {
						target = name // it came out as one volume
					}
					app.SetPendingSelection(target)
					for _, token := range selection {
						token.Clear()
					}
				}
				app.RefreshAll()
			})
		}()
	})
}

func (p *ArchivePlugin) Close() error {
	registrations := p.registrations
	p.registrations = nil
	for index := len(registrations) - 1; index >= 0; index-- {
		registrations[index].Unregister()
	}
	closeSharedArchiveMaterializations()
	return nil
}
func (p *ArchivePlugin) GetName() string { return "Archive Support" }
