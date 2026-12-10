package transfer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"samuelks.com/switchyard/internal/vfs"
)

// syncer plans a sync: copies for new and changed files, and for a mirror, deletions of
// destination entries the source lacks.
type syncer struct {
	planner
	opts    SyncOptions
	deletes []vfs.Entry // extraneous destination entries
	keep    []string    // each deletion's source counterpart
}

// planSync plans making Dest match the source directory's contents. Deletions are planned
// only once the whole source has been listed: a listing error in a directory leaves the
// destination's extras there in place, and MaxDelete is checked before any is planned.
func (j *job) planSync(conns *connSet) error {
	ctx := j.ctx
	opts := *j.spec.Sync
	srcLoc, dstLoc := j.spec.Sources[0], j.spec.Dest
	src, err := conns.get(ctx, srcLoc.Site)
	if err != nil {
		return err
	}
	dst, err := conns.get(ctx, dstLoc.Site)
	if err != nil {
		return err
	}
	se, err := vfs.StatFollow(ctx, src, srcLoc.Path)
	srcMissing := errors.Is(err, vfs.ErrNotExist)
	switch {
	case srcMissing && (!opts.Mirror || !opts.AllowEmptySource):
		return fmt.Errorf("source: %w", err)
	case err != nil && !srcMissing:
		return fmt.Errorf("source: %w", err)
	case err == nil && !se.IsDir():
		return vfs.PathError("sync", srcLoc.Path, vfs.ErrNotDir)
	}
	de, err := vfs.StatFollow(ctx, dst, dstLoc.Path)
	dstExists := err == nil
	switch {
	case err != nil && !errors.Is(err, vfs.ErrNotExist):
		return fmt.Errorf("destination: %w", err)
	case dstExists && !de.IsDir():
		return vfs.PathError("sync", dstLoc.Path, vfs.ErrNotDir)
	}
	if srcLoc.Site == dstLoc.Site && (vfs.IsWithin(dstLoc.Path, srcLoc.Path) || vfs.IsWithin(srcLoc.Path, dstLoc.Path)) {
		return errors.New("source and destination overlap")
	}
	if opts.Mirror && !opts.AllowEmptySource && dstExists {
		srcEmpty := srcMissing
		if !srcEmpty {
			if srcEmpty, err = isEmpty(ctx, src, srcLoc.Path); err != nil {
				return fmt.Errorf("source: %w", err)
			}
		}
		dstEmpty, err := isEmpty(ctx, dst, dstLoc.Path)
		if err != nil {
			return fmt.Errorf("destination: %w", err)
		}
		if srcEmpty && !dstEmpty {
			return errors.New("the source is empty or missing but the destination is not; a mirror would delete everything (allow it with --allow-empty-source)")
		}
	}
	s := &syncer{
		j: j, src: src, dst: dst, srcSite: srcLoc.Site, dstSite: dstLoc.Site,
		symlinks: j.symlinkMode(dst), fold: folder(caseInsensitive(ctx, dst, dstLoc.Path)), loops: &vfs.LoopDetector{},
		opts: opts,
	}
	root := &task{srcSite: srcLoc.Site, srcPath: srcLoc.Path, dstSite: dstLoc.Site, dstPath: dstLoc.Path, src: se, node: j.root}
	s.dir(ctx, root, srcLoc.Path, dstExists, srcMissing, 0, "")
	if ctx.Err() != nil || !opts.Mirror {
		return nil
	}
	if opts.MaxDelete > 0 && len(s.deletes) > opts.MaxDelete {
		return fmt.Errorf("the mirror would delete %d entries, more than the maximum of %d; nothing was deleted", len(s.deletes), opts.MaxDelete)
	}
	for i, d := range s.deletes {
		t := &task{srcSite: dstLoc.Site, srcPath: d.Path, src: d, node: j.root, counts: true, keepSite: srcLoc.Site, keepPath: s.keep[i]}
		switch {
		case j.spec.DeleteMode == DeleteTrash:
			t.op, t.planOp = opTrash, "trash"
		case d.IsDir():
			t.op, t.planOp = opRemoveAll, "delete"
		default:
			t.op, t.planOp = opRemove, "delete"
		}
		j.add(t)
	}
	return nil
}

func isEmpty(ctx context.Context, fsys vfs.FS, dir string) (bool, error) {
	for _, err := range fsys.List(ctx, dir) {
		return false, err
	}
	return true, nil
}

// dir syncs directory t.srcPath (listed from listPath) into t.dstPath, creating it unless
// exists. srcGone means the source directory is missing, as allowed for a mirror.
func (s *syncer) dir(ctx context.Context, t *task, listPath string, exists, srcGone bool, depth int, rel string) {
	j := s.j
	created := !exists || j.recorded(TaskKey{Op: opMkdir.String(), SrcSite: t.srcSite, SrcPath: t.srcPath, DstPath: t.dstPath})
	j.r.mu.Lock()
	n := j.newNodeLocked(t.node, exists)
	if created {
		t.op, t.creates, t.planOp = opMkdir, n, "mkdir"
		j.addLocked(t)
		if !srcGone && (!j.spec.NoModTime || !j.spec.NoMode) {
			j.addPostLocked(n, &task{op: opSetAttrs, dstSite: s.dstSite, dstPath: t.dstPath, src: t.src})
		}
	}
	j.r.mu.Unlock()
	defer func() {
		j.r.mu.Lock()
		j.listedLocked(n)
		j.r.mu.Unlock()
	}()
	f := j.spec.Filters
	if f.MaxDepth > 0 && depth >= f.MaxDepth {
		return
	}
	var children []vfs.Entry
	if !srcGone {
		var err error
		if children, err = listAll(ctx, s.src, listPath); err != nil {
			if ctx.Err() == nil {
				j.planError(opCopy, t.srcPath, err, false)
			}
			return
		}
	}
	var index map[string]vfs.Entry
	if exists {
		var err error
		if index, err = indexDir(ctx, s.dst, t.dstPath, s.fold); err != nil {
			if ctx.Err() == nil {
				j.planError(opCopy, t.dstPath, err, false)
			}
			return
		}
	}
	seen := make(map[string]bool, len(children))
	for _, c := range children {
		if ctx.Err() != nil || !j.waitToPlan() {
			return
		}
		crel := path.Join(rel, c.Name)
		key := s.fold(c.Name)
		seen[key] = true // excluded entries are left alone, not deleted
		if excluded(f, c.Name, crel) {
			continue
		}
		d, have := index[key]
		s.entry(ctx, c, d, have, t.dstPath, n, depth+1, crel)
	}
	if !s.opts.Mirror || !exists {
		return
	}
	var extra []vfs.Entry
	for key, d := range index {
		if seen[key] || strings.HasSuffix(d.Name, j.r.opts.PartialSuffix) || excluded(f, d.Name, path.Join(rel, d.Name)) {
			continue
		}
		extra = append(extra, d)
	}
	slices.SortFunc(extra, func(a, b vfs.Entry) int { return cmp.Compare(a.Name, b.Name) })
	for _, d := range extra {
		s.deletes = append(s.deletes, d)
		s.keep = append(s.keep, vfs.Join(listPath, d.Name))
	}
}

// entry syncs source entry c into dstDir, where d is the destination entry if have.
func (s *syncer) entry(ctx context.Context, c, d vfs.Entry, have bool, dstDir string, n *node, depth int, rel string) {
	j := s.j
	listPath := c.Path
	if c.Type == vfs.TypeSymlink {
		switch s.symlinks {
		case SymlinksSkip:
			return
		case SymlinksPreserve:
			if _, ok := vfs.As[vfs.Symlinker](s.dst); !ok {
				j.planError(opSymlink, c.Path, vfs.PathError("symlink", c.Path, vfs.ErrNotSupported), false)
				return
			}
		case SymlinksFollow:
			resolved, target, err := vfs.ResolveLinks(ctx, s.src, c.Path)
			if err != nil {
				j.planError(opCopy, c.Path, err, false)
				return
			}
			target.Name, target.Path = c.Name, c.Path
			c, listPath = target, resolved
		}
	}
	name := c.Name
	if have {
		name = d.Name
	}
	t := &task{srcSite: s.srcSite, srcPath: c.Path, dstSite: s.dstSite, dstPath: vfs.Join(dstDir, name), src: c, node: n}
	mismatch := func() {
		j.planError(opCopy, t.dstPath, vfs.PathError("sync", t.dstPath, errors.Join(vfs.ErrExist, fmt.Errorf("destination is a %s, source a %s", d.Type, c.Type))), false)
	}
	switch {
	case c.IsDir():
		if have && !d.IsDir() {
			mismatch()
			return
		}
		if s.symlinks == SymlinksFollow && !s.loops.Visit(c, listPath) {
			j.planError(opCopy, c.Path, fmt.Errorf("symlink loop: directory already synced: %w", vfs.ErrLinkLoop), true)
			return
		}
		s.dir(ctx, t, listPath, have, false, depth, rel)
	case c.Type == vfs.TypeSymlink:
		if have && d.Type == vfs.TypeSymlink && d.Target == c.Target {
			return
		}
		if have && d.IsDir() {
			mismatch()
			return
		}
		t.op, t.counts, t.planOp, t.sync = opSymlink, true, "symlink", have
		j.add(t)
	case c.Type == vfs.TypeFile:
		if !included(j.spec.Filters, c.Name, rel) {
			return
		}
		if have && d.Type != vfs.TypeFile {
			mismatch()
			return
		}
		t.op, t.counts, t.size, t.planOp = opCopy, true, c.Size, "copy"
		if have {
			same, err := s.same(ctx, c, d)
			if err != nil {
				j.planError(opCopy, t.dstPath, err, false)
				return
			}
			if same {
				return
			}
			t.sync, t.planOp = true, "update"
			t.checkHash = s.opts.Compare == CompareHash && c.Size == d.Size
		}
		j.add(t)
	default:
		j.planError(opCopy, c.Path, vfs.PathError("sync", c.Path, errors.Join(vfs.ErrNotSupported, errors.New("not a regular file"))), true)
	}
}

// same reports whether destination file d is up to date with source file c. In hash mode
// files of equal size are compared when the copy runs, except in a dry run.
func (s *syncer) same(ctx context.Context, c, d vfs.Entry) (bool, error) {
	if c.Size != d.Size {
		return false, nil
	}
	switch s.opts.Compare {
	case CompareSize:
		return true, nil
	case CompareHash:
		if s.j.dryRun() {
			return sameHash(ctx, s.src, c.Path, s.dst, d.Path)
		}
		return false, nil
	}
	return !d.ModTime.IsZero() && sameTime(c.ModTime, d.ModTime), nil
}
