// Package local implements vfs on the local disk.
//
// Backend paths map directly to OS paths on Unix. On Windows the volume is the first
// element ("/C:/Users" is "C:\Users"); Windows is built but not supported.
//
// Writes go to a hidden temporary file in the destination directory, which is synced and
// renamed into place on Close, so an aborted or canceled write leaves nothing behind.
// Resumed writes (CreateOptions.Offset) append to the existing file in place instead.
package local

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"

	"samuelks.com/switchyard/internal/vfs"
)

const listBatch = 256

// Options configures the local backend.
type Options struct {
	// TrashDir, when set, is used as the home trash in the freedesktop.org layout instead
	// of the platform's trash. Entries on other volumes still go to that volume's trash.
	TrashDir string
}

// FS is the local disk. It is safe for concurrent use.
type FS struct {
	home   string
	trash  trasher // nil where trashing isn't supported
	closed atomic.Bool
}

// trasher is a platform trash implementation working on OS paths.
type trasher interface {
	canTrash(osp string) (bool, error)
	// trash moves osp to the trash and returns its path there.
	trash(osp string) (string, error)
}

// New returns the local disk backend.
func New(opts Options) *FS {
	home := "/"
	if h, err := os.UserHomeDir(); err == nil {
		home = vfs.LocalPath(h)
	}
	return &FS{home: home, trash: newTrash(opts)}
}

// Info implements vfs.FS. Case and normalization sensitivity follow the platform default
// (APFS on macOS, case-sensitive file systems on Linux), not the volume.
func (f *FS) Info() vfs.Info {
	darwin := runtime.GOOS == "darwin"
	return vfs.Info{
		Scheme: "file",
		Name:   "Local disk",
		Home:   f.home,
		Caps: vfs.Caps{
			ListCache:                vfs.ListCacheNone,
			CaseInsensitive:          darwin,
			NormalizationInsensitive: darwin,
			PreservesModTime:         true,
			AtomicRename:             true,
			OpenOffset:               true,
			CreateOffset:             true,
			MaxPathLen:               maxPathLen,
			MaxNameLen:               255,
		},
	}
}

// osPath converts a clean backend path to an OS path.
func osPath(p string) string {
	if runtime.GOOS == "windows" {
		return filepath.FromSlash(strings.TrimPrefix(p, "/"))
	}
	return p
}

// begin runs the checks every operation starts with.
func (f *FS) begin(ctx context.Context, op string, paths ...string) error {
	p := ""
	if len(paths) > 0 {
		p = paths[0]
	}
	if f.closed.Load() {
		return vfs.PathError(op, p, vfs.ErrClosed)
	}
	for _, p := range paths {
		if err := vfs.CheckPath(op, p); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return vfs.PathError(op, p, err)
	}
	return nil
}

// Stat implements vfs.FS.
func (f *FS) Stat(ctx context.Context, p string) (vfs.Entry, error) {
	if err := f.begin(ctx, "stat", p); err != nil {
		return vfs.Entry{}, err
	}
	osp := osPath(p)
	fi, err := os.Lstat(osp)
	if err != nil {
		return vfs.Entry{}, mapErr(err)
	}
	return entry(p, osp, fi), nil
}

// entry builds an Entry from lstat results.
func entry(p, osp string, fi fs.FileInfo) vfs.Entry {
	e := vfs.Entry{
		Name:    vfs.Base(p),
		Path:    p,
		Size:    fi.Size(),
		ModTime: fi.ModTime(),
		Mode:    fi.Mode(),
	}
	mode := fi.Mode()
	switch {
	case mode.IsDir():
		e.Type = vfs.TypeDir
		e.Size = 0
	case mode.IsRegular():
		e.Type = vfs.TypeFile
	case mode&fs.ModeSymlink != 0:
		e.Type = vfs.TypeSymlink
		e.Target, _ = os.Readlink(osp)
		if runtime.GOOS == "windows" {
			e.Target = filepath.ToSlash(e.Target)
		}
	case mode&fs.ModeDevice != 0:
		e.Type = vfs.TypeDevice
	default:
		e.Type = vfs.TypeOther
	}
	fillSys(&e, fi)
	return e
}

// List implements vfs.FS.
func (f *FS) List(ctx context.Context, p string) iter.Seq2[vfs.Entry, error] {
	return func(yield func(vfs.Entry, error) bool) {
		if err := f.begin(ctx, "list", p); err != nil {
			yield(vfs.Entry{}, err)
			return
		}
		osp := osPath(p)
		d, err := openNoBlock(osp)
		if err != nil {
			yield(vfs.Entry{}, mapErr(err))
			return
		}
		defer d.Close()
		if fi, err := d.Stat(); err != nil {
			yield(vfs.Entry{}, mapErr(err))
			return
		} else if !fi.IsDir() {
			yield(vfs.Entry{}, vfs.PathError("list", p, vfs.ErrNotDir))
			return
		}
		for {
			batch, rerr := d.ReadDir(listBatch)
			for _, de := range batch {
				if err := ctx.Err(); err != nil {
					yield(vfs.Entry{}, vfs.PathError("list", p, err))
					return
				}
				fi, err := de.Info()
				if errors.Is(err, fs.ErrNotExist) {
					continue // removed since ReadDir
				}
				if err != nil {
					yield(vfs.Entry{}, mapErr(err))
					return
				}
				cp := vfs.Join(p, de.Name())
				if !yield(entry(cp, filepath.Join(osp, de.Name()), fi), nil) {
					return
				}
			}
			if errors.Is(rerr, io.EOF) || (rerr == nil && len(batch) == 0) {
				return
			}
			if rerr != nil {
				yield(vfs.Entry{}, mapErr(rerr))
				return
			}
			if err := ctx.Err(); err != nil {
				yield(vfs.Entry{}, vfs.PathError("list", p, err))
				return
			}
		}
	}
}

// Mkdir implements vfs.FS.
func (f *FS) Mkdir(ctx context.Context, p string) error {
	if err := f.begin(ctx, "mkdir", p); err != nil {
		return err
	}
	return mapErr(os.Mkdir(osPath(p), 0o777))
}

// Remove implements vfs.FS.
func (f *FS) Remove(ctx context.Context, p string) error {
	if err := f.begin(ctx, "remove", p); err != nil {
		return err
	}
	return mapErr(os.Remove(osPath(p)))
}

// Close implements vfs.FS.
func (f *FS) Close() error {
	f.closed.Store(true)
	return nil
}
