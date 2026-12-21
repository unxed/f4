//go:build windows

package wpd

import (
	"context"
	"fmt"
	"runtime"

	"github.com/zzl/go-win32api/v2/win32"
)

// withCOMApartment runs fn on a thread initialized as a COM single-threaded
// apartment. WPD interface pointers are apartment-bound, so callers must keep
// creation, use, and release of those pointers inside fn.
func withCOMApartment(ctx context.Context, operation string, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hr := win32.CoInitializeEx(nil, win32.COINIT_APARTMENTTHREADED)
	if win32.FAILED(hr) {
		return fmt.Errorf("%s: initialize COM apartment: %s", operation, win32.HRESULT_ToString(hr))
	}
	defer win32.CoUninitialize()

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	return ctx.Err()
}
