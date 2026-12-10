package mem

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
	"samuelks.com/switchyard/internal/vfs/vfstest"
)

func newTestFS(t *testing.T) (vfs.FS, string) {
	t.Helper()
	fsys := New()
	t.Cleanup(func() { fsys.Close() })
	if err := fsys.Mkdir(t.Context(), "/test"); err != nil {
		t.Fatal(err)
	}
	return fsys, "/test"
}

func TestConformance(t *testing.T) {
	vfstest.Run(t, vfstest.Options{New: newTestFS})
}

// coreOnly hides every optional capability, so the suite exercises the fallbacks.
type coreOnly struct{ vfs.FS }

func TestConformanceCoreOnly(t *testing.T) {
	vfstest.Run(t, vfstest.Options{New: func(t *testing.T) (vfs.FS, string) {
		fsys, dir := newTestFS(t)
		return coreOnly{fsys}, dir
	}})
}

func TestFaultInjection(t *testing.T) {
	ctx := t.Context()
	fsys := New()
	w, err := fsys.Create(ctx, "/f", vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	w.Write(bytes.Repeat([]byte("x"), 100)) //nolint:errcheck // checked by the read below
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// A connection drop after 40 bytes of reading.
	fsys.SetFaults(Faults{Inject: func(op, _ string, off int64) error {
		if op == "read" && off >= 40 {
			return vfs.ErrConnection
		}
		return nil
	}})
	r, err := fsys.Open(ctx, "/f", vfs.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 40)
	if _, err := io.ReadFull(r, buf); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(buf); !vfs.IsRetryable(err) {
		t.Errorf("read past 40 bytes: %v, want ErrConnection", err)
	}
	r.Close()

	// A failed write leaves nothing behind.
	fsys.SetFaults(Faults{Inject: func(op, _ string, off int64) error {
		if op == "write" && off > 0 {
			return vfs.ErrConnection
		}
		return nil
	}})
	w, err = fsys.Create(ctx, "/g", vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("b")); !errors.Is(err, vfs.ErrConnection) {
		t.Errorf("second write: %v", err)
	}
	w.Abort() //nolint:errcheck // mem Abort never fails
	if _, err := fsys.Stat(ctx, "/g"); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("stat after failed write: %v", err)
	}

	// Latency is interrupted by cancellation.
	fsys.SetFaults(Faults{Latency: time.Hour})
	cctx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if _, err := fsys.Stat(cctx, "/f"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("stat with latency: %v", err)
	}

	fsys.SetFaults(Faults{})
	if _, err := fsys.Stat(ctx, "/f"); err != nil {
		t.Errorf("stat after clearing faults: %v", err)
	}
}

func TestSharedStore(t *testing.T) {
	ctx := t.Context()
	f := NewFactory()
	a, err := f(ctx, registry.SiteConfig{Scheme: "mem", Host: "one"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := f(ctx, registry.SiteConfig{Scheme: "mem", Host: "one"}, nil)
	other, _ := f(ctx, registry.SiteConfig{Scheme: "mem", Host: "two"}, nil)
	if err := a.Mkdir(ctx, "/shared"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Stat(ctx, "/shared"); err != nil {
		t.Errorf("second instance on the same host: %v", err)
	}
	if _, err := other.Stat(ctx, "/shared"); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("instance on another host: %v", err)
	}
	if !a.(*FS).CanCopyFrom(b) || a.(*FS).CanCopyFrom(other) {
		t.Error("CanCopyFrom does not follow the store")
	}
	a.Close()
	if _, err := b.Stat(ctx, "/shared"); err != nil {
		t.Errorf("closing one instance affected another: %v", err)
	}
}

func TestActions(t *testing.T) {
	ctx := t.Context()
	fsys := New()
	if err := fsys.Mkdir(ctx, "/d"); err != nil {
		t.Fatal(err)
	}

	var reports []action.Progress
	res, err := fsys.RunAction(ctx, action.Request{
		ID: ActionFill, Dir: "/d", Params: map[string]string{"name": "f", "size": "150000", "pattern": "seq"},
	}, func(p action.Progress) { reports = append(reports, p) })
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Refresh, []string{"/d"}) {
		t.Errorf("refresh = %v", res.Refresh)
	}
	if len(reports) < 2 || reports[len(reports)-1].Done != 150000 {
		t.Errorf("progress reports = %+v", reports)
	}
	e, err := fsys.Stat(ctx, "/d/f")
	if err != nil || e.Size != 150000 {
		t.Fatalf("filled file: %+v, %v", e, err)
	}

	if _, err := fsys.RunAction(ctx, action.Request{ID: ActionFill, Dir: "/d", Params: map[string]string{"name": "f"}}, nil); !errors.Is(err, vfs.ErrExist) {
		t.Errorf("fill over existing: %v", err)
	}
	if _, err := fsys.RunAction(ctx, action.Request{ID: ActionFill, Dir: "/d"}, nil); err == nil {
		t.Error("fill without the required name succeeded")
	}
	if _, err := fsys.RunAction(ctx, action.Request{ID: "mem.nope", Dir: "/"}, nil); !errors.Is(err, vfs.ErrNotSupported) {
		t.Errorf("unknown action: %v", err)
	}

	old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := fsys.Chtimes(ctx, "/d/f", old); err != nil {
		t.Fatal(err)
	}
	if _, err := fsys.RunAction(ctx, action.Request{ID: ActionTouch, Dir: "/d", Paths: []string{"/d/f"}}, nil); err != nil {
		t.Fatal(err)
	}
	if e, _ := fsys.Stat(ctx, "/d/f"); !e.ModTime.After(old) {
		t.Errorf("touch did not update mtime: %v", e.ModTime)
	}
	dir, _ := fsys.Stat(ctx, "/d")
	if fsys.Applies(ActionTouch, []vfs.Entry{dir}) || !fsys.Applies(ActionTouch, []vfs.Entry{e}) {
		t.Error("Applies(touch) does not distinguish files from directories")
	}
}

func TestTrashRestore(t *testing.T) {
	ctx := t.Context()
	fsys := New()
	if err := fsys.Mkdir(ctx, "/d"); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Trash(ctx, "/d"); err != nil {
		t.Fatal(err)
	}
	if got := fsys.Store().Trashed(); !slices.Equal(got, []string{"/d"}) {
		t.Errorf("Trashed = %v", got)
	}
	res, err := fsys.RunAction(ctx, action.Request{ID: ActionRestoreTrash, Dir: "/"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fsys.Stat(ctx, "/d"); err != nil {
		t.Errorf("restored item: %v (%s)", err, res.Message)
	}
	if got := fsys.Store().Trashed(); len(got) != 0 {
		t.Errorf("trash not empty after restore: %v", got)
	}
}

func TestUsage(t *testing.T) {
	s := NewStore()
	fsys := s.NewFS()
	u, err := fsys.Usage(t.Context(), "/")
	if err != nil || u.Total != -1 {
		t.Fatalf("without a capacity: %+v, %v", u, err)
	}
	s.SetCapacity(100)
	w, err := fsys.Create(t.Context(), "/f", vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(make([]byte, 30)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if u, err := fsys.Usage(t.Context(), "/f"); err != nil || u != (vfs.Usage{Total: 100, Free: 70, Avail: 70}) {
		t.Errorf("with a capacity: %+v, %v", u, err)
	}
}
