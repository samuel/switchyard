package transfer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"samuelks.com/switchyard/internal/vfs"
)

// connSet holds connections for one planner, released together.
type connSet struct {
	r        *Runner
	conns    map[string]vfs.FS
	releases []func()
}

func (c *connSet) get(ctx context.Context, site string) (vfs.FS, error) {
	if f, ok := c.conns[site]; ok {
		return f, nil
	}
	f, release, err := c.r.opts.Conns.Acquire(ctx, site)
	if err != nil {
		return nil, err
	}
	if c.conns == nil {
		c.conns = make(map[string]vfs.FS)
	}
	c.conns[site] = f
	c.releases = append(c.releases, release)
	return f, nil
}

func (c *connSet) release() {
	for _, r := range c.releases {
		r()
	}
	c.conns, c.releases = nil, nil
}

// plan runs the job's planner.
func (j *job) plan() {
	conns := &connSet{r: j.r}
	defer conns.release()
	j.r.mu.Lock()
	j.updateStateLocked()
	j.r.mu.Unlock()

	var err error
	switch j.spec.Kind {
	case KindCopy, KindMove:
		err = j.planTransfer(conns)
	case KindDelete:
		j.planDelete(conns)
	case KindDownload:
		err = j.planDownload(conns)
	case KindSync:
		err = j.planSync(conns)
	}

	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	switch {
	case err == nil || j.canceled:
	case needsInput(err) && j.r.opts.Store != nil:
		j.interruptLocked(StateNeedsInput, err.Error())
	default:
		j.failJobLocked(err)
	}
	j.listedLocked(j.root)
	j.planners--
	j.dirty.Store(true)
	j.updateStateLocked()
	j.maybeFinishLocked()
}

// planner walks one source tree for a copy or move.
type planner struct {
	j        *job
	src, dst vfs.FS
	srcSite  string
	dstSite  string
	symlinks SymlinkMode
	move     bool
	rename   bool // moves use Rename on the source site
	fold     func(string) string
	loops    *vfs.LoopDetector
}

// symlinkMode resolves SymlinksDefault for dst.
func (j *job) symlinkMode(dst vfs.FS) SymlinkMode {
	if j.spec.Symlinks != SymlinksDefault {
		return j.spec.Symlinks
	}
	if _, ok := vfs.As[vfs.Symlinker](dst); ok {
		return SymlinksPreserve
	}
	return SymlinksFollow
}

// destDir stats the destination directory, following links.
func (j *job) destDir(ctx context.Context, dst vfs.FS) error {
	e, err := vfs.StatFollow(ctx, dst, j.spec.Dest.Path)
	if err != nil {
		return fmt.Errorf("destination: %w", err)
	}
	if !e.IsDir() {
		return vfs.PathError("destination", j.spec.Dest.Path, vfs.ErrNotDir)
	}
	return nil
}

func (j *job) planTransfer(conns *connSet) error {
	ctx := j.ctx
	dst, err := conns.get(ctx, j.spec.Dest.Site)
	if err != nil {
		return err
	}
	if err := j.destDir(ctx, dst); err != nil {
		return err
	}
	mode := j.symlinkMode(dst)
	fold := folder(caseInsensitive(ctx, dst, j.spec.Dest.Path))
	index, err := indexDir(ctx, dst, j.spec.Dest.Path, fold)
	if err != nil {
		return fmt.Errorf("destination: %w", err)
	}
	for _, loc := range j.spec.Sources {
		if ctx.Err() != nil {
			return nil
		}
		src, err := conns.get(ctx, loc.Site)
		if err != nil {
			j.planError(opCopy, loc.Path, err, false)
			continue
		}
		p := &planner{
			j: j, src: src, dst: dst, srcSite: loc.Site, dstSite: j.spec.Dest.Site,
			symlinks: mode, move: j.spec.Kind == KindMove, fold: fold, loops: &vfs.LoopDetector{},
		}
		if _, ok := vfs.As[vfs.Renamer](src); ok && p.move && loc.Site == j.spec.Dest.Site {
			p.rename = true
		}
		e, err := src.Stat(ctx, loc.Path)
		if err != nil {
			if !j.handled(loc, err) {
				j.planError(opCopy, loc.Path, err, false)
			}
			continue
		}
		name := j.spec.DestName
		if name == "" {
			name = vfs.Base(loc.Path)
		}
		if loc.Path == "/" && j.spec.DestName == "" {
			j.planError(opCopy, loc.Path, errors.New("can't copy the root without a destination name"), false)
			continue
		}
		if loc.Site == j.spec.Dest.Site && vfs.IsWithin(j.spec.Dest.Path, loc.Path) {
			j.planError(opCopy, loc.Path, vfs.PathError("copy", loc.Path, errors.Join(vfs.ErrInvalid, errors.New("destination is inside the source"))), false)
			continue
		}
		p.entry(ctx, loc.Path, e, j.spec.Dest.Path, name, index, j.root, 0, "")
	}
	return nil
}

// entry plans one source entry e at srcPath into dstDir/name inside node n. index holds the
// existing entries of dstDir; nil when dstDir is new.
func (p *planner) entry(ctx context.Context, srcPath string, e vfs.Entry, dstDir, name string, index map[string]vfs.Entry, n *node, depth int, rel string) {
	j := p.j
	if depth > 0 && excluded(j.spec.Filters, e.Name, rel) {
		return
	}
	listPath := srcPath // where a directory's children are listed
	followed := false
	if e.Type == vfs.TypeSymlink && !p.rename {
		switch p.symlinks {
		case SymlinksSkip:
			return
		case SymlinksPreserve:
			if _, ok := vfs.As[vfs.Symlinker](p.dst); !ok {
				j.planError(opSymlink, srcPath, vfs.PathError("symlink", srcPath, vfs.ErrNotSupported), false)
				return
			}
		case SymlinksFollow:
			resolved, target, err := vfs.ResolveLinks(ctx, p.src, srcPath)
			if err != nil {
				j.planError(opCopy, srcPath, err, false)
				return
			}
			target.Name, target.Path = e.Name, srcPath
			e, listPath, followed = target, resolved, true
		}
	}
	if depth > 0 && !e.IsDir() && !included(j.spec.Filters, e.Name, rel) {
		return
	}

	key := p.fold(name)
	if other, ok := j.claimName(n, key, name); !ok {
		j.planError(opCopy, srcPath, fmt.Errorf("name collides with %q at the destination", other), false)
		return
	}
	existing, exists := index[key]
	if exists {
		name = existing.Name // write to the entry that is already there
	}
	dstPath := vfs.Join(dstDir, name)
	t := &task{srcSite: p.srcSite, srcPath: srcPath, dstSite: p.dstSite, dstPath: dstPath, src: e, node: n, move: p.move}

	if p.rename && (!exists || !existing.IsDir() || !e.IsDir()) {
		t.op, t.counts, t.size = opRename, true, sizeOf(e)
		j.add(t)
		return
	}

	switch {
	case e.IsDir():
		if p.symlinks == SymlinksFollow && !p.loops.Visit(e, listPath) {
			j.planError(opCopy, srcPath, fmt.Errorf("symlink loop: directory already copied: %w", vfs.ErrLinkLoop), true)
			return
		}
		p.dir(ctx, t, listPath, followed, exists, existing, depth, rel)
	case e.Type == vfs.TypeSymlink:
		t.op, t.counts = opSymlink, true
		j.add(t)
	case e.Type == vfs.TypeFile:
		t.op, t.counts, t.size = opCopy, true, e.Size
		j.add(t)
	default:
		j.planError(opCopy, srcPath, vfs.PathError("copy", srcPath, errors.Join(vfs.ErrNotSupported, errors.New("not a regular file"))), true)
	}
}

func sizeOf(e vfs.Entry) int64 {
	if e.Type == vfs.TypeFile {
		return e.Size
	}
	return 0
}

// dir plans a directory: its mkdir (or merge), its children listed from listPath, and its
// post tasks. A followed link to a directory is copied even in a move: only the link is
// removed, never what it points to.
func (p *planner) dir(ctx context.Context, t *task, listPath string, followed bool, exists bool, existing vfs.Entry, depth int, rel string) {
	j := p.j
	if exists && !existing.IsDir() {
		j.planError(opMkdir, t.dstPath, vfs.PathError("mkdir", t.dstPath, errors.Join(vfs.ErrExist, errors.New("destination exists and is not a directory"))), false)
		return
	}
	// A directory an earlier run of the job created counts as created, so it still gets
	// its attributes set.
	created := !exists || j.recorded(TaskKey{Op: opMkdir.String(), SrcSite: t.srcSite, SrcPath: t.srcPath, DstPath: t.dstPath})
	j.r.mu.Lock()
	n := j.newNodeLocked(t.node, exists)
	if created {
		t.op, t.creates = opMkdir, n
		j.addLocked(t)
	}
	if created && (!j.spec.NoModTime || !j.spec.NoMode) {
		j.addPostLocked(n, &task{op: opSetAttrs, dstSite: p.dstSite, dstPath: t.dstPath, src: t.src})
	}
	if p.move {
		j.addPostLocked(n, &task{op: opRemove, srcSite: p.srcSite, srcPath: t.srcPath, allowNotEmpty: true})
	}
	j.r.mu.Unlock()
	defer func() {
		j.r.mu.Lock()
		j.listedLocked(n)
		j.r.mu.Unlock()
	}()

	if max := j.spec.Filters.MaxDepth; max > 0 && depth >= max {
		return
	}
	children, err := listAll(ctx, p.src, listPath)
	if err != nil {
		if ctx.Err() == nil {
			j.planError(opCopy, t.srcPath, err, false)
		}
		return
	}
	cp := p
	if followed && p.move {
		copyOnly := *p
		copyOnly.move = false
		cp = &copyOnly
	}
	var index map[string]vfs.Entry
	if exists {
		if index, err = indexDir(ctx, p.dst, t.dstPath, p.fold); err != nil {
			if ctx.Err() == nil {
				j.planError(opCopy, t.dstPath, err, false)
			}
			return
		}
	}
	for _, c := range children {
		if ctx.Err() != nil || !j.waitToPlan() {
			return
		}
		cp.entry(ctx, c.Path, c, t.dstPath, c.Name, index, n, depth+1, path.Join(rel, c.Name))
	}
}

// waitToPlan blocks while the job is paused or has too much pending; it reports whether
// planning should go on.
func (j *job) waitToPlan() bool {
	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	j.waitUnpausedLocked()
	j.waitSpaceLocked()
	return !j.canceled && !j.r.closed
}

// handled reports whether a source that is missing (err) was moved or deleted by an
// earlier run of the job: a resumed delete counts any missing source as deleted, and a
// resumed move one that a recorded task started on.
func (j *job) handled(loc vfs.Location, err error) bool {
	if j.records == nil || !errors.Is(err, vfs.ErrNotExist) {
		return false
	}
	if j.spec.Kind == KindDelete {
		return true
	}
	if j.spec.Kind != KindMove {
		return false
	}
	for k := range j.records {
		if k.SrcSite == loc.Site && vfs.IsWithin(k.SrcPath, loc.Path) {
			j.log.Info("source was moved by an earlier run", "path", loc.Path)
			return true
		}
	}
	return false
}

// recorded reports whether an earlier run of the job started the task with key k.
func (j *job) recorded(k TaskKey) bool {
	_, ok := j.records[k]
	return ok
}

func (j *job) add(t *task) {
	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	j.addLocked(t)
}

func (j *job) planError(o op, p string, err error, skipped bool) {
	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	j.planErrorLocked(o, p, err, skipped)
}

// claimName records that name (folded to key) goes into n. It fails, returning the other
// name, when a different source name already took the key.
func (j *job) claimName(n *node, key, name string) (string, bool) {
	j.r.mu.Lock()
	defer j.r.mu.Unlock()
	if n.names == nil {
		n.names = make(map[string]string)
	}
	if other, ok := n.names[key]; ok && other != name {
		return other, false
	}
	n.names[key] = name
	return "", true
}

// caseInsensitive reports whether dir's volume ignores case. A backend reports one value
// for all its volumes, so when dir has a name with letters this probes it with the case
// swapped: the same entry means insensitive, a missing or different one sensitive. The
// probe looks at the volume holding dir's name, which differs only when dir is a mount
// point.
func caseInsensitive(ctx context.Context, fsys vfs.FS, dir string) bool {
	reported := fsys.Info().Caps.CaseInsensitive
	for p := dir; p != "/"; p = vfs.Dir(p) {
		name := vfs.Base(p)
		swapped := swapCase(name)
		if swapped == name {
			continue
		}
		orig, err := fsys.Stat(ctx, p)
		if err != nil || orig.ID == "" {
			return reported
		}
		other, err := fsys.Stat(ctx, vfs.Join(vfs.Dir(p), swapped))
		switch {
		case errors.Is(err, vfs.ErrNotExist):
			return false
		case err != nil || other.ID == "":
			return reported
		}
		return other.ID == orig.ID
	}
	return reported
}

// swapCase swaps the case of every letter in s.
func swapCase(s string) string {
	return strings.Map(func(r rune) rune {
		if u := unicode.ToUpper(r); u != r {
			return u
		}
		return unicode.ToLower(r)
	}, s)
}

// folder returns the function that maps names to the key the destination compares them
// by. Names always match by NFC form; case is folded on case-insensitive volumes.
func folder(caseInsensitive bool) func(string) string {
	if caseInsensitive {
		fold := cases.Fold()
		return func(s string) string { return fold.String(norm.NFC.String(s)) }
	}
	return norm.NFC.String
}

// indexDir lists dir and keys its entries by folded name.
func indexDir(ctx context.Context, fsys vfs.FS, dir string, fold func(string) string) (map[string]vfs.Entry, error) {
	index := make(map[string]vfs.Entry)
	for e, err := range fsys.List(ctx, dir) {
		if err != nil {
			return nil, err
		}
		index[fold(e.Name)] = e
	}
	return index, nil
}

// listAll lists dir sorted by name.
func listAll(ctx context.Context, fsys vfs.FS, dir string) ([]vfs.Entry, error) {
	var out []vfs.Entry
	for e, err := range fsys.List(ctx, dir) {
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b vfs.Entry) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

// excluded reports whether name (at rel below the selected source) is filtered out
// regardless of its type.
func excluded(f Filters, name, rel string) bool {
	if f.SkipHidden && strings.HasPrefix(name, ".") {
		return true
	}
	return matchAny(f.Exclude, name, rel)
}

// included reports whether a file passes the include patterns.
func included(f Filters, name, rel string) bool {
	return len(f.Include) == 0 || matchAny(f.Include, name, rel)
}

func matchAny(patterns []string, name, rel string) bool {
	for _, pat := range patterns {
		subject := name
		if strings.Contains(pat, "/") {
			subject = rel
		}
		if ok, _ := path.Match(pat, subject); ok { // patterns are validated on submit
			return true
		}
	}
	return false
}

func (j *job) planDelete(conns *connSet) {
	ctx := j.ctx
	for _, loc := range j.spec.Sources {
		if ctx.Err() != nil {
			return
		}
		fsys, err := conns.get(ctx, loc.Site)
		if err != nil {
			j.planError(opRemove, loc.Path, err, false)
			continue
		}
		e, err := fsys.Stat(ctx, loc.Path)
		if err != nil {
			if !j.handled(loc, err) {
				j.planError(opRemove, loc.Path, err, false)
			}
			continue
		}
		if loc.Path == "/" {
			j.planError(opRemove, loc.Path, vfs.PathError("remove", "/", vfs.ErrInvalid), false)
			continue
		}
		t := &task{srcSite: loc.Site, srcPath: loc.Path, src: e, node: j.root, counts: true}
		switch {
		case j.spec.DeleteMode == DeleteTrash:
			t.op = opTrash
			j.add(t)
		case !e.IsDir():
			t.op = opRemove
			j.add(t)
		case j.spec.Filters.IsZero():
			t.op = opRemoveAll
			j.add(t)
		default:
			j.planDeleteDir(ctx, fsys, t, 0, "")
		}
	}
}

// planDeleteDir plans removing directory t.srcPath file by file, children first, honoring
// filters.
func (j *job) planDeleteDir(ctx context.Context, fsys vfs.FS, t *task, depth int, rel string) {
	j.r.mu.Lock()
	n := j.newNodeLocked(t.node, true)
	t.op, t.node, t.allowNotEmpty = opRemove, nil, true
	j.addPostLocked(n, t)
	j.progress.FilesTotal++ // the directory itself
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
	children, err := listAll(ctx, fsys, t.srcPath)
	if err != nil {
		if ctx.Err() == nil {
			j.planError(opRemove, t.srcPath, err, false)
		}
		return
	}
	for _, c := range children {
		if ctx.Err() != nil || !j.waitToPlan() {
			return
		}
		crel := path.Join(rel, c.Name)
		if excluded(f, c.Name, crel) {
			continue
		}
		ct := &task{op: opRemove, srcSite: t.srcSite, srcPath: c.Path, src: c, node: n, counts: true}
		if c.IsDir() {
			j.planDeleteDir(ctx, fsys, ct, depth+1, crel)
			continue
		}
		if !included(f, c.Name, crel) {
			continue
		}
		j.add(ct)
	}
}

func (j *job) planDownload(conns *connSet) error {
	dst, err := conns.get(j.ctx, j.spec.Dest.Site)
	if err != nil {
		return err
	}
	if j.spec.Download.URL.IsZero() {
		// Signed URLs are never stored; a resumed download asks for a fresh one.
		if j.spec.Download.RenewToken == "" {
			return errors.New("the download link was not kept; run the action again")
		}
		j.r.mu.Lock()
		src := *j.spec.Download
		j.r.mu.Unlock()
		if err := j.renew(j.ctx, &src); err != nil {
			return err
		}
	}
	if err := j.destDir(j.ctx, dst); err != nil {
		return err
	}
	name := j.spec.DestName
	if name == "" {
		name = j.spec.Download.Name
	}
	j.add(&task{
		op: opDownload, dstSite: j.spec.Dest.Site, dstPath: vfs.Join(j.spec.Dest.Path, name),
		node: j.root, counts: true, size: max(j.spec.Download.Size, 0),
	})
	return nil
}
