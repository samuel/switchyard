package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"syscall"
	"time"

	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// skipError marks a task as skipped. err, when set, is recorded as the reason.
type skipError struct{ err error }

func (e skipError) Error() string {
	if e.err == nil {
		return "skipped"
	}
	return "skipped: " + e.err.Error()
}

func (e skipError) Unwrap() error { return e.err }

// errSkip skips a task without recording anything.
var errSkip = skipError{}

// run executes t on the calling worker and retires or requeues it.
func (j *job) run(t *task) {
	ctx, cancel := context.WithCancelCause(j.ctx)
	j.r.mu.Lock()
	t.cancel = cancel
	if t.held || j.paused {
		cancel(errPaused)
	}
	j.r.mu.Unlock()

	var err error
	if h := j.r.opts.hooks.exec; h != nil {
		err = h(t, func() error { return j.exec(ctx, t) })
	} else {
		err = j.exec(ctx, t)
	}
	cause := context.Cause(ctx)
	cancel(nil)

	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	j.r.takeSites(t, -1)
	j.r.work.Broadcast()
	t.cancel = nil
	var skip skipError
	switch {
	case err == nil:
		j.finishLocked(t, outcomeDone, nil)
	case errors.As(err, &skip):
		j.recordLocked(t, skip.err, true)
		j.finishLocked(t, outcomeSkipped, nil)
	case j.canceled:
		j.rollbackBytes(t)
		j.finishLocked(t, outcomeCanceled, nil)
	case errors.Is(cause, errPaused):
		t.attempts--
		j.rollbackBytes(t)
		if t.held {
			t.state = taskHeld
		} else {
			t.state = taskRunnable
			j.runnable = append([]*task{t}, j.runnable...)
		}
	case errors.Is(cause, errTaskCanceled):
		j.rollbackBytes(t)
		if t.partial != "" {
			j.orphans = append(j.orphans, partialRef{t.dstSite, t.partial})
		}
		j.finishLocked(t, outcomeSkipped, nil)
	case retryable(err) && t.attempts <= j.r.opts.MaxRetries:
		j.rollbackBytes(t)
		t.state = taskDelayed
		delay := backoff(j.r.opts.RetryDelay, t.attempts)
		j.log.Info("retrying task", "op", t.op.String(), "path", t.path(), "attempt", t.attempts, "delay", delay, "err", err)
		time.AfterFunc(delay, func() {
			j.r.mu.Lock()
			defer j.r.mu.Unlock()
			if t.state == taskDelayed && !j.canceled {
				j.pushLocked(t)
			}
		})
	default:
		j.rollbackBytes(t)
		j.finishLocked(t, outcomeFailed, err)
	}
	j.dirty.Store(true)
	j.updateStateLocked()
}

// rollbackBytes removes an unfinished task's bytes from the job's progress.
func (j *job) rollbackBytes(t *task) {
	j.addBytes(-t.bytes.Swap(0))
}

// setBytes sets how much of t is done, adjusting the job's progress.
func (j *job) setBytes(t *task, n int64) {
	j.addBytes(n - t.bytes.Swap(n))
	j.dirty.Store(true)
}

// countWriter counts bytes written toward a task's progress.
type countWriter struct {
	w io.Writer
	j *job
	t *task
}

func (c countWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.t.bytes.Add(int64(n))
	c.j.bytesDone.Add(int64(n))
	c.j.transferred.Add(int64(n))
	c.j.dirty.Store(true)
	return n, err
}

// taskConns acquires the connections a task needs.
type taskConns struct {
	src, dst vfs.FS
	releases []func()
}

func (j *job) acquire(ctx context.Context, t *task) (*taskConns, error) {
	c := &taskConns{}
	get := func(site string) (vfs.FS, error) {
		f, release, err := j.r.opts.Conns.Acquire(ctx, site)
		if err != nil {
			return nil, err
		}
		c.releases = append(c.releases, release)
		return f, nil
	}
	var err error
	if t.srcSite != "" {
		if c.src, err = get(t.srcSite); err != nil {
			return c, err
		}
	}
	switch t.dstSite {
	case "":
	case t.srcSite:
		c.dst = c.src
	default:
		c.dst, err = get(t.dstSite)
	}
	return c, err
}

func (c *taskConns) release() {
	for _, r := range c.releases {
		r()
	}
}

func (j *job) exec(ctx context.Context, t *task) error {
	c, err := j.acquire(ctx, t)
	defer c.release()
	if err != nil {
		return err
	}
	switch t.op {
	case opMkdir:
		return j.mkdir(ctx, c.dst, t)
	case opCopy:
		return j.copyFile(ctx, c, t)
	case opSymlink:
		return j.symlink(ctx, c, t)
	case opRename:
		return j.rename(ctx, c, t)
	case opRemove:
		return remove(ctx, c.src, t)
	case opRemoveAll:
		return vfs.RemoveAll(ctx, c.src, t.srcPath)
	case opTrash:
		return j.trash(ctx, c.src, t)
	case opSetAttrs:
		return j.setAttrs(ctx, c.dst, t.dstPath, t.src)
	case opDownload:
		return j.download(ctx, c.dst, t)
	}
	return fmt.Errorf("unknown task op %d", t.op)
}

func (j *job) mkdir(ctx context.Context, dst vfs.FS, t *task) error {
	err := dst.Mkdir(ctx, t.dstPath)
	if errors.Is(err, vfs.ErrExist) {
		// Created since planning: merge if it is a directory.
		if e, serr := vfs.StatFollow(ctx, dst, t.dstPath); serr == nil && e.IsDir() {
			return nil
		}
	}
	return err
}

func remove(ctx context.Context, fsys vfs.FS, t *task) error {
	err := fsys.Remove(ctx, t.srcPath)
	switch {
	case errors.Is(err, vfs.ErrNotExist):
		return nil
	case errors.Is(err, vfs.ErrNotEmpty) && t.allowNotEmpty:
		return errSkip
	}
	return err
}

// setAttrs copies mtime and mode from src where the backend supports it.
func (j *job) setAttrs(ctx context.Context, dst vfs.FS, p string, src vfs.Entry) error {
	if c, ok := dst.(vfs.Chmoder); ok && !j.spec.NoMode && src.Mode.Perm() != 0 {
		if err := c.Chmod(ctx, p, src.Mode.Perm()); err != nil && !errors.Is(err, vfs.ErrNotSupported) {
			return err
		}
	}
	if c, ok := dst.(vfs.Chtimeser); ok && !j.spec.NoModTime && !src.ModTime.IsZero() {
		if err := c.Chtimes(ctx, p, src.ModTime); err != nil && !errors.Is(err, vfs.ErrNotSupported) {
			return err
		}
	}
	return nil
}

func (j *job) createOptions(src vfs.Entry, offset int64) vfs.CreateOptions {
	opts := vfs.CreateOptions{Offset: offset, Size: src.Size, Extra: j.spec.Options, Secrets: j.spec.Secrets}
	if !j.spec.NoModTime {
		opts.ModTime = src.ModTime
	}
	if !j.spec.NoMode {
		opts.Mode = src.Mode.Perm()
	}
	return opts
}

// copyFile copies one file, resolving a conflict at the destination first.
func (j *job) copyFile(ctx context.Context, c *taskConns, t *task) error {
	final := t.dstPath
	res := resolution{action: actWrite, path: final}
	if de, err := c.dst.Stat(ctx, final); err == nil {
		if res, err = j.resolveConflict(ctx, c, t, de); err != nil {
			return err
		}
	} else if !errors.Is(err, vfs.ErrNotExist) {
		return err
	}
	switch res.action {
	case actSkip:
		return errSkip
	case actContinue:
		if err := j.stream(ctx, c, t, res.path, res.offset); err != nil {
			return err
		}
	default:
		if err := j.write(ctx, c, t, res.path, res.action == actOverwrite); err != nil {
			return err
		}
	}
	if t.move {
		return j.removeMovedSource(ctx, c, t, res.path)
	}
	return nil
}

// write copies t's source to dstPath, through a partial file when the destination can
// rename, or server-side when the destination can copy from the source.
func (j *job) write(ctx context.Context, c *taskConns, t *task, dstPath string, overwrite bool) error {
	if cp, ok := c.dst.(vfs.Copier); ok && cp.CanCopyFrom(c.src) {
		if err := cp.CopyFrom(ctx, c.src, t.srcPath, dstPath); err != nil {
			return err
		}
		j.setBytes(t, t.size)
		return j.setAttrs(ctx, c.dst, dstPath, t.src)
	}
	renamer, ok := c.dst.(vfs.Renamer)
	if !ok {
		return j.stream(ctx, c, t, dstPath, 0)
	}
	partial := dstPath + j.r.opts.PartialSuffix
	var offset int64
	if pe, err := c.dst.Stat(ctx, partial); err == nil && pe.Type == vfs.TypeFile && pe.Size <= t.size &&
		c.src.Info().Caps.OpenOffset && c.dst.Info().Caps.CreateOffset {
		offset = pe.Size
	}
	j.trackPartial(t, partial, true)
	if err := j.stream(ctx, c, t, partial, offset); err != nil {
		return err
	}
	var err error
	if overwrite {
		err = vfs.RenameReplace(ctx, c.dst, partial, dstPath)
	} else {
		err = renamer.Rename(ctx, partial, dstPath, vfs.RenameOptions{})
	}
	if err != nil {
		return err
	}
	j.trackPartial(t, partial, false)
	return nil
}

// trackPartial records or forgets t's partial file, which is removed if the job is
// canceled or fails, or the task is canceled.
func (j *job) trackPartial(t *task, p string, add bool) {
	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	ref := partialRef{t.dstSite, p}
	if add {
		j.partials[ref] = true
		t.partial = p
	} else {
		delete(j.partials, ref)
		t.partial = ""
	}
}

// stream copies t's source from offset into dstPath, writing at offset. A failure after
// some data was written into a partial file commits what was written, so a retry
// resumes from there.
func (j *job) stream(ctx context.Context, c *taskConns, t *task, dstPath string, offset int64) error {
	j.setBytes(t, offset)
	r, err := c.src.Open(ctx, t.srcPath, vfs.OpenOptions{Offset: offset})
	if err != nil {
		return err
	}
	defer r.Close()
	w, err := c.dst.Create(ctx, dstPath, j.createOptions(t.src, offset))
	if err != nil {
		return err
	}
	buf := make([]byte, 256<<10)
	if _, err := io.CopyBuffer(countWriter{w: w, j: j, t: t}, r, buf); err != nil {
		if dstPath != t.dstPath && ctx.Err() == nil {
			w.Close() // keep the partial for a retry; the copy error is the one to report
		} else {
			w.Abort() //nolint:errcheck // the copy error is the one worth reporting
		}
		return err
	}
	return w.Close()
}

// removeMovedSource deletes a moved file's source once the copy at dstPath checks out.
func (j *job) removeMovedSource(ctx context.Context, c *taskConns, t *task, dstPath string) error {
	if err := verifyCopy(ctx, c, t.srcPath, dstPath); err != nil {
		return err
	}
	if err := c.src.Remove(ctx, t.srcPath); err != nil && !errors.Is(err, vfs.ErrNotExist) {
		return err
	}
	return nil
}

// verifyCopy compares sizes, and hashes when both sides have them cheaply.
func verifyCopy(ctx context.Context, c *taskConns, srcPath, dstPath string) error {
	se, err := vfs.StatFollow(ctx, c.src, srcPath)
	if err != nil {
		return err
	}
	de, err := c.dst.Stat(ctx, dstPath)
	if err != nil {
		return err
	}
	if se.Size != de.Size {
		return fmt.Errorf("verify %s: destination has %d bytes, source %d", dstPath, de.Size, se.Size)
	}
	sh, ok1 := c.src.(vfs.Hasher)
	dh, ok2 := c.dst.(vfs.Hasher)
	if !ok1 || !ok2 || sh.HashCost() == vfs.CostRead || dh.HashCost() == vfs.CostRead {
		return nil
	}
	for _, algo := range sh.HashAlgos() {
		for _, other := range dh.HashAlgos() {
			if algo != other {
				continue
			}
			a, err := sh.Hash(ctx, srcPath, algo)
			if err != nil {
				return err
			}
			b, err := dh.Hash(ctx, dstPath, algo)
			if err != nil {
				return err
			}
			if !bytes.Equal(a, b) {
				return fmt.Errorf("verify %s: %s hash differs from the source", dstPath, algo)
			}
			return nil
		}
	}
	return nil
}

func (j *job) symlink(ctx context.Context, c *taskConns, t *task) error {
	target := t.src.Target
	if target == "" {
		rl, ok := c.src.(vfs.Readlinker)
		if !ok {
			return vfs.PathError("readlink", t.srcPath, vfs.ErrNotSupported)
		}
		var err error
		if target, err = rl.Readlink(ctx, t.srcPath); err != nil {
			return err
		}
	}
	dstPath := t.dstPath
	if de, err := c.dst.Stat(ctx, dstPath); err == nil {
		res, err := j.resolveConflict(ctx, c, t, de)
		if err != nil {
			return err
		}
		switch res.action {
		case actSkip:
			return errSkip
		case actOverwrite:
			if err := c.dst.Remove(ctx, dstPath); err != nil {
				return err
			}
		case actContinue:
			return vfs.PathError("symlink", dstPath, vfs.ErrExist)
		}
		dstPath = res.path
	} else if !errors.Is(err, vfs.ErrNotExist) {
		return err
	}
	if err := c.dst.(vfs.Symlinker).Symlink(ctx, target, dstPath); err != nil {
		return err
	}
	if t.move {
		if err := c.src.Remove(ctx, t.srcPath); err != nil && !errors.Is(err, vfs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// rename moves an entry within a site. When the backend can't rename it (across devices,
// for example), the entry is planned again as a copy and delete.
func (j *job) rename(ctx context.Context, c *taskConns, t *task) error {
	r := c.src.(vfs.Renamer)
	dstPath := t.dstPath
	overwrite := false
	de, err := c.dst.Stat(ctx, dstPath)
	switch {
	case err == nil && sameEntry(t, de):
		if (!t.src.IsDir() || !de.IsDir()) && t.srcPath == dstPath {
			return errSkip // moving onto itself
		}
	case err == nil:
		if de.IsDir() && t.src.IsDir() {
			return j.replan(ctx, c, t)
		}
		res, err := j.resolveConflict(ctx, c, t, de)
		if err != nil {
			return err
		}
		switch res.action {
		case actSkip:
			return errSkip
		case actContinue:
			return j.replan(ctx, c, t)
		}
		dstPath, overwrite = res.path, res.action == actOverwrite
	case !errors.Is(err, vfs.ErrNotExist):
		return err
	}
	if overwrite {
		err = vfs.RenameReplace(ctx, c.src, t.srcPath, dstPath)
	} else {
		err = r.Rename(ctx, t.srcPath, dstPath, vfs.RenameOptions{})
	}
	if errors.Is(err, vfs.ErrNotSupported) {
		return j.replan(ctx, c, t)
	}
	if err == nil {
		j.setBytes(t, t.size)
	}
	return err
}

// replan plans t's source again as a copy followed by deleting the source, inside t's
// node. t itself finishes as done once the new tasks are planned.
func (j *job) replan(ctx context.Context, c *taskConns, t *task) error {
	j.r.mu.Lock()
	j.planners++
	j.progress.FilesTotal-- // t no longer stands for the file; the new tasks count it
	j.progress.BytesTotal -= t.size
	t.counts = false
	j.r.mu.Unlock()
	defer func() {
		j.r.mu.Lock()
		j.planners--
		j.r.mu.Unlock()
	}()
	p := &planner{
		j: j, src: c.src, dst: c.dst, srcSite: t.srcSite, dstSite: t.dstSite,
		symlinks: j.symlinkMode(c.dst), move: true, fold: folder(caseInsensitive(ctx, c.dst, vfs.Dir(t.dstPath))), loops: &vfs.LoopDetector{},
	}
	var index map[string]vfs.Entry
	if e, err := c.dst.Stat(ctx, t.dstPath); err == nil {
		index = map[string]vfs.Entry{p.fold(e.Name): e}
	}
	// The name was claimed when t was planned; forget it so the new plan can claim it.
	j.r.mu.Lock()
	delete(t.node.names, p.fold(vfs.Base(t.dstPath)))
	j.r.mu.Unlock()
	p.entry(ctx, t.srcPath, t.src, vfs.Dir(t.dstPath), vfs.Base(t.dstPath), index, t.node, 0, "")
	return ctx.Err()
}

func sameEntry(t *task, de vfs.Entry) bool {
	if t.srcSite != t.dstSite {
		return false
	}
	if t.src.ID != "" && t.src.ID == de.ID {
		return true
	}
	return t.srcPath == de.Path
}

func (j *job) trash(ctx context.Context, fsys vfs.FS, t *task) error {
	if tr, ok := fsys.(vfs.Trasher); ok {
		can, err := tr.CanTrash(ctx, t.srcPath)
		if err != nil {
			return err // unknown is not "no": fail and retry like any error
		}
		if can {
			err := tr.Trash(ctx, t.srcPath)
			if !errors.Is(err, vfs.ErrNotSupported) {
				return err
			}
		}
	}
	switch j.spec.TrashFallback {
	case FallbackPermanent:
		return vfs.RemoveAll(ctx, fsys, t.srcPath)
	case FallbackAsk:
		ans, err := j.ask(ctx, registry.Prompt{
			Key:             "transfer.trash-fallback",
			Kind:            registry.PromptConfirm,
			Title:           "Can't move to trash",
			Message:         t.srcPath + " can't be moved to the trash. Delete it permanently?",
			Default:         "no",
			AllowApplyToAll: true,
		})
		switch {
		case errors.Is(err, registry.ErrNoAnswer):
		case err != nil:
			return err
		case ans.Yes:
			return vfs.RemoveAll(ctx, fsys, t.srcPath)
		default:
			return errSkip
		}
	}
	return vfs.PathError("trash", t.srcPath, errors.Join(vfs.ErrNotSupported, errors.New("no trash available; delete permanently instead")))
}

// ask prompts through the runner, reusing an "apply to all" answer for the same key.
func (j *job) ask(ctx context.Context, q registry.Prompt) (registry.Answer, error) {
	j.promptMu.Lock()
	defer j.promptMu.Unlock()
	j.r.mu.Lock()
	ans, ok := j.answers[q.Key]
	j.r.mu.Unlock()
	if ok {
		return ans, nil
	}
	ans, err := j.r.prompt(ctx, j.id, q)
	if err != nil {
		return ans, err
	}
	if ans.ApplyToAll && q.AllowApplyToAll {
		j.r.mu.Lock()
		j.answers[q.Key] = ans
		j.r.mu.Unlock()
	}
	return ans, nil
}

// retryable reports whether err is worth retrying.
func retryable(err error) bool {
	var ne net.Error
	var he httpError
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return false
	case errors.Is(err, vfs.ErrConnection), errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return true
	case errors.As(err, &ne):
		return ne.Timeout()
	case errors.As(err, &he):
		return he.code >= 500 || he.code == 429
	}
	return false
}

// backoff returns the delay before retry number attempt: base doubled each time, capped
// at a minute, with jitter.
func backoff(base time.Duration, attempt int) time.Duration {
	d := base << min(attempt-1, 10)
	d = min(d, time.Minute)
	return d/2 + rand.N(d/2+1) //nolint:gosec // jitter needs no cryptographic randomness
}
