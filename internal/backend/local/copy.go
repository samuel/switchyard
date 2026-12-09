package local

import (
	"context"
	"errors"
	"io"
	"os"

	"samuelks.com/switchyard/internal/vfs"
)

var (
	_ vfs.Copier = (*FS)(nil)
	_ vfs.Hasher = (*FS)(nil)
)

// errNoClone means the platform or volume can't clone; the caller copies instead.
var errNoClone = errors.New("clone not supported")

// CanCopyFrom implements vfs.Copier: every local instance sees the same disk.
func (f *FS) CanCopyFrom(src vfs.FS) bool {
	_, ok := src.(*FS)
	return ok
}

// CopyFrom implements vfs.Copier. It clones on macOS where the volume supports it and
// otherwise copies in the kernel where possible (copy_file_range on Linux). The copy is
// written to a temporary file and renamed into place. Clones keep the source's mode,
// mtime, and extended attributes; plain copies keep only the mode.
func (f *FS) CopyFrom(ctx context.Context, src vfs.FS, srcPath, dstPath string) error {
	if !f.CanCopyFrom(src) {
		return vfs.PathError("copy", srcPath, vfs.ErrNotSupported)
	}
	if err := f.begin(ctx, "copy", srcPath, dstPath); err != nil {
		return err
	}
	osrc, odst := osPath(srcPath), osPath(dstPath)
	fi, err := os.Stat(osrc)
	switch {
	case err != nil:
		return mapErr(err)
	case fi.IsDir():
		return vfs.PathError("copy", srcPath, vfs.ErrIsDir)
	case !fi.Mode().IsRegular():
		return vfs.PathError("copy", srcPath, vfs.ErrNotSupported)
	}
	if dfi, err := os.Lstat(odst); err == nil && dfi.IsDir() {
		return vfs.PathError("copy", dstPath, vfs.ErrIsDir)
	}
	tmp, err := tempName(odst)
	if err != nil {
		return err
	}
	err = cloneFile(osrc, tmp)
	if errors.Is(err, errNoClone) {
		err = copyContents(ctx, osrc, tmp, fi)
	}
	if err == nil {
		if err = ctx.Err(); err == nil {
			err = os.Rename(tmp, odst)
		}
	}
	if err != nil {
		os.Remove(tmp)
		if cerr := ctx.Err(); cerr != nil {
			return vfs.PathError("copy", dstPath, cerr)
		}
		return vfs.PathError("copy", dstPath, underlying(err))
	}
	return nil
}

// copyContents copies src to a new file dst with src's permission bits.
func copyContents(ctx context.Context, src, dst string, fi os.FileInfo) error {
	in, err := openNoBlock(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	// Closing both files interrupts the copy when ctx is canceled.
	stop := context.AfterFunc(ctx, func() {
		in.Close()
		out.Close()
	})
	defer stop()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	if err := out.Chmod(fi.Mode().Perm()); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	return out.Close()
}

// HashAlgos implements vfs.Hasher.
func (f *FS) HashAlgos() []vfs.HashAlgo {
	return vfs.HashPreference
}

// HashCost implements vfs.Hasher: hashing reads the whole file.
func (f *FS) HashCost() vfs.HashCost {
	return vfs.CostRead
}

// Hash implements vfs.Hasher.
func (f *FS) Hash(ctx context.Context, p string, algo vfs.HashAlgo) ([]byte, error) {
	if err := f.begin(ctx, "hash", p); err != nil {
		return nil, err
	}
	return vfs.HashRead(ctx, f, p, algo)
}
