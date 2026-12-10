package vfs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
)

// RenameReplace renames from to to, replacing an existing non-directory destination. On
// backends with Caps.AtomicRename it is one Rename with Overwrite. Otherwise it renames the
// destination to a temporary name, renames from into place, and removes the temporary; if
// the second step fails, the temporary is renamed back.
func RenameReplace(ctx context.Context, fsys FS, from, to string) error {
	r, ok := As[Renamer](fsys)
	if !ok {
		return PathError("rename", from, ErrNotSupported)
	}
	if fsys.Info().Caps.AtomicRename {
		return r.Rename(ctx, from, to, RenameOptions{Overwrite: true})
	}
	err := r.Rename(ctx, from, to, RenameOptions{})
	if !errors.Is(err, ErrExist) {
		return err
	}
	dst, err := fsys.Stat(ctx, to)
	if err != nil {
		return err
	}
	if dst.IsDir() {
		return PathError("rename", to, ErrExist)
	}
	tmp, err := tempName(to)
	if err != nil {
		return err
	}
	if err := r.Rename(ctx, to, tmp, RenameOptions{}); err != nil {
		return err
	}
	if err := r.Rename(ctx, from, to, RenameOptions{}); err != nil {
		if rerr := r.Rename(context.WithoutCancel(ctx), tmp, to, RenameOptions{}); rerr != nil {
			return fmt.Errorf("%w (restoring %s from %s also failed: %w)", err, to, tmp, rerr)
		}
		return err
	}
	return fsys.Remove(ctx, tmp)
}

func tempName(p string) (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return p + ".switchyard-old-" + hex.EncodeToString(b[:]), nil
}
