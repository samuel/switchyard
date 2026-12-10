package vfstest

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"strconv"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/vfs"
)

var capTests = []test{
	{name: "Renamer", fn: testRenamer, skip: implements[vfs.Renamer]("Renamer")},
	{name: "RenameReplace", fn: testRenameReplace, skip: implements[vfs.Renamer]("Renamer")},
	{name: "Copier", fn: testCopier, skip: implements[vfs.Copier]("Copier")},
	{name: "RemoveAll", fn: testRemoveAll},
	{name: "Trasher", fn: testTrasher, skip: implements[vfs.Trasher]("Trasher")},
	{name: "Chmoder", fn: testChmoder, skip: implements[vfs.Chmoder]("Chmoder")},
	{name: "Chowner", fn: testChowner, skip: implements[vfs.Chowner]("Chowner")},
	{name: "Chtimeser", fn: testChtimeser, skip: implements[vfs.Chtimeser]("Chtimeser")},
	{name: "Symlinks", fn: testSymlinks, skip: implements[vfs.Symlinker]("Symlinker")},
	{name: "Hasher", fn: testHasher, skip: implements[vfs.Hasher]("Hasher")},
	{name: "Actioner", fn: testActioner, skip: implements[action.Actioner]("action.Actioner")},
	{name: "Watcher", fn: testWatcher, skip: implements[vfs.Watcher]("Watcher")},
	{name: "Usager", fn: testUsager, skip: implements[vfs.Usager]("Usager")},
}

func testUsager(t *testing.T, h *harness) {
	ctx := t.Context()
	u, _ := vfs.As[vfs.Usager](h.fs)
	h.write(h.path("f"), []byte("x"))
	for _, p := range []string{h.dir, h.path("f")} {
		got, err := u.Usage(ctx, p)
		if err != nil {
			t.Fatalf("Usage(%s): %v", p, err)
		}
		if got.Total < -1 || got.Free < -1 || got.Avail < -1 {
			t.Errorf("Usage(%s) = %+v: negative values other than -1", p, got)
		}
		if got.Total >= 0 && (got.Free > got.Total || got.Avail > got.Total) {
			t.Errorf("Usage(%s) = %+v: free space above the total", p, got)
		}
	}
	if _, err := u.Usage(ctx, h.path("missing")); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("Usage of a missing path: %v, want ErrNotExist", err)
	}
}

func testRenamer(t *testing.T, h *harness) {
	ctx := t.Context()
	r := h.fs.(vfs.Renamer)
	a, b := h.path("a"), h.path("b")
	h.write(a, []byte("A"))
	idBefore := h.stat(a).ID
	if err := r.Rename(ctx, a, b, vfs.RenameOptions{}); err != nil {
		t.Fatal(err)
	}
	h.wantNotExist(a)
	h.wantContent(b, []byte("A"))
	if id := h.stat(b).ID; id != idBefore {
		t.Errorf("ID changed across rename: %q, then %q", idBefore, id)
	}

	if err := r.Rename(ctx, b, b, vfs.RenameOptions{}); err != nil {
		t.Errorf("rename onto itself: %v", err)
	}
	wantErr(t, "rename missing source", r.Rename(ctx, a, h.path("c"), vfs.RenameOptions{}), vfs.ErrNotExist)
	wantErr(t, "rename into missing directory", r.Rename(ctx, b, h.path("missing", "b"), vfs.RenameOptions{}), vfs.ErrNotExist)

	c := h.path("c")
	h.write(c, []byte("C"))
	wantErr(t, "rename onto existing file", r.Rename(ctx, b, c, vfs.RenameOptions{}), vfs.ErrExist)
	h.wantContent(c, []byte("C"))
	if err := r.Rename(ctx, b, c, vfs.RenameOptions{Overwrite: true}); err != nil {
		t.Fatalf("rename with overwrite: %v", err)
	}
	h.wantNotExist(b)
	h.wantContent(c, []byte("A"))

	dir := h.path("dir")
	h.mkdir(dir)
	wantErr(t, "overwrite a directory", r.Rename(ctx, c, dir, vfs.RenameOptions{Overwrite: true}), vfs.ErrExist)

	// Directories move with their contents, but not into themselves.
	h.write(vfs.Join(dir, "inner"), []byte("I"))
	moved := h.path("moved")
	if err := r.Rename(ctx, dir, moved, vfs.RenameOptions{}); err != nil {
		t.Fatal(err)
	}
	h.wantNotExist(dir)
	h.wantContent(vfs.Join(moved, "inner"), []byte("I"))
	wantErr(t, "rename into own subtree", r.Rename(ctx, moved, vfs.Join(moved, "x"), vfs.RenameOptions{}), vfs.ErrInvalid)

	// Moving into another directory.
	if err := r.Rename(ctx, c, vfs.Join(moved, "c"), vfs.RenameOptions{}); err != nil {
		wantErr(t, "rename across directories", err, vfs.ErrNotSupported)
	} else {
		h.wantContent(vfs.Join(moved, "c"), []byte("A"))
	}
}

func testRenameReplace(t *testing.T, h *harness) {
	ctx := t.Context()
	from, to := h.path("partial"), h.path("final")
	h.write(from, []byte("new"))
	if err := vfs.RenameReplace(ctx, h.fs, from, to); err != nil {
		t.Fatal(err)
	}
	h.wantContent(to, []byte("new"))
	h.write(from, []byte("newer"))
	if err := vfs.RenameReplace(ctx, h.fs, from, to); err != nil {
		t.Fatal(err)
	}
	h.wantNotExist(from)
	h.wantContent(to, []byte("newer"))
	if got := h.list(h.dir); len(got) != 1 {
		t.Errorf("leftover entries after replace: %v", keys(got))
	}
}

func testCopier(t *testing.T, h *harness) {
	ctx := t.Context()
	c := h.fs.(vfs.Copier)
	if !c.CanCopyFrom(h.fs) {
		t.Skip("backend can't copy within the same instance")
	}
	src, dst := h.path("src"), h.path("dst")
	data := pattern(200 << 10)
	h.write(src, data)
	if err := c.CopyFrom(ctx, h.fs, src, dst); err != nil {
		t.Fatal(err)
	}
	h.wantContent(dst, data)
	h.wantContent(src, data)

	h.write(src, []byte("changed"))
	if err := c.CopyFrom(ctx, h.fs, src, dst); err != nil {
		t.Fatalf("copy over existing file: %v", err)
	}
	h.wantContent(dst, []byte("changed"))
	if h.stat(src).ID != "" && h.stat(src).ID == h.stat(dst).ID {
		t.Error("copy shares the source's ID")
	}

	dir := h.path("dir")
	h.mkdir(dir)
	wantErr(t, "copy a directory", c.CopyFrom(ctx, h.fs, dir, h.path("dir2")), vfs.ErrIsDir)
	wantErr(t, "copy onto a directory", c.CopyFrom(ctx, h.fs, src, dir), vfs.ErrIsDir)
	wantErr(t, "copy missing source", c.CopyFrom(ctx, h.fs, h.path("missing"), dst), vfs.ErrNotExist)

	// The vfs.CopyFile helper picks the same path.
	if err := vfs.CopyFile(ctx, h.fs, h.path("helper"), h.fs, src); err != nil {
		t.Fatal(err)
	}
	h.wantContent(h.path("helper"), []byte("changed"))
}

// testRemoveAll runs against every backend: vfs.RemoveAll uses RemoveAller when present
// and falls back to walking otherwise.
func testRemoveAll(t *testing.T, h *harness) {
	ctx := t.Context()
	root := h.path("tree")
	h.mkdir(root)
	h.mkdir(vfs.Join(root, "a"))
	h.mkdir(vfs.Join(root, "a", "b"))
	h.write(vfs.Join(root, "a", "b", "f"), []byte("x"))
	h.write(vfs.Join(root, "g"), []byte("y"))
	if err := vfs.RemoveAll(ctx, h.fs, root); err != nil {
		t.Fatal(err)
	}
	h.wantNotExist(root)
	if err := vfs.RemoveAll(ctx, h.fs, root); err != nil {
		t.Errorf("remove missing tree: %v", err)
	}
	file := h.path("file")
	h.write(file, nil)
	if err := vfs.RemoveAll(ctx, h.fs, file); err != nil {
		t.Fatal(err)
	}
	h.wantNotExist(file)
	h.stat(h.dir)
}

func testTrasher(t *testing.T, h *harness) {
	ctx := t.Context()
	tr := h.fs.(vfs.Trasher)
	if tr.TrashInfo().Label == "" {
		t.Error("TrashInfo has no label")
	}
	file := h.path("file")
	h.write(file, []byte("x"))
	ok, err := tr.CanTrash(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Skip("trash unavailable here")
	}
	if err := tr.Trash(ctx, file); err != nil {
		t.Fatal(err)
	}
	h.wantNotExist(file)

	dir := h.path("dir")
	h.mkdir(dir)
	h.write(vfs.Join(dir, "inner"), nil)
	if err := tr.Trash(ctx, dir); err != nil {
		t.Fatal(err)
	}
	h.wantNotExist(dir)
	wantErr(t, "trash missing", tr.Trash(ctx, file), vfs.ErrNotExist)
	if ok, err := tr.CanTrash(ctx, file); ok && err == nil {
		t.Error("CanTrash(missing) = true")
	}
}

func testChmoder(t *testing.T, h *harness) {
	p := h.path("f")
	h.write(p, nil)
	for _, mode := range []fs.FileMode{0o600, 0o755, 0o640} {
		if err := h.fs.(vfs.Chmoder).Chmod(t.Context(), p, mode); err != nil {
			t.Fatal(err)
		}
		if got := h.stat(p).Mode.Perm(); got != mode {
			t.Errorf("mode = %v, want %v", got, mode)
		}
	}
}

func testChowner(t *testing.T, h *harness) {
	p := h.path("f")
	h.write(p, nil)
	before := h.stat(p)
	c := h.fs.(vfs.Chowner)
	if err := c.Chown(t.Context(), p, "", ""); err != nil {
		t.Errorf("chown to unchanged: %v", err)
	}
	if before.Owner != "" || before.Group != "" {
		if err := c.Chown(t.Context(), p, before.Owner, before.Group); err != nil {
			t.Errorf("chown to current owner: %v", err)
		}
	}
	after := h.stat(p)
	if after.Owner != before.Owner || after.Group != before.Group {
		t.Errorf("owner changed from %s:%s to %s:%s", before.Owner, before.Group, after.Owner, after.Group)
	}
}

func testChtimeser(t *testing.T, h *harness) {
	p := h.path("f")
	h.write(p, nil)
	mtime := time.Date(2010, 6, 7, 8, 9, 10, 0, time.UTC)
	if err := h.fs.(vfs.Chtimeser).Chtimes(t.Context(), p, mtime); err != nil {
		t.Fatal(err)
	}
	if got := h.stat(p).ModTime; !got.Equal(mtime) {
		t.Errorf("mtime = %v, want %v", got, mtime)
	}
}

func testSymlinks(t *testing.T, h *harness) {
	ctx := t.Context()
	s := h.fs.(vfs.Symlinker)
	target, link := h.path("target"), h.path("link")
	h.write(target, []byte("target data"))
	if err := s.Symlink(ctx, "target", link); err != nil {
		t.Fatal(err)
	}
	e := h.stat(link)
	if e.Type != vfs.TypeSymlink || e.Target != "target" {
		t.Errorf("stat link = %+v", e)
	}
	if got := h.list(h.dir)["link"]; got.Type != vfs.TypeSymlink {
		t.Errorf("listed link = %+v", got)
	}
	if rl, ok := vfs.As[vfs.Readlinker](h.fs); ok {
		got, err := rl.Readlink(ctx, link)
		if err != nil || got != "target" {
			t.Errorf("readlink = %q, %v", got, err)
		}
		_, err = rl.Readlink(ctx, target)
		wantErr(t, "readlink of a file", err, vfs.ErrInvalid)
	}
	followed, err := vfs.StatFollow(ctx, h.fs, link)
	if err != nil {
		t.Fatal(err)
	}
	if followed.Type != vfs.TypeFile || followed.Size != int64(len("target data")) || followed.Path != link {
		t.Errorf("StatFollow = %+v", followed)
	}
	h.wantContent(link, []byte("target data"))
	wantErr(t, "symlink over existing", s.Symlink(ctx, "x", link), vfs.ErrExist)

	// Absolute targets, dangling links, and loops.
	abs := h.path("abs")
	if err := s.Symlink(ctx, target, abs); err != nil {
		t.Fatal(err)
	}
	h.wantContent(abs, []byte("target data"))
	dangling := h.path("dangling")
	if err := s.Symlink(ctx, "nowhere", dangling); err != nil {
		t.Fatal(err)
	}
	if e := h.stat(dangling); e.Type != vfs.TypeSymlink {
		t.Errorf("stat dangling = %+v", e)
	}
	_, err = vfs.StatFollow(ctx, h.fs, dangling)
	wantErr(t, "follow dangling link", err, vfs.ErrNotExist)
	if err := s.Symlink(ctx, "loop2", h.path("loop1")); err != nil {
		t.Fatal(err)
	}
	if err := s.Symlink(ctx, "loop1", h.path("loop2")); err != nil {
		t.Fatal(err)
	}
	_, err = vfs.StatFollow(ctx, h.fs, h.path("loop1"))
	wantErr(t, "follow link loop", err, vfs.ErrLinkLoop)

	// Attribute changes follow the link.
	if c, ok := vfs.As[vfs.Chtimeser](h.fs); ok {
		mtime := time.Date(2011, 1, 2, 3, 4, 5, 0, time.UTC)
		if err := c.Chtimes(ctx, abs, mtime); err != nil {
			t.Fatal(err)
		}
		if got := h.stat(target).ModTime; !got.Equal(mtime) {
			t.Errorf("chtimes through link: target mtime %v, want %v", got, mtime)
		}
	}
	if c, ok := vfs.As[vfs.Chmoder](h.fs); ok {
		if err := c.Chmod(ctx, abs, 0o604); err != nil {
			t.Fatal(err)
		}
		if got := h.stat(target).Mode.Perm(); got != 0o604 {
			t.Errorf("chmod through link: target mode %v, want 0604", got)
		}
	}

	// Create replaces a link instead of writing through it; Remove removes the link.
	h.write(link, []byte("replaced"))
	if e := h.stat(link); e.Type != vfs.TypeFile {
		t.Errorf("after create over link: %+v", e)
	}
	h.wantContent(target, []byte("target data"))
	if err := h.fs.Remove(ctx, abs); err != nil {
		t.Fatal(err)
	}
	h.wantNotExist(abs)
	h.wantContent(target, []byte("target data"))
}

func testHasher(t *testing.T, h *harness) {
	ctx := t.Context()
	hs := h.fs.(vfs.Hasher)
	p := h.path("f")
	data := pattern(150 << 10)
	h.write(p, data)
	if len(hs.HashAlgos()) == 0 {
		t.Error("no hash algorithms")
	}
	for _, algo := range hs.HashAlgos() {
		if !algo.Valid() {
			t.Errorf("unknown algorithm %q", algo)
			continue
		}
		got, err := hs.Hash(ctx, p, algo)
		if err != nil {
			t.Errorf("%s: %v", algo, err)
			continue
		}
		hh, _ := vfs.NewHash(algo)
		hh.Write(data)
		if want := hh.Sum(nil); !bytes.Equal(got, want) {
			t.Errorf("%s = %x, want %x", algo, got, want)
		}
	}
	_, err := hs.Hash(ctx, p, "xxh3")
	wantErr(t, "unknown algorithm", err, vfs.ErrNotSupported)
	_, err = hs.Hash(ctx, h.path("missing"), hs.HashAlgos()[0])
	wantErr(t, "hash missing file", err, vfs.ErrNotExist)
}

func testActioner(t *testing.T, h *harness) {
	a := h.fs.(action.Actioner)
	scheme := h.fs.Info().Scheme
	seen := make(map[string]bool)
	for _, spec := range a.Actions() {
		if err := spec.Check(scheme); err != nil {
			t.Error(err)
		}
		if seen[spec.ID] {
			t.Errorf("duplicate action %s", spec.ID)
		}
		seen[spec.ID] = true
	}
}

func testWatcher(t *testing.T, h *harness) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	w := h.fs.(vfs.Watcher)
	dir := h.path("watched")
	h.mkdir(dir)
	events := make(chan string)
	errs := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for p, err := range w.Watch(ctx, dir) {
			if err != nil {
				errs <- err
				return
			}
			select {
			case events <- p:
			case <-ctx.Done():
				return
			}
		}
	}()
	// Changes made before the watch starts may be missed; keep writing until one is seen.
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for i := 0; ; i++ { // until an event, an error, or the deadline
		select {
		case p := <-events:
			if p != dir {
				t.Errorf("event for %q, want %q", p, dir)
			}
			cancel()
			<-stopped
			return
		case err := <-errs:
			t.Fatal(err)
		case <-tick.C:
			h.write(vfs.Join(dir, "f"+strconv.Itoa(i)), []byte("x"))
		case <-ctx.Done():
			t.Fatal("no change reported")
		}
	}
}
