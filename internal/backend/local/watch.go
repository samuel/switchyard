package local

import (
	"context"
	"iter"

	"github.com/fsnotify/fsnotify"

	"samuelks.com/switchyard/internal/vfs"
)

// Watch implements vfs.Watcher with the platform's file notification API.
func (f *FS) Watch(ctx context.Context, p string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		if err := f.begin(ctx, "watch", p); err != nil {
			yield("", err)
			return
		}
		e, err := vfs.StatFollow(ctx, f, p)
		if err != nil {
			yield("", err)
			return
		}
		if !e.IsDir() {
			yield("", vfs.PathError("watch", p, vfs.ErrNotDir))
			return
		}
		w, err := fsnotify.NewWatcher()
		if err != nil {
			yield("", vfs.PathError("watch", p, err))
			return
		}
		defer w.Close()
		if err := w.Add(osPath(p)); err != nil {
			yield("", vfs.PathError("watch", p, mapErr(err)))
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-w.Events:
				if !ok {
					return
				}
				if !yield(p, nil) {
					return
				}
			case err, ok := <-w.Errors:
				if !ok {
					return
				}
				yield("", vfs.PathError("watch", p, err))
				return
			}
		}
	}
}
