package local

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/vfstest"
)

// TestFinderTrash runs the conformance suite with the Finder trash. Each trashed item is
// removed from the Trash right away.
func TestFinderTrash(t *testing.T) {
	vfstest.Run(t, vfstest.Options{
		New: func(t *testing.T) (vfs.FS, string) {
			fsys := New(Options{})
			fsys.trash = onTrash{fsys.trash, func(p string) {
				if !strings.Contains(p, "/.Trash") {
					t.Errorf("trashed to %s, not a Trash", p)
					return
				}
				if err := removeTree(p); err != nil {
					t.Errorf("remove %s from the Trash: %v", filepath.Base(p), err)
				}
			}}
			t.Cleanup(func() { fsys.Close() })
			return fsys, tempDir(t)
		},
		NoInvalidUTF8: true,
	})
}

// removeTree removes p by full paths. os.RemoveAll opens the parent directory, which macOS
// privacy protection blocks for ~/.Trash.
func removeTree(p string) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if fi.IsDir() {
		entries, err := os.ReadDir(p)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if err := removeTree(filepath.Join(p, e.Name())); err != nil {
				return err
			}
		}
	}
	return os.Remove(p)
}
