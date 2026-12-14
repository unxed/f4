package usbeject

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ebitengine/purego"
)

type arbitrationAPI struct {
	matchBSD       func(uint32, uint32, string) uintptr
	matchService   func(uint32, uintptr) uint32
	releaseService func(uint32) int32
	registryID     func(uint32, *uint64) int32
	newSession     func(uintptr) uintptr
	schedule       func(uintptr, uintptr, uintptr)
	unschedule     func(uintptr, uintptr, uintptr)
	newDisk        func(uintptr, uintptr, uint32) uintptr
	unmount        func(uintptr, uint32, uintptr, uintptr)
	ejectDisk      func(uintptr, uint32, uintptr, uintptr)
	dissentStatus  func(uintptr) int32
	dissentString  func(uintptr) uintptr
	release        func(uintptr)
	newString      func(uintptr, string, uint32) uintptr
	stringCString  func(uintptr, *byte, int64, uint32) bool
	runLoop        func() uintptr
	runLoopOnce    func(uintptr, float64, bool) int32

	callback uintptr
	ticket   atomic.Uintptr
	pending  sync.Map // ticket -> chan error
}

var diskArbitration = sync.OnceValues(loadDiskArbitration)

func loadDiskArbitration() (*arbitrationAPI, error) {
	a := &arbitrationAPI{}
	bind := func(framework string, entries map[string]any) error {
		library, err := purego.Dlopen("/System/Library/Frameworks/"+framework+".framework/"+framework, purego.RTLD_LAZY|purego.RTLD_LOCAL)
		if err != nil {
			return err
		}
		for name, fn := range entries {
			sym, err := purego.Dlsym(library, name)
			if err != nil {
				return err
			}
			purego.RegisterFunc(fn, sym)
		}
		return nil
	}
	if err := bind("IOKit", map[string]any{
		"IOBSDNameMatching": &a.matchBSD, "IOServiceGetMatchingService": &a.matchService,
		"IOObjectRelease": &a.releaseService, "IORegistryEntryGetRegistryEntryID": &a.registryID,
	}); err != nil {
		return nil, err
	}
	if err := bind("CoreFoundation", map[string]any{
		"CFRelease": &a.release, "CFStringCreateWithCString": &a.newString, "CFStringGetCString": &a.stringCString,
		"CFRunLoopGetCurrent": &a.runLoop, "CFRunLoopRunInMode": &a.runLoopOnce,
	}); err != nil {
		return nil, err
	}
	if err := bind("DiskArbitration", map[string]any{
		"DASessionCreate": &a.newSession, "DASessionScheduleWithRunLoop": &a.schedule,
		"DASessionUnscheduleFromRunLoop": &a.unschedule, "DADiskCreateFromIOMedia": &a.newDisk,
		"DADiskUnmount": &a.unmount, "DADiskEject": &a.ejectDisk,
		"DADissenterGetStatus": &a.dissentStatus, "DADissenterGetStatusString": &a.dissentString,
	}); err != nil {
		return nil, err
	}
	a.callback = purego.NewCallback(a.completed)
	return a, nil
}

func (a *arbitrationAPI) openMedia(name string) uint32 {
	matching := a.matchBSD(0, 0, name)
	if matching == 0 {
		return 0
	}
	return a.matchService(0, matching) // IOKit consumes the matching dictionary.
}

func (a *arbitrationAPI) mediaIdentity(media uint32) string {
	var id uint64
	if a.registryID(media, &id) != 0 || id == 0 {
		return ""
	}
	return strconv.FormatUint(id, 16)
}

func (a *arbitrationAPI) identity(name string) string {
	media := a.openMedia(name)
	if media == 0 {
		return ""
	}
	defer a.releaseService(media)
	return a.mediaIdentity(media)
}

func (a *arbitrationAPI) eject(ctx context.Context, b darwinBackend, d device) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	media := a.openMedia(d.Address)
	if media == 0 {
		return errDeviceChanged
	}
	defer a.releaseService(media)
	if a.mediaIdentity(media) != d.ID {
		return errDeviceChanged
	}

	session := a.newSession(0)
	if session == 0 {
		return errors.New("could not create Disk Arbitration session")
	}
	defer a.release(session)
	mode := a.newString(0, "kCFRunLoopDefaultMode", 0x08000100)
	if mode == 0 {
		return errors.New("could not create Disk Arbitration run loop mode")
	}
	defer a.release(mode)
	loop := a.runLoop()
	a.schedule(session, loop, mode)
	defer a.unschedule(session, loop, mode)

	disk := a.newDisk(0, session, media)
	if disk == 0 {
		return errDeviceChanged
	}
	defer a.release(disk)
	if a.identity(d.Address) != d.ID {
		return errDeviceChanged
	}

	// Once submitted, wait for the OS result. Canceling the Go wait would
	// not cancel the operation in diskarbitrationd.
	if err := a.request(mode, func(ticket uintptr) { a.unmount(disk, 1, a.callback, ticket) }); err != nil {
		return fmt.Errorf("unmount: %w", err)
	}

	current, err := b.list(context.Background(), false)
	if err != nil {
		return fmt.Errorf("volumes unmounted, but eject could not be verified: %w", err)
	}
	for _, candidate := range current {
		if candidate.ID != d.ID || candidate.Address != d.Address {
			continue
		}
		for _, vol := range candidate.Volumes {
			if vol.Path != "" {
				return errors.New("eject stopped because a volume is still mounted")
			}
		}
		if a.identity(d.Address) != d.ID {
			break
		}
		if err := a.request(mode, func(ticket uintptr) { a.ejectDisk(disk, 0, a.callback, ticket) }); err != nil {
			return fmt.Errorf("volumes unmounted, but eject failed: %w", err)
		}
		return nil
	}
	return errors.New("volumes unmounted, but the original USB disk could not be verified for eject")
}

func (a *arbitrationAPI) request(mode uintptr, submit func(uintptr)) error {
	result := make(chan error, 1)
	ticket := a.ticket.Add(1)
	a.pending.Store(ticket, result)
	defer a.pending.Delete(ticket)
	submit(ticket)
	deadline := time.Now().Add(time.Minute)
	for time.Now().Before(deadline) {
		a.runLoopOnce(mode, 0.1, true)
		select {
		case err := <-result:
			return err
		default:
		}
	}
	return errors.New("Disk Arbitration did not report the outcome")
}

func (a *arbitrationAPI) completed(_ uintptr, dissenter, ticket uintptr) {
	entry, ok := a.pending.LoadAndDelete(ticket)
	if !ok {
		return
	}
	result := entry.(chan error)
	if dissenter == 0 {
		result <- nil
		return
	}
	status := uint32(a.dissentStatus(dissenter)) // #nosec G115 -- display the 32-bit DAReturn bit pattern.
	message := a.dissentString(dissenter)
	var data [1024]byte
	if message != 0 && a.stringCString(message, &data[0], int64(len(data)), 0x08000100) {
		for i, v := range data {
			if v == 0 {
				result <- fmt.Errorf("%s (Disk Arbitration 0x%x)", displayText(string(data[:i])), status)
				return
			}
		}
	}
	result <- fmt.Errorf("Disk Arbitration refused the request (0x%x)", status)
}
