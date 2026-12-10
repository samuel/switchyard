package vfs

import (
	"context"
	"io"
)

// CopyFile copies the contents of regular file srcPath on src to dstPath on dst, replacing
// an existing file. It uses dst's Copier when that can copy from src server-side, and
// otherwise streams the data through the client. Attributes are not copied.
func CopyFile(ctx context.Context, dst FS, dstPath string, src FS, srcPath string) error {
	if c, ok := As[Copier](dst); ok && c.CanCopyFrom(src) {
		return c.CopyFrom(ctx, src, srcPath, dstPath)
	}
	r, err := src.Open(ctx, srcPath, OpenOptions{})
	if err != nil {
		return err
	}
	defer r.Close()
	w, err := dst.Create(ctx, dstPath, CreateOptions{})
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, r); err != nil {
		w.Abort() //nolint:errcheck // the copy error is the one worth reporting
		return err
	}
	return w.Close()
}
