package local

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/vfstest"
)

// tempDir returns a test directory as a backend path.
func tempDir(t *testing.T) string {
	t.Helper()
	return vfs.LocalPath(t.TempDir())
}

func TestConformance(t *testing.T) {
	vfstest.Run(t, vfstest.Options{
		New: func(t *testing.T) (vfs.FS, string) {
			dir := t.TempDir()
			fsys := New(Options{TrashDir: filepath.Join(dir, "trash")})
			t.Cleanup(func() { fsys.Close() })
			root := filepath.Join(dir, "root")
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			return fsys, vfs.LocalPath(root)
		},
		NoInvalidUTF8: runtime.GOOS == "darwin", // APFS rejects such names
	})
}

func TestInfo(t *testing.T) {
	info := New(Options{}).Info()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	if info.Scheme != "file" || info.Home != vfs.LocalPath(home) {
		t.Errorf("info = %+v", info)
	}
}

func TestCreateKeepsMode(t *testing.T) {
	ctx := t.Context()
	fsys := New(Options{})
	p := vfs.Join(tempDir(t), "script")
	if err := os.WriteFile(osPath(p), []byte("old"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(osPath(p), 0o750); err != nil {
		t.Fatal(err)
	}
	w, err := fsys.Create(ctx, p, vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	w.Write([]byte("new")) //nolint:errcheck // checked through the file contents
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(osPath(p))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o750 {
		t.Errorf("mode after replace = %v, want 0750", fi.Mode().Perm())
	}
	if b, _ := os.ReadFile(osPath(p)); string(b) != "new" {
		t.Errorf("content = %q", b)
	}
}

func TestTempFileHidden(t *testing.T) {
	ctx := t.Context()
	fsys := New(Options{})
	dir := tempDir(t)
	w, err := fsys.Create(ctx, vfs.Join(dir, "f"), vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Abort() //nolint:errcheck // cleanup
	entries, err := os.ReadDir(osPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), ".switchyard-") {
		t.Errorf("while writing, directory holds %v", entries)
	}
	if _, err := os.Stat(filepath.Join(osPath(dir), "f")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("final name exists before Close: %v", err)
	}
}

func TestRenameNoReplace(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, []byte(filepath.Base(p)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := renameNoReplace(a, b); !errors.Is(err, os.ErrExist) {
		t.Errorf("rename onto existing: %v", err)
	}
	if got, _ := os.ReadFile(b); string(got) != "b" {
		t.Errorf("destination changed to %q", got)
	}
	if err := renameNoReplace(a, filepath.Join(dir, "c")); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveAllRefusesRoot(t *testing.T) {
	if err := New(Options{}).RemoveAll(t.Context(), "/"); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("RemoveAll(/) = %v", err)
	}
}
