package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"samuelks.com/switchyard/internal/backend/local"
	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// maxConns reports a connection limit.
type maxConns struct {
	*mem.FS
	limit int
}

func (m maxConns) Info() vfs.Info {
	info := m.FS.Info()
	info.Caps.MaxConns = m.limit
	return info
}

func TestPoolLimits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		perSite  int
		maxConns int
		want     int
	}{
		{"per site", 2, 0, 2},
		{"backend limit", 4, 3, 3},
		{"single", 4, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var opens atomic.Int32
			reg := registry.New()
			store := mem.NewStore()
			reg.Register("lim", func(context.Context, registry.SiteConfig, registry.Prompter) (vfs.FS, error) {
				opens.Add(1)
				time.Sleep(5 * time.Millisecond) // let concurrent acquirers pile up
				return maxConns{FS: store.NewFS(), limit: tc.maxConns}, nil
			})
			p := newPool(reg, Sites(nil), registry.NoPrompter{}, tc.perSite)
			defer p.close()

			const users = 8
			var wg sync.WaitGroup
			releases := make(chan func(), users)
			for range users {
				wg.Go(func() {
					_, release, err := p.Acquire(t.Context(), "lim://x")
					if err != nil {
						t.Error(err)
						return
					}
					releases <- release
				})
			}
			wg.Wait()
			close(releases)
			if got := p.conns("lim://x"); got != tc.want {
				t.Errorf("%d instances, want %d", got, tc.want)
			}
			if got := int(opens.Load()); got != tc.want {
				t.Errorf("%d opens, want %d", got, tc.want)
			}
			for release := range releases {
				release()
				release() // idempotent
			}
			// Idle instances are reused.
			if _, release, err := p.Acquire(t.Context(), "lim://x"); err != nil {
				t.Fatal(err)
			} else {
				release()
			}
			if got := int(opens.Load()); got != tc.want {
				t.Errorf("%d opens after reuse, want %d", got, tc.want)
			}
		})
	}
}

func TestPoolErrors(t *testing.T) {
	reg := registry.New()
	reg.Register("bad", func(context.Context, registry.SiteConfig, registry.Prompter) (vfs.FS, error) {
		return nil, vfs.ErrPermission
	})
	p := newPool(reg, Sites(map[string]registry.SiteConfig{}), registry.NoPrompter{}, 2)
	if _, _, err := p.Acquire(t.Context(), "bad://x"); !errors.Is(err, vfs.ErrPermission) {
		t.Errorf("open failure: %v", err)
	}
	if _, _, err := p.Acquire(t.Context(), "nosuchsite"); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("unknown site: %v", err)
	}
	if err := p.close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Acquire(t.Context(), "bad://x"); !errors.Is(err, ErrClosed) {
		t.Errorf("after close: %v", err)
	}
}

// newEngine returns an engine with the mem scheme and a local "file" scheme whose trash
// lives in a temporary directory.
func newEngine(t *testing.T) (*Engine, string) {
	t.Helper()
	trash := filepath.Join(t.TempDir(), "trash")
	reg := registry.New()
	reg.Register("mem", mem.NewFactory())
	reg.Register("file", func(context.Context, registry.SiteConfig, registry.Prompter) (vfs.FS, error) {
		return local.New(local.Options{TrashDir: trash}), nil
	})
	e := New(Options{Registry: reg, Transfer: transfer.Options{RetryDelay: time.Millisecond}})
	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	})
	return e, trash
}

func run(t *testing.T, e *Engine, spec JobSpec) JobState {
	t.Helper()
	id, err := e.Submit(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var states int
	st, err := Wait(ctx, e, id, func(JobState) { states++ })
	if err != nil {
		t.Fatal(err)
	}
	if states == 0 {
		t.Error("Wait reported no states")
	}
	if st.State != transfer.StateCompleted {
		t.Fatalf("job %s: err %q, errors %+v", st.State, st.Err, st.Errors)
	}
	return st
}

func write(t *testing.T, fsys vfs.FS, p, data string) {
	t.Helper()
	w, err := fsys.Create(t.Context(), p, vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// files lists the files below root as "rel=content", sorted.
func files(t *testing.T, fsys vfs.FS, root string) []string {
	t.Helper()
	var out []string
	err := vfs.Walk(t.Context(), fsys, root, func(e vfs.Entry, err error) error {
		if err != nil {
			return err
		}
		if e.Type != vfs.TypeFile {
			return nil
		}
		r, err := fsys.Open(t.Context(), e.Path, vfs.OpenOptions{})
		if err != nil {
			return err
		}
		defer r.Close()
		b, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		out = append(out, e.Path[len(root)+1:]+"="+string(b))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func wantFiles(t *testing.T, fsys vfs.FS, root string, want ...string) {
	t.Helper()
	if got := files(t, fsys, root); !slices.Equal(got, want) {
		t.Errorf("files below %s:\n got %q\nwant %q", root, got, want)
	}
}

func TestMemLocalTransfers(t *testing.T) {
	e, trash := newEngine(t)
	ctx := t.Context()
	m, err := e.FS(ctx, "mem://a")
	if err != nil {
		t.Fatal(err)
	}
	disk, err := e.FS(ctx, "file://")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.ToSlash(t.TempDir())
	if runtime.GOOS == "windows" {
		dir = "/" + dir
	}

	for _, p := range []string{"/src", "/src/sub"} {
		if err := m.Mkdir(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	write(t, m, "/src/a.txt", "alpha")
	write(t, m, "/src/sub/b.txt", "beta")

	// Copy mem to local.
	st := run(t, e, JobSpec{Kind: transfer.KindCopy, Sources: []vfs.Location{{Site: "mem://a", Path: "/src"}}, Dest: vfs.Location{Site: "file://", Path: dir}})
	if st.Progress.Files != 2 || st.Progress.Bytes != 9 {
		t.Errorf("progress %+v", st.Progress)
	}
	wantFiles(t, disk, dir+"/src", "a.txt=alpha", "sub/b.txt=beta")

	// Move local back to a new mem site.
	run(t, e, JobSpec{Kind: transfer.KindMove, Sources: []vfs.Location{{Site: "file://", Path: dir + "/src"}}, Dest: vfs.Location{Site: "mem://b", Path: "/"}, DestName: "moved"})
	if _, err := disk.Stat(ctx, dir+"/src"); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("moved source still there: %v", err)
	}
	mb, err := e.FS(ctx, "mem://b")
	if err != nil {
		t.Fatal(err)
	}
	wantFiles(t, mb, "/moved", "a.txt=alpha", "sub/b.txt=beta")

	// Copy into local again, then delete to the trash and permanently.
	run(t, e, JobSpec{Kind: transfer.KindCopy, Sources: []vfs.Location{{Site: "mem://b", Path: "/moved"}}, Dest: vfs.Location{Site: "file://", Path: dir}})
	wantJobs := 4
	if runtime.GOOS != "windows" { // no trash there
		wantJobs++
		run(t, e, JobSpec{Kind: transfer.KindDelete, Sources: []vfs.Location{{Site: "file://", Path: dir + "/moved/a.txt"}}, DeleteMode: transfer.DeleteTrash, TrashFallback: transfer.FallbackFail})
		b, err := os.ReadFile(filepath.Join(trash, "files", "a.txt"))
		if err != nil || string(b) != "alpha" {
			t.Errorf("trashed file: %q, %v", b, err)
		}
	}
	run(t, e, JobSpec{Kind: transfer.KindDelete, Sources: []vfs.Location{{Site: "file://", Path: dir + "/moved"}}, DeleteMode: transfer.DeletePermanent})
	if _, err := disk.Stat(ctx, dir+"/moved"); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("deleted directory still there: %v", err)
	}

	jobs, err := e.Jobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != wantJobs {
		t.Errorf("%d jobs, want %d", len(jobs), wantJobs)
	}
}

func TestSubmitUnknownSite(t *testing.T) {
	e, _ := newEngine(t)
	_, err := e.Submit(t.Context(), JobSpec{Kind: transfer.KindCopy, Sources: []vfs.Location{{Site: "nosuchsite", Path: "/a"}}, Dest: vfs.Location{Site: "mem://a", Path: "/"}})
	if !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("submit: %v", err)
	}
}

// waitDirEvent subscribes to dir and makes changes with change until an event for it
// arrives; changes made before the subscription starts go unheard.
func waitDirEvent(t *testing.T, e *Engine, dir vfs.Location, change func(i int)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ch := make(chan vfs.Location, 1)
	go func() {
		for ev, err := range e.Subscribe(ctx, EventFilter{Dirs: []vfs.Location{dir}, NoJobs: true}) {
			if err != nil {
				return
			}
			if ev.DirChanged != nil {
				ch <- *ev.DirChanged
				return
			}
		}
	}()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for i := 0; ; i++ {
		select {
		case got := <-ch:
			if got != dir {
				t.Errorf("event for %v, want %v", got, dir)
			}
			return
		case <-tick.C:
			change(i)
		case <-ctx.Done():
			t.Fatal("no directory event")
		}
	}
}

func TestDirChangedWriteThrough(t *testing.T) {
	e, _ := newEngine(t)
	ctx := t.Context()
	root := vfs.Location{Site: "mem://dirs", Path: "/"}
	fsys, err := e.FS(ctx, root.Site)
	if err != nil {
		t.Fatal(err)
	}
	waitDirEvent(t, e, root, func(i int) {
		if err := fsys.Mkdir(ctx, "/sub"+strconv.Itoa(i)); err != nil {
			t.Error(err)
		}
	})
}

func TestDirChangedExternal(t *testing.T) {
	e, _ := newEngine(t)
	dir := t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	// Another program changes the directory.
	waitDirEvent(t, e, vfs.Location{Site: "file://", Path: filepath.ToSlash(dir)}, func(i int) {
		if err := os.WriteFile(filepath.Join(dir, "outside"+strconv.Itoa(i)), []byte("x"), 0o600); err != nil {
			t.Error(err)
		}
	})
}
