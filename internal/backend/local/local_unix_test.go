//go:build unix

package local

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/vfs"
)

func TestEntryDetails(t *testing.T) {
	ctx := t.Context()
	fsys := New(Options{})
	dir := tempDir(t)
	p := vfs.Join(dir, "f")
	if err := os.WriteFile(osPath(p), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(osPath(p), osPath(vfs.Join(dir, "hardlink"))); err != nil {
		t.Fatal(err)
	}
	e, err := fsys.Stat(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.ID, ":") {
		t.Errorf("ID = %q, want dev:ino", e.ID)
	}
	if e.Meta[vfs.MetaLinkCount] != "2" {
		t.Errorf("link count = %q, want 2", e.Meta[vfs.MetaLinkCount])
	}
	if e.Owner == "" || e.Group == "" {
		t.Errorf("owner %q, group %q", e.Owner, e.Group)
	}
	h, err := fsys.Stat(ctx, vfs.Join(dir, "hardlink"))
	if err != nil {
		t.Fatal(err)
	}
	if h.ID != e.ID {
		t.Errorf("hard links have different IDs: %q, %q", e.ID, h.ID)
	}
}

func TestOpenFIFO(t *testing.T) {
	dir := tempDir(t)
	p := vfs.Join(dir, "fifo")
	if err := syscall.Mkfifo(osPath(p), 0o600); err != nil {
		t.Skip(err)
	}
	fsys := New(Options{})
	done := make(chan error, 1)
	go func() {
		_, err := fsys.Open(t.Context(), p, vfs.OpenOptions{})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, vfs.ErrNotSupported) {
			t.Errorf("open FIFO: %v, want ErrNotSupported", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("open FIFO blocked")
	}
	e, err := fsys.Stat(t.Context(), p)
	if err != nil || e.Type != vfs.TypeOther {
		t.Errorf("stat FIFO = %+v, %v", e, err)
	}
	for _, err := range fsys.List(t.Context(), p) {
		if !errors.Is(err, vfs.ErrNotDir) {
			t.Errorf("list FIFO: %v", err)
		}
	}
}

func TestMapErr(t *testing.T) {
	tests := []struct {
		errno syscall.Errno
		want  error
	}{
		{syscall.ENOENT, vfs.ErrNotExist},
		{syscall.EEXIST, vfs.ErrExist},
		{syscall.EACCES, vfs.ErrPermission},
		{syscall.ENOTEMPTY, vfs.ErrNotEmpty},
		{syscall.ENOTDIR, vfs.ErrNotDir},
		{syscall.EISDIR, vfs.ErrIsDir},
		{syscall.ELOOP, vfs.ErrLinkLoop},
		{syscall.ENOSPC, vfs.ErrQuota},
		{syscall.EXDEV, vfs.ErrNotSupported},
		{syscall.EROFS, vfs.ErrPermission},
		{syscall.EILSEQ, vfs.ErrInvalid},
	}
	for _, tt := range tests {
		err := mapErr(&os.PathError{Op: "op", Path: "/p", Err: tt.errno})
		if !errors.Is(err, tt.want) {
			t.Errorf("%v: %v does not match %v", tt.errno, err, tt.want)
		}
		if !errors.Is(err, tt.errno) {
			t.Errorf("%v: mapped error lost the errno", tt.errno)
		}
	}
}
