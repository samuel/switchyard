package local

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"samuelks.com/switchyard/internal/vfs"
)

var (
	_ vfs.FS          = (*FS)(nil)
	_ vfs.Renamer     = (*FS)(nil)
	_ vfs.RemoveAller = (*FS)(nil)
	_ vfs.Chmoder     = (*FS)(nil)
	_ vfs.Chowner     = (*FS)(nil)
	_ vfs.Chtimeser   = (*FS)(nil)
	_ vfs.Symlinker   = (*FS)(nil)
	_ vfs.Readlinker  = (*FS)(nil)
	_ vfs.Usager      = (*FS)(nil)
)

// Rename implements vfs.Renamer. Moving across file systems fails with ErrNotSupported.
func (f *FS) Rename(ctx context.Context, from, to string, opts vfs.RenameOptions) error {
	if err := f.begin(ctx, "rename", from, to); err != nil {
		return err
	}
	ofrom, oto := osPath(from), osPath(to)
	if from == to {
		_, err := os.Lstat(ofrom)
		return mapErr(err)
	}
	if vfs.IsWithin(to, from) {
		return vfs.PathError("rename", from, vfs.ErrInvalid)
	}
	if !opts.Overwrite {
		return mapErr(renameNoReplace(ofrom, oto))
	}
	if fi, err := os.Lstat(oto); err == nil && fi.IsDir() {
		return vfs.PathError("rename", to, vfs.ErrExist)
	}
	return mapErr(os.Rename(ofrom, oto))
}

// renameCheckFirst is the fallback for renameNoReplace where the kernel has no atomic
// form: it checks for the destination, then renames.
func renameCheckFirst(from, to string) error {
	if _, err := os.Lstat(to); err == nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: fs.ErrExist}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(from, to)
}

// RemoveAll implements vfs.RemoveAller. It refuses to remove the root.
func (f *FS) RemoveAll(ctx context.Context, p string) error {
	if err := f.begin(ctx, "removeall", p); err != nil {
		return err
	}
	if p == "/" || (runtime.GOOS == "windows" && vfs.Dir(p) == "/") {
		return vfs.PathError("removeall", p, vfs.ErrInvalid)
	}
	return mapErr(os.RemoveAll(osPath(p)))
}

// Chmod implements vfs.Chmoder.
func (f *FS) Chmod(ctx context.Context, p string, mode fs.FileMode) error {
	if err := f.begin(ctx, "chmod", p); err != nil {
		return err
	}
	return mapErr(os.Chmod(osPath(p), mode.Perm()))
}

// Chown implements vfs.Chowner. Owner and group are names or numeric IDs.
func (f *FS) Chown(ctx context.Context, p, owner, group string) error {
	if err := f.begin(ctx, "chown", p); err != nil {
		return err
	}
	uid, err := lookupUID(owner)
	if err != nil {
		return vfs.PathError("chown", p, err)
	}
	gid, err := lookupGID(group)
	if err != nil {
		return vfs.PathError("chown", p, err)
	}
	if uid == -1 && gid == -1 {
		_, err := os.Stat(osPath(p))
		return mapErr(err)
	}
	return mapErr(os.Chown(osPath(p), uid, gid))
}

// Chtimes implements vfs.Chtimeser. The access time is left unchanged.
func (f *FS) Chtimes(ctx context.Context, p string, mtime time.Time) error {
	if err := f.begin(ctx, "chtimes", p); err != nil {
		return err
	}
	return mapErr(os.Chtimes(osPath(p), time.Time{}, mtime))
}

// Symlink implements vfs.Symlinker.
func (f *FS) Symlink(ctx context.Context, target, link string) error {
	if err := f.begin(ctx, "symlink", link); err != nil {
		return err
	}
	if target == "" {
		return vfs.PathError("symlink", link, vfs.ErrInvalid)
	}
	return mapErr(os.Symlink(filepath.FromSlash(target), osPath(link)))
}

// Usage implements vfs.Usager.
func (f *FS) Usage(ctx context.Context, p string) (vfs.Usage, error) {
	if err := f.begin(ctx, "usage", p); err != nil {
		return vfs.Usage{}, err
	}
	return usage(p)
}

// Readlink implements vfs.Readlinker.
func (f *FS) Readlink(ctx context.Context, p string) (string, error) {
	if err := f.begin(ctx, "readlink", p); err != nil {
		return "", err
	}
	target, err := os.Readlink(osPath(p))
	if err != nil {
		return "", mapErr(err)
	}
	return filepath.ToSlash(target), nil
}
