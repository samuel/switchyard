//go:build unix

package local

import (
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"samuelks.com/switchyard/internal/vfs"
)

// onTrash wraps a trasher to see where items land.
type onTrash struct {
	trasher
	fn func(trashedPath string)
}

func (o onTrash) trash(osp string) (string, error) {
	p, err := o.trasher.trash(osp)
	if err == nil {
		o.fn(p)
	}
	return p, err
}

func TestXDGTrash(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	trash := filepath.Join(dir, "trash")
	fsys := New(Options{TrashDir: trash})
	root := filepath.Join(dir, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	var trashed []string
	fsys.trash = onTrash{fsys.trash, func(p string) { trashed = append(trashed, p) }}

	name := "a file %#"
	for i := range 2 {
		if err := os.WriteFile(filepath.Join(root, name), []byte{byte('0' + i)}, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := fsys.Trash(ctx, vfs.LocalPath(filepath.Join(root, name))); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{filepath.Join(trash, "files", name), filepath.Join(trash, "files", name+".2")}
	if strings.Join(trashed, "|") != strings.Join(want, "|") {
		t.Fatalf("trashed %q, want %q", trashed, want)
	}
	for i, p := range want {
		if b, err := os.ReadFile(p); err != nil || string(b) != string(rune('0'+i)) {
			t.Errorf("%s = %q, %v", p, b, err)
		}
		info, err := os.ReadFile(filepath.Join(trash, "info", filepath.Base(p)+".trashinfo"))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(info)), "\n")
		if len(lines) != 3 || lines[0] != "[Trash Info]" || !strings.HasPrefix(lines[2], "DeletionDate=") {
			t.Fatalf("info file:\n%s", info)
		}
		got, err := url.PathUnescape(strings.TrimPrefix(lines[1], "Path="))
		if err != nil || got != filepath.Join(root, name) || strings.Contains(lines[1], " ") {
			t.Errorf("info %s, want escaped %s", lines[1], filepath.Join(root, name))
		}
	}

	// A symlink is trashed itself.
	target := filepath.Join(root, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Trash(ctx, vfs.LocalPath(link)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("trashing a link removed its target: %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(trash, "files", "link")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("trashed link: %v, %v", fi, err)
	}

	// The trash can't be trashed into itself.
	if err := fsys.Trash(ctx, vfs.LocalPath(filepath.Join(trash, "files", name))); err == nil {
		t.Error("trashed an item already in the trash")
	}
	if err := fsys.Trash(ctx, vfs.LocalPath(dir)); err == nil {
		t.Error("trashed the directory holding the trash")
	}

	// A failed move leaves no info file behind.
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o700) }) //nolint:errcheck // TempDir cleanup reports a failure
	if os.Getuid() != 0 {
		if err := fsys.Trash(ctx, vfs.LocalPath(filepath.Join(locked, "f"))); !errors.Is(err, vfs.ErrPermission) {
			t.Errorf("trash from a read-only directory: %v", err)
		}
		if _, err := os.Stat(filepath.Join(trash, "info", "f.trashinfo")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("failed trash left an info file: %v", err)
		}
	}
}
