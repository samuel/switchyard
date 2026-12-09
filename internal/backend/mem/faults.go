package mem

import (
	"context"
	"time"

	"samuelks.com/switchyard/internal/vfs"
)

// Faults configures fault injection for an FS instance.
type Faults struct {
	// Latency is added before every operation and every Read and Write call. Canceling
	// the context interrupts it.
	Latency time.Duration
	// Inject is called before every operation; a non-nil result fails it, wrapped in an
	// *fs.PathError. op is the method name in lower case ("stat", "list", "open",
	// "create", "mkdir", "remove", "rename", "copy", "removeall", "cantrash", "trash",
	// "chmod", "chown", "chtimes", "symlink", "readlink", "hash", "action"), or "read",
	// "write", and "close" for reader and writer calls. off is the byte offset for "read"
	// and "write", and 0 otherwise. Return vfs.ErrConnection to simulate a dropped
	// connection; failing "write" after some offset simulates a partial write.
	Inject func(op, p string, off int64) error
}

// SetFaults replaces the instance's fault configuration. It is safe to call while
// operations run.
func (f *FS) SetFaults(faults Faults) {
	f.faults.Store(&faults)
}

// fault applies the context check, latency, and injected error for one call.
func (f *FS) fault(ctx context.Context, op, p string, off int64) error {
	if err := ctx.Err(); err != nil {
		return vfs.PathError(op, p, err)
	}
	faults := f.faults.Load()
	if faults == nil {
		return nil
	}
	if faults.Latency > 0 {
		t := time.NewTimer(faults.Latency)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return vfs.PathError(op, p, ctx.Err())
		}
	}
	if faults.Inject != nil {
		if err := faults.Inject(op, p, off); err != nil {
			return vfs.PathError(op, p, err)
		}
	}
	return nil
}
