package engine

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"samuelks.com/switchyard/internal/vfs"
)

// watches runs one backend watch per directory that any subscriber follows.
type watches struct {
	pool   *pool
	notify func(vfs.Location)
	log    *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu   sync.Mutex
	dirs map[vfs.Location]*watch
}

type watch struct {
	refs   int
	cancel context.CancelFunc
}

func newWatches(p *pool, notify func(vfs.Location), log *slog.Logger) *watches {
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &watches{pool: p, notify: notify, log: log, ctx: ctx, cancel: cancel, dirs: make(map[vfs.Location]*watch)}
}

// add follows dirs until the returned function is called.
func (w *watches) add(dirs []vfs.Location) func() {
	if len(dirs) == 0 {
		return func() {}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, d := range dirs {
		if wt, ok := w.dirs[d]; ok {
			wt.refs++
			continue
		}
		ctx, cancel := context.WithCancel(w.ctx)
		w.dirs[d] = &watch{refs: 1, cancel: cancel}
		w.wg.Go(func() { w.run(ctx, d) })
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			for _, d := range dirs {
				wt := w.dirs[d]
				if wt == nil {
					continue
				}
				if wt.refs--; wt.refs == 0 {
					wt.cancel()
					delete(w.dirs, d)
				}
			}
		})
	}
}

// run watches dir while it is followed, restarting after failures.
func (w *watches) run(ctx context.Context, dir vfs.Location) {
	for delay := time.Second; ctx.Err() == nil; delay = min(delay*2, time.Minute) {
		fsys, err := w.pool.fs(ctx, dir.Site)
		if err != nil {
			return // can't connect; subscribers still hear of changes made through the engine
		}
		wt, ok := vfs.As[vfs.Watcher](fsys)
		if !ok {
			return
		}
		for _, err = range wt.Watch(ctx, dir.Path) {
			if err != nil {
				break
			}
			w.notify(dir)
		}
		if ctx.Err() != nil || errors.Is(err, vfs.ErrNotExist) || errors.Is(err, vfs.ErrNotDir) {
			return
		}
		w.log.Debug("directory watch failed; retrying", "site", dir.Site, "path", dir.Path, "err", err)
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
}

func (w *watches) close() {
	w.cancel()
	w.wg.Wait()
}
