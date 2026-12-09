package local

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/vfs"
)

// TestCopyClones checks that CopyFrom clones; temporary directories are on APFS, and only a
// clone keeps the source's mtime.
func TestCopyClones(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	if err := os.WriteFile(src, []byte("data"), 0o640); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(src, time.Time{}, old); err != nil {
		t.Fatal(err)
	}
	fsys := New(Options{})
	if err := fsys.CopyFrom(t.Context(), fsys, vfs.LocalPath(src), vfs.LocalPath(dst)); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(old) {
		t.Errorf("copy didn't clone: mtime %v, want %v", fi.ModTime(), old)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v", fi.Mode().Perm())
	}
}
