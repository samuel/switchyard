package mem

import (
	"context"
	"io/fs"
	"iter"
	"sync"
	"time"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/vfs"
)

// watchers tracks Watch calls on a store.
type watchers struct {
	mu   sync.Mutex
	dirs map[string]map[chan struct{}]struct{}
}

// changedIn tells watchers of the directories holding paths that their listings changed,
// if err is nil, and returns err.
func (s *Store) changedIn(err error, paths ...string) error {
	if err != nil {
		return err
	}
	dirs := make([]string, len(paths))
	for i, p := range paths {
		dirs[i] = vfs.Dir(p)
	}
	return s.changed(nil, dirs...)
}

// changed tells watchers of dirs that their listings changed, if err is nil, and
// returns err.
func (s *Store) changed(err error, dirs ...string) error {
	if err != nil {
		return err
	}
	w := &s.watch
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, d := range dirs {
		for ch := range w.dirs[d] {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
	return nil
}

// Watch implements vfs.Watcher.
func (f *FS) Watch(ctx context.Context, p string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		if err := f.begin(ctx, "watch", p); err != nil {
			yield("", err)
			return
		}
		if e, err := f.Stat(ctx, p); err != nil {
			yield("", err)
			return
		} else if !e.IsDir() {
			yield("", vfs.PathError("watch", p, vfs.ErrNotDir))
			return
		}
		ch := make(chan struct{}, 1)
		w := &f.store.watch
		w.mu.Lock()
		if w.dirs == nil {
			w.dirs = make(map[string]map[chan struct{}]struct{})
		}
		if w.dirs[p] == nil {
			w.dirs[p] = make(map[chan struct{}]struct{})
		}
		w.dirs[p][ch] = struct{}{}
		w.mu.Unlock()
		defer func() {
			w.mu.Lock()
			delete(w.dirs[p], ch)
			if len(w.dirs[p]) == 0 {
				delete(w.dirs, p)
			}
			w.mu.Unlock()
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
				if !yield(p, nil) {
					return
				}
			}
		}
	}
}

// Mkdir implements vfs.FS.
func (f *FS) Mkdir(ctx context.Context, p string) error {
	return f.store.changedIn(f.mkdir(ctx, p), p)
}

// Remove implements vfs.FS.
func (f *FS) Remove(ctx context.Context, p string) error {
	return f.store.changedIn(f.remove(ctx, p), p)
}

// Rename implements vfs.Renamer.
func (f *FS) Rename(ctx context.Context, from, to string, opts vfs.RenameOptions) error {
	return f.store.changedIn(f.rename(ctx, from, to, opts), from, to)
}

// CopyFrom implements vfs.Copier.
func (f *FS) CopyFrom(ctx context.Context, src vfs.FS, srcPath, dstPath string) error {
	return f.store.changedIn(f.copyFrom(ctx, src, srcPath, dstPath), dstPath)
}

// RemoveAll implements vfs.RemoveAller.
func (f *FS) RemoveAll(ctx context.Context, p string) error {
	return f.store.changedIn(f.removeAll(ctx, p), p)
}

// Trash implements vfs.Trasher. Items can be restored with the mem.restore_trash action.
func (f *FS) Trash(ctx context.Context, p string) error {
	return f.store.changedIn(f.trash(ctx, p), p)
}

// Chmod implements vfs.Chmoder.
func (f *FS) Chmod(ctx context.Context, p string, mode fs.FileMode) error {
	return f.store.changedIn(f.chmod(ctx, p, mode), p)
}

// Chown implements vfs.Chowner.
func (f *FS) Chown(ctx context.Context, p, owner, group string) error {
	return f.store.changedIn(f.chown(ctx, p, owner, group), p)
}

// Chtimes implements vfs.Chtimeser.
func (f *FS) Chtimes(ctx context.Context, p string, mtime time.Time) error {
	return f.store.changedIn(f.chtimes(ctx, p, mtime), p)
}

// Symlink implements vfs.Symlinker.
func (f *FS) Symlink(ctx context.Context, target, link string) error {
	return f.store.changedIn(f.symlink(ctx, target, link), link)
}

// RunAction implements action.Actioner.
func (f *FS) RunAction(ctx context.Context, req action.Request, progress action.ProgressFunc) (action.Result, error) {
	res, err := f.runAction(ctx, req, progress)
	return res, f.store.changed(err, res.Refresh...)
}

// Close implements vfs.Writer.
func (w *writer) Close() error {
	return w.fs.store.changedIn(w.close(), w.p)
}
