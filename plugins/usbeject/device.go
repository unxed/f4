package usbeject

import (
	"context"
	"errors"
	"slices"
)

type volume struct {
	ID   string // stable volume identity for revalidation
	Path string // empty for an unmounted volume
}

type device struct {
	ID      string // attachment identity, not a drive letter or BSD disk number
	Name    string
	Address string
	Storage bool
	Volumes []volume
}

type backend interface {
	list(context.Context, bool) ([]device, error)
	eject(context.Context, device) error
}

var errDeviceChanged = errors.New("USB device changed")

func ejectCurrent(ctx context.Context, os backend, selected device) error {
	devices, err := os.list(ctx, !selected.Storage)
	if err != nil {
		return err
	}
	for _, current := range devices {
		if current.ID != selected.ID || current.Storage != selected.Storage ||
			current.Address != selected.Address || !sameVolumes(current.Volumes, selected.Volumes) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return os.eject(ctx, current)
	}
	return errDeviceChanged
}

func sameVolumes(a, b []volume) bool {
	sorted := func(volumes []volume) []volume {
		out := slices.Clone(volumes)
		slices.SortFunc(out, func(a, b volume) int {
			if a.ID < b.ID {
				return -1
			}
			if a.ID > b.ID {
				return 1
			}
			if a.Path < b.Path {
				return -1
			}
			if a.Path > b.Path {
				return 1
			}
			return 0
		})
		return out
	}
	return slices.Equal(sorted(a), sorted(b))
}
