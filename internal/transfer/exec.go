package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"slices"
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
		err = h(t, func() error { return j.start(ctx, t) })
	} else {
		err = j.start(ctx, t)
	}
	cause := context.Cause(ctx)
	cancel(nil)

	var save *TaskRecord
	j.r.mu.Lock()
	defer func() {
		j.r.mu.Unlock()
		if save != nil {
			j.saveTask(*save)
			j.writes.Done()
		}
	}()
	record := func(s TaskRecordState, err error) {
		if j.r.opts.Store == nil || j.dryRun() || t.op == opSetAttrs && s == RecordDone {
			return
		}
		rec := TaskRecord{Key: taskKey(t), State: s}
		if t.replay != nil {
			rec.Action, rec.Resolved = t.replay.Action, t.replay.Resolved
		}
		rec.Partial = t.partial
		if err != nil {
			rec.Err = err.Error()
		}
		save = &rec
		j.writes.Add(1) // before finishLocked, which may start finalize
	}
	j.r.takeSites(t, -1)
	j.r.work.Broadcast()
	t.cancel = nil
	var skip skipError
	switch {
	case err == nil:
		record(RecordDone, nil)
		j.finishLocked(t, outcomeDone, nil)
	case errors.As(err, &skip):
		record(RecordSkipped, skip.err)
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
		record(RecordSkipped, nil)
		j.finishLocked(t, outcomeSkipped, nil)
	case needsInput(err) && j.r.opts.Store != nil:
		// A connection asked something no one could answer: wait for someone who can.
		j.rollbackBytes(t)
		j.interruptLocked(StateNeedsInput, err.Error())
		j.finishLocked(t, outcomeCanceled, nil)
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
		record(RecordFailed, err)
		j.finishLocked(t, outcomeFailed, err)
	}
	j.dirty.Store(true)
	j.updateStateLocked()
}

// start runs t unless an earlier run already finished it; a task that had started
// replays its recorded decisions.
func (j *job) start(ctx context.Context, t *task) error {
	if j.dryRun() {
		return nil
	}
	if rec, ok := j.records[taskKey(t)]; ok {
		switch rec.State {
		case RecordDone:
			j.setBytes(t, t.size)
			return nil
		case RecordSkipped:
			return errSkip
		case RecordRunning, RecordFailed:
			t.replay = &rec
		}
	}
	return j.exec(ctx, t)
}

// recordStart records t's conflict decision before it changes anything, so a later run
// replays the decision instead of making it again. The task must not go on if this
// fails.
func (j *job) recordStart(t *task, res resolution, partial string) error {
	action := map[conflictAction]string{actWrite: "write", actOverwrite: "overwrite", actContinue: "continue"}[res.action]
	t.replay = &TaskRecord{Key: taskKey(t), State: RecordRunning, Action: action, Resolved: res.path, Partial: partial}
	st := j.r.opts.Store
	if st == nil || j.dryRun() {
		return nil
	}
	if err := st.SaveTask(j.id, *t.replay); err != nil {
		return fmt.Errorf("record task: %w", err)
	}
	return nil
}

// replayed returns the resolution recorded for t by an earlier run, if any.
func replayed(t *task) (resolution, bool) {
	rp := t.replay
	if rp == nil || rp.Action == "" {
		return resolution{}, false
	}
	a := map[string]conflictAction{"write": actWrite, "overwrite": actOverwrite, "continue": actContinue}[rp.Action]
	return resolution{action: a, path: rp.Resolved}, true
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
	if c.j.stopping.Load() {
		return 0, errInterrupted
	}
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
	if t.keepPath != "" {
		if kept, err := j.stillInSource(ctx, t); err != nil || kept {
			return err
		}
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
		if err := vfs.RemoveAll(ctx, c.src, t.srcPath); !errors.Is(err, vfs.ErrNotExist) {
			return err
		}
		return nil
	case opTrash:
		return j.trash(ctx, c.src, t)
	case opSetAttrs:
		return j.setAttrs(ctx, c.dst, t.dstPath, t.src)
	case opDownload:
		return j.download(ctx, c.dst, t)
	}
	return fmt.Errorf("unknown task op %d", t.op)
}

// stillInSource checks a mirror deletion again: if the source now has the entry, the
// deletion is skipped.
func (j *job) stillInSource(ctx context.Context, t *task) (bool, error) {
	fsys, release, err := j.r.opts.Conns.Acquire(ctx, t.keepSite)
	if err != nil {
		return false, err
	}
	defer release()
	_, err = fsys.Stat(ctx, t.keepPath)
	switch {
	case err == nil:
		return true, skipError{fmt.Errorf("%s is in the source now", t.keepPath)}
	case errors.Is(err, vfs.ErrNotExist):
		return false, nil
	}
	return false, err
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
	if c, ok := vfs.As[vfs.Chmoder](dst); ok && !j.spec.NoMode && src.Mode.Perm() != 0 {
		if err := c.Chmod(ctx, p, src.Mode.Perm()); err != nil && !errors.Is(err, vfs.ErrNotSupported) {
			return err
		}
	}
	if c, ok := vfs.As[vfs.Chtimeser](dst); ok && !j.spec.NoModTime && !src.ModTime.IsZero() {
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
	res, done, err := j.copyResolution(ctx, c, t)
	if err != nil || done {
		return err
	}
	switch res.action {
	case actSkip:
		return errSkip
	case actContinue:
		if err := j.recordStart(t, res, ""); err != nil {
			return err
		}
		if err := j.stream(ctx, c, t, res.path, res.offset); err != nil {
			return err
		}
	default:
		if err := j.write(ctx, c, t, res); err != nil {
			return err
		}
	}
	if t.move {
		return j.removeMovedSource(ctx, c, t, res.path)
	}
	return nil
}

// copyResolution decides where and how t writes. On replay it reuses the recorded
// decision, and reports done when the earlier run got as far as the final file.
func (j *job) copyResolution(ctx context.Context, c *taskConns, t *task) (res resolution, done bool, err error) {
	if rp, ok := replayed(t); ok {
		if t.move {
			if _, err := c.src.Stat(ctx, t.srcPath); errors.Is(err, vfs.ErrNotExist) {
				// The earlier run removed the source, which it does only after verifying.
				if _, err := c.dst.Stat(ctx, rp.path); err != nil {
					return resolution{}, false, err
				}
				j.setBytes(t, t.size)
				return resolution{}, true, nil
			}
		}
		de, err := c.dst.Stat(ctx, rp.path)
		switch {
		case errors.Is(err, vfs.ErrNotExist):
			return rp, false, nil
		case err != nil:
			return resolution{}, false, err
		case rp.action == actContinue:
			if de.Size > t.src.Size {
				return resolution{}, false, fmt.Errorf("continue %s: destination is larger than the source: %w", de.Path, vfs.ErrExist)
			}
			rp.offset = de.Size
			return rp, false, nil
		case j.complete(t, de):
			j.setBytes(t, t.size)
			if t.move {
				return resolution{}, true, j.removeMovedSource(ctx, c, t, rp.path)
			}
			return resolution{}, true, nil
		}
		// The file there is an unfinished write of the earlier run, or the file it was
		// replacing.
		rp.action = actOverwrite
		return rp, false, nil
	}
	res = resolution{action: actWrite, path: t.dstPath}
	de, err := c.dst.Stat(ctx, t.dstPath)
	switch {
	case errors.Is(err, vfs.ErrNotExist):
		return res, false, nil
	case err != nil:
		return resolution{}, false, err
	case t.sync:
		if de.IsDir() {
			return resolution{}, false, vfs.PathError("copy", de.Path, errors.Join(vfs.ErrIsDir, errors.New("won't replace a directory")))
		}
		if t.checkHash && de.Size == t.src.Size {
			same, err := sameHash(ctx, c.src, t.srcPath, c.dst, de.Path)
			if err != nil {
				return resolution{}, false, err
			}
			if same {
				return resolution{action: actSkip}, false, nil
			}
		}
		return resolution{action: actOverwrite, path: de.Path}, false, nil
	}
	res, err = j.resolveConflict(ctx, c, t, de)
	return res, false, err
}

// complete reports whether de looks like a finished copy of t's source.
func (j *job) complete(t *task, de vfs.Entry) bool {
	return de.Type == vfs.TypeFile && de.Size == t.src.Size && (j.spec.NoModTime || sameTime(de.ModTime, t.src.ModTime))
}

// write copies t's source to res.path, through a partial file when the destination can
// rename, or server-side when the destination can copy from the source.
func (j *job) write(ctx context.Context, c *taskConns, t *task, res resolution) error {
	dstPath, overwrite := res.path, res.action == actOverwrite
	if cp, ok := vfs.As[vfs.Copier](c.dst); ok && cp.CanCopyFrom(c.src) {
		if err := j.recordStart(t, res, ""); err != nil {
			return err
		}
		if err := cp.CopyFrom(ctx, c.src, t.srcPath, dstPath); err != nil {
			return err
		}
		j.setBytes(t, t.size)
		return j.setAttrs(ctx, c.dst, dstPath, t.src)
	}
	renamer, ok := vfs.As[vfs.Renamer](c.dst)
	if !ok {
		if err := j.recordStart(t, res, ""); err != nil {
			return err
		}
		return j.stream(ctx, c, t, dstPath, 0)
	}
	partial := dstPath + j.r.opts.PartialSuffix
	var offset int64
	if pe, err := c.dst.Stat(ctx, partial); err == nil && pe.Type == vfs.TypeFile && pe.Size <= t.size &&
		c.src.Info().Caps.OpenOffset && c.dst.Info().Caps.CreateOffset {
		offset = pe.Size
		if ok, err := tailMatches(ctx, c, t.srcPath, partial, offset); err != nil {
			return err
		} else if !ok {
			j.log.Info("partial file differs from the source; starting over", "path", partial)
			offset = 0
		}
	}
	j.trackPartial(t, partial, true)
	if err := j.recordStart(t, res, partial); err != nil {
		return err
	}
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
			w.Close() // keep the partial for a retry or resume; the copy error is the one to report
		} else {
			w.Abort() //nolint:errcheck // the copy error is the one worth reporting
		}
		return err
	}
	return w.Close()
}

// tailMatches compares the last bytes before offset of the source and a partial file, so
// a resume doesn't append to a partial that came from a different version of the source.
func tailMatches(ctx context.Context, c *taskConns, srcPath, partial string, offset int64) (bool, error) {
	n := min(offset, tailCheck)
	a, err := readRange(ctx, c.src, srcPath, offset-n, n)
	if err != nil {
		return false, err
	}
	b, err := readRange(ctx, c.dst, partial, offset-n, n)
	if err != nil {
		return false, err
	}
	return bytes.Equal(a, b), nil
}

// sameHash reports whether two files have the same checksum. It uses an algorithm both
// backends compute, preferring cheap ones, and otherwise reads a file through the client.
func sameHash(ctx context.Context, a vfs.FS, ap string, b vfs.FS, bp string) (bool, error) {
	algo := negotiateHash(a, b)
	x, err := vfs.Hash(ctx, a, ap, algo)
	if err != nil {
		return false, err
	}
	y, err := vfs.Hash(ctx, b, bp, algo)
	if err != nil {
		return false, err
	}
	return bytes.Equal(x, y), nil
}

// negotiateHash picks the algorithm two backends compare files by: one both compute
// without the client reading (cheapest first, in vfs.HashPreference order), else one
// either side computes, else SHA-256 read through the client.
func negotiateHash(a, b vfs.FS) vfs.HashAlgo {
	algos := func(f vfs.FS) ([]vfs.HashAlgo, vfs.HashCost) {
		if h, ok := vfs.As[vfs.Hasher](f); ok {
			return h.HashAlgos(), h.HashCost()
		}
		return nil, vfs.CostRead
	}
	aa, ac := algos(a)
	ba, bc := algos(b)
	var common []vfs.HashAlgo
	for _, algo := range vfs.HashPreference {
		if slices.Contains(aa, algo) && slices.Contains(ba, algo) {
			common = append(common, algo)
		}
	}
	if len(common) > 0 {
		return common[0]
	}
	// One side computes it; the other reads. Prefer the side whose hashes are cheaper.
	first, second := aa, ba
	if bc < ac {
		first, second = ba, aa
	}
	for _, list := range [][]vfs.HashAlgo{first, second} {
		for _, algo := range vfs.HashPreference {
			if slices.Contains(list, algo) {
				return algo
			}
		}
	}
	return vfs.HashSHA256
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
	sh, ok1 := vfs.As[vfs.Hasher](c.src)
	dh, ok2 := vfs.As[vfs.Hasher](c.dst)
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
		rl, ok := vfs.As[vfs.Readlinker](c.src)
		if !ok {
			return vfs.PathError("readlink", t.srcPath, vfs.ErrNotSupported)
		}
		var err error
		if target, err = rl.Readlink(ctx, t.srcPath); err != nil {
			return err
		}
	}
	dstPath := t.dstPath
	if rp, ok := replayed(t); ok {
		dstPath = rp.path
		de, err := c.dst.Stat(ctx, dstPath)
		switch {
		case err == nil && de.Type == vfs.TypeSymlink && de.Target == target:
			return j.finishSymlink(ctx, c, t) // the earlier run made it
		case err == nil && rp.action == actOverwrite:
			if err := c.dst.Remove(ctx, dstPath); err != nil {
				return err
			}
		case err != nil && !errors.Is(err, vfs.ErrNotExist):
			return err
		}
	} else if de, err := c.dst.Stat(ctx, dstPath); err == nil {
		res := resolution{action: actOverwrite, path: dstPath}
		if !t.sync {
			if res, err = j.resolveConflict(ctx, c, t, de); err != nil {
				return err
			}
		}
		switch res.action {
		case actSkip:
			return errSkip
		case actContinue:
			return vfs.PathError("symlink", dstPath, vfs.ErrExist)
		}
		if err := j.recordStart(t, res, ""); err != nil {
			return err
		}
		if res.action == actOverwrite {
			if err := c.dst.Remove(ctx, dstPath); err != nil {
				return err
			}
		}
		dstPath = res.path
	} else if !errors.Is(err, vfs.ErrNotExist) {
		return err
	} else {
		if err := j.recordStart(t, resolution{action: actWrite, path: dstPath}, ""); err != nil {
			return err
		}
	}
	if err := c.dst.(vfs.Symlinker).Symlink(ctx, target, dstPath); err != nil {
		return err
	}
	return j.finishSymlink(ctx, c, t)
}

// finishSymlink removes a moved link's source.
func (j *job) finishSymlink(ctx context.Context, c *taskConns, t *task) error {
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
	if rp, ok := replayed(t); ok {
		if _, err := c.src.Stat(ctx, t.srcPath); errors.Is(err, vfs.ErrNotExist) {
			// The earlier run renamed it.
			if _, err := c.dst.Stat(ctx, rp.path); err != nil {
				return err
			}
			j.setBytes(t, t.size)
			return nil
		}
		return j.renameTo(ctx, c, t, rp)
	}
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
	res := resolution{action: actWrite, path: dstPath}
	if overwrite {
		res.action = actOverwrite
	}
	if err := j.recordStart(t, res, ""); err != nil {
		return err
	}
	return j.renameTo(ctx, c, t, res)
}

// renameTo renames t's source as res decided.
func (j *job) renameTo(ctx context.Context, c *taskConns, t *task, res resolution) error {
	var err error
	if res.action == actOverwrite {
		err = vfs.RenameReplace(ctx, c.src, t.srcPath, res.path)
	} else {
		err = c.src.(vfs.Renamer).Rename(ctx, t.srcPath, res.path, vfs.RenameOptions{})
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
	if _, err := fsys.Stat(ctx, t.srcPath); errors.Is(err, vfs.ErrNotExist) {
		return nil // gone already, perhaps trashed by an earlier run
	}
	if tr, ok := vfs.As[vfs.Trasher](fsys); ok {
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
	return vfs.PathError("trash", t.srcPath, fmt.Errorf("no trash available: %w", vfs.ErrNotSupported))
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
	if errors.Is(err, registry.ErrNoAnswer) && j.r.opts.Store != nil {
		// Wait for someone to answer: the job stops and resumes once given the answer.
		j.r.mu.Lock()
		j.interruptLocked(StateNeedsInput, q.Title+": "+q.Message)
		j.r.mu.Unlock()
		return ans, errInterrupted
	}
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

// needsInput reports whether err came from a prompt no one could answer, outside the
// prompts the job asks itself (which stop the job in ask).
func needsInput(err error) bool {
	return errors.Is(err, registry.ErrNoAnswer)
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
