package vfs_test

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"slices"
	"testing"

	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/vfs"
)

func write(t *testing.T, fsys vfs.FS, p, data string) {
	t.Helper()
	w, err := fsys.Create(t.Context(), p, vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(w, data) //nolint:errcheck // mem writes fail only through injected faults
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, fsys vfs.FS, p string) string {
	t.Helper()
	r, err := fsys.Open(t.Context(), p, vfs.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mkdirs(t *testing.T, fsys vfs.FS, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := fsys.Mkdir(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWalk(t *testing.T) {
	ctx := t.Context()
	fsys := mem.New()
	mkdirs(t, fsys, "/r", "/r/a", "/r/a/deep", "/r/b")
	write(t, fsys, "/r/a/deep/f", "")
	write(t, fsys, "/r/a/g", "")
	write(t, fsys, "/r/b/h", "")
	write(t, fsys, "/r/z", "")
	if err := fsys.Symlink(ctx, "/r/a", "/r/link"); err != nil {
		t.Fatal(err)
	}

	var visited []string
	err := vfs.Walk(ctx, fsys, "/r", func(e vfs.Entry, err error) error {
		if err != nil {
			return err
		}
		visited = append(visited, e.Path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/r", "/r/a", "/r/a/deep", "/r/a/deep/f", "/r/a/g", "/r/b", "/r/b/h", "/r/link", "/r/z"}
	if !slices.Equal(visited, want) {
		t.Errorf("visited %v\nwant    %v", visited, want)
	}

	// SkipDir on a directory skips it; on a file it skips the rest of the directory.
	visited = nil
	err = vfs.Walk(ctx, fsys, "/r", func(e vfs.Entry, _ error) error {
		visited = append(visited, e.Path)
		switch e.Path {
		case "/r/a":
			return fs.SkipDir
		case "/r/b/h":
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"/r", "/r/a", "/r/b", "/r/b/h", "/r/link", "/r/z"}
	if !slices.Equal(visited, want) {
		t.Errorf("with SkipDir visited %v\nwant              %v", visited, want)
	}

	visited = nil
	err = vfs.Walk(ctx, fsys, "/r", func(e vfs.Entry, _ error) error {
		visited = append(visited, e.Path)
		if e.Path == "/r/a/deep" {
			return fs.SkipAll
		}
		return nil
	})
	if err != nil || !slices.Equal(visited, []string{"/r", "/r/a", "/r/a/deep"}) {
		t.Errorf("with SkipAll visited %v, %v", visited, err)
	}

	stop := errors.New("stop")
	if err := vfs.Walk(ctx, fsys, "/r", func(vfs.Entry, error) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("callback error: %v", err)
	}

	var gotErr error
	err = vfs.Walk(ctx, fsys, "/missing", func(_ vfs.Entry, err error) error {
		gotErr = err
		return nil
	})
	if err != nil || !errors.Is(gotErr, vfs.ErrNotExist) {
		t.Errorf("missing root: walk %v, callback %v", err, gotErr)
	}
}

func TestWalkListError(t *testing.T) {
	ctx := t.Context()
	fsys := mem.New()
	mkdirs(t, fsys, "/r", "/r/bad", "/r/good")
	fsys.SetFaults(mem.Faults{Inject: func(op, p string, _ int64) error {
		if op == "list" && p == "/r/bad" {
			return vfs.ErrPermission
		}
		return nil
	}})
	var listErrs []string
	var visited []string
	err := vfs.Walk(ctx, fsys, "/r", func(e vfs.Entry, err error) error {
		if err != nil {
			listErrs = append(listErrs, e.Path)
			return nil
		}
		visited = append(visited, e.Path)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(listErrs, []string{"/r/bad"}) || !slices.Contains(visited, "/r/good") {
		t.Errorf("list errors %v, visited %v", listErrs, visited)
	}
}

// nonAtomic reports AtomicRename false so RenameReplace takes its three-step path.
type nonAtomic struct{ *mem.FS }

func (n nonAtomic) Info() vfs.Info {
	info := n.FS.Info()
	info.Caps.AtomicRename = false
	return info
}

func TestRenameReplaceNonAtomic(t *testing.T) {
	ctx := t.Context()
	m := mem.New()
	fsys := nonAtomic{m}
	write(t, fsys, "/partial", "new")
	write(t, fsys, "/final", "old")
	if err := vfs.RenameReplace(ctx, fsys, "/partial", "/final"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, fsys, "/final"); got != "new" {
		t.Errorf("final = %q", got)
	}
	if n := len(slices.Collect(listNames(t, fsys, "/"))); n != 1 {
		t.Errorf("%d entries left, want 1", n)
	}

	// When moving the source into place fails, the old destination is restored.
	write(t, fsys, "/partial", "newer")
	renames := 0
	m.SetFaults(mem.Faults{Inject: func(op, p string, _ int64) error {
		if op == "rename" {
			renames++
			if renames == 3 && p == "/partial" {
				return vfs.ErrConnection
			}
		}
		return nil
	}})
	if err := vfs.RenameReplace(ctx, fsys, "/partial", "/final"); !errors.Is(err, vfs.ErrConnection) {
		t.Fatalf("got %v, want the injected error", err)
	}
	m.SetFaults(mem.Faults{})
	if got := read(t, fsys, "/final"); got != "new" {
		t.Errorf("final after failed replace = %q, want the old content", got)
	}
	if got := read(t, fsys, "/partial"); got != "newer" {
		t.Errorf("partial after failed replace = %q", got)
	}

	mkdirs(t, fsys, "/dir")
	if err := vfs.RenameReplace(ctx, fsys, "/partial", "/dir"); !errors.Is(err, vfs.ErrExist) {
		t.Errorf("replace a directory: %v", err)
	}
}

func listNames(t *testing.T, fsys vfs.FS, p string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for e, err := range fsys.List(t.Context(), p) {
			if err != nil {
				t.Fatal(err)
			}
			if !yield(e.Name) {
				return
			}
		}
	}
}

func TestCopyFileStreams(t *testing.T) {
	ctx := t.Context()
	src, dst := mem.New(), mem.New() // separate stores: no server-side copy
	if dst.CanCopyFrom(src) {
		t.Fatal("separate stores should not copy server-side")
	}
	data := string(bytes.Repeat([]byte("0123456789"), 50000))
	write(t, src, "/f", data)
	if err := vfs.CopyFile(ctx, dst, "/g", src, "/f"); err != nil {
		t.Fatal(err)
	}
	if got := read(t, dst, "/g"); got != data {
		t.Errorf("copied %d bytes, want %d", len(got), len(data))
	}

	// A failed read aborts the destination writer.
	src.SetFaults(mem.Faults{Inject: func(op, _ string, off int64) error {
		if op == "read" && off > 0 {
			return vfs.ErrConnection
		}
		return nil
	}})
	if err := vfs.CopyFile(ctx, dst, "/h", src, "/f"); !errors.Is(err, vfs.ErrConnection) {
		t.Errorf("got %v", err)
	}
	if _, err := dst.Stat(ctx, "/h"); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("partial copy committed: %v", err)
	}
}

// noHasher hides mem's Hasher.
type noHasher struct{ vfs.FS }

func TestHashFallback(t *testing.T) {
	m := mem.New()
	write(t, m, "/f", "data")
	want := sha256.Sum256([]byte("data"))
	for name, fsys := range map[string]vfs.FS{"hasher": m, "fallback": noHasher{m}} {
		got, err := vfs.Hash(t.Context(), fsys, "/f", vfs.HashSHA256)
		if err != nil || !bytes.Equal(got, want[:]) {
			t.Errorf("%s: %x, %v", name, got, err)
		}
	}
	if _, err := vfs.Hash(t.Context(), noHasher{m}, "/f", "xxh3"); !errors.Is(err, vfs.ErrNotSupported) {
		t.Errorf("unknown algorithm: %v", err)
	}
}

func TestLoopDetector(t *testing.T) {
	var d vfs.LoopDetector
	if !d.Visit(vfs.Entry{ID: "1"}, "/a") || d.Visit(vfs.Entry{ID: "1"}, "/b") {
		t.Error("same ID at two paths not detected")
	}
	if !d.Visit(vfs.Entry{}, "/c") || d.Visit(vfs.Entry{}, "/c") {
		t.Error("same path without ID not detected")
	}
	if !d.Visit(vfs.Entry{}, "/d") {
		t.Error("new path reported as seen")
	}
}
