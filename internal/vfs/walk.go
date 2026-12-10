package vfs

import (
	"context"
	"errors"
	"io/fs"
)

// WalkFunc is called by Walk for each entry. err is non-nil when root can't be stat'ed
// (e is then the zero Entry) or when listing directory e failed (called a second time for
// that directory). Returning fs.SkipDir skips the directory (or the rest of the current
// directory, for a file); fs.SkipAll stops the walk; any other error stops it and is
// returned.
type WalkFunc func(e Entry, err error) error

// Walk visits root and everything below it, depth first, parents before children. It never
// follows symlinks. Entries within a directory are visited in List order.
func Walk(ctx context.Context, fsys FS, root string, fn WalkFunc) error {
	e, err := fsys.Stat(ctx, root)
	if err != nil {
		err = fn(Entry{Path: root, Name: Base(root)}, err)
	} else {
		err = walk(ctx, fsys, e, fn)
	}
	if errors.Is(err, fs.SkipDir) || errors.Is(err, fs.SkipAll) {
		return nil
	}
	return err
}

func walk(ctx context.Context, fsys FS, e Entry, fn WalkFunc) error {
	if err := fn(e, nil); err != nil {
		if errors.Is(err, fs.SkipDir) && e.IsDir() {
			return nil
		}
		return err
	}
	if !e.IsDir() {
		return nil
	}
	// Collect children first so the callback may modify the directory.
	var children []Entry
	for c, err := range fsys.List(ctx, e.Path) {
		if err != nil {
			if err := fn(e, err); err != nil {
				if errors.Is(err, fs.SkipDir) {
					return nil
				}
				return err
			}
			break
		}
		children = append(children, c)
	}
	for _, c := range children {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := walk(ctx, fsys, c, fn); err != nil {
			if errors.Is(err, fs.SkipDir) {
				// A file returned SkipDir: skip the rest of this directory.
				return nil
			}
			return err
		}
	}
	return nil
}

// RemoveAll removes p and everything below it, using the backend's RemoveAller when there
// is one. A missing p is not an error.
func RemoveAll(ctx context.Context, fsys FS, p string) error {
	if r, ok := As[RemoveAller](fsys); ok {
		return r.RemoveAll(ctx, p)
	}
	e, err := fsys.Stat(ctx, p)
	if errors.Is(err, ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if e.IsDir() {
		var children []string
		for c, err := range fsys.List(ctx, p) {
			if err != nil {
				return err
			}
			children = append(children, c.Path)
		}
		for _, c := range children {
			if err := RemoveAll(ctx, fsys, c); err != nil {
				return err
			}
		}
	}
	err = fsys.Remove(ctx, p)
	if errors.Is(err, ErrNotExist) {
		return nil
	}
	return err
}
