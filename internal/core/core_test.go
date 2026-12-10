package core

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// env is a session over an in-process engine with mem sites "a" and "b", and "plain", a
// mem site that can't read from an offset or trash.
type env struct {
	t      *testing.T
	s      *Session
	stores map[string]*mem.Store
	events chan Event
	slow   atomic.Int64 // delay of each listing on site "cached", in nanoseconds
}

// cachedFS is a mem backend whose listings the engine caches, as for SFTP.
type cachedFS struct{ *mem.FS }

func (c cachedFS) Info() vfs.Info {
	i := c.FS.Info()
	i.Caps.ListCache = vfs.ListCacheDefault
	return i
}

func (c cachedFS) Supports(name string) bool { return name != "Watcher" }

// plainFS hides a mem backend's optional capabilities and offset reads.
type plainFS struct{ vfs.FS }

func (p plainFS) Info() vfs.Info {
	i := p.FS.Info()
	i.Caps.OpenOffset = false
	return i
}

func newEnv(t *testing.T, opts Options) *env {
	t.Helper()
	e := &env{t: t, stores: map[string]*mem.Store{"a": mem.NewStore(), "b": mem.NewStore(), "plain": mem.NewStore(), "cached": mem.NewStore()}}
	reg := registry.New()
	reg.Register("mem", func(_ context.Context, cfg registry.SiteConfig, _ registry.Prompter) (vfs.FS, error) {
		switch cfg.Name {
		case "plain":
			return plainFS{e.stores[cfg.Name].NewFS()}, nil
		case "cached":
			fsys := e.stores[cfg.Name].NewFS()
			fsys.SetFaults(mem.Faults{Inject: func(op, _ string, _ int64) error {
				if op == "list" {
					time.Sleep(time.Duration(e.slow.Load()))
				}
				return nil
			}})
			return cachedFS{fsys}, nil
		}
		return e.stores[cfg.Name].NewFS(), nil
	})
	sites := map[string]registry.SiteConfig{}
	for name := range e.stores {
		sites[name] = registry.SiteConfig{Name: name, Scheme: "mem"}
	}
	eng := engine.New(engine.Options{Registry: reg, Resolve: engine.Sites(sites),
		Transfer: transfer.Options{RetryDelay: time.Millisecond, ProgressInterval: 10 * time.Millisecond,
			Logger: slog.New(slog.DiscardHandler)}})
	opts.Engine = eng
	opts.Logger = slog.New(slog.DiscardHandler)
	if opts.Start == nil {
		opts.Start = []vfs.Location{{Site: "a", Path: "/"}, {Site: "b", Path: "/"}}
	}
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	e.s = s
	e.events = make(chan Event, 1000)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() {
		for ev, err := range s.Subscribe(ctx) {
			if err != nil {
				return
			}
			e.events <- ev
		}
	})
	t.Cleanup(func() {
		cancel()
		wg.Wait()
		s.Close()
		eng.Close()
	})
	return e
}

func (e *env) files(site string, specs ...string) {
	e.t.Helper()
	ctx := e.t.Context()
	fsys := e.stores[site].NewFS()
	for _, spec := range specs {
		name, data, isFile := strings.Cut(spec, "=")
		p := "/" + strings.TrimSuffix(name, "/")
		if err := mkdirAll(ctx, fsys, vfs.Dir(p)); err != nil {
			e.t.Fatal(err)
		}
		if !isFile {
			if err := mkdirAll(ctx, fsys, p); err != nil {
				e.t.Fatal(err)
			}
			continue
		}
		w, err := fsys.Create(ctx, p, vfs.CreateOptions{})
		if err != nil {
			e.t.Fatal(err)
		}
		if _, err := io.WriteString(w, data); err != nil {
			e.t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			e.t.Fatal(err)
		}
	}
}

func mkdirAll(ctx context.Context, fsys vfs.FS, p string) error {
	if p == "/" {
		return nil
	}
	if err := mkdirAll(ctx, fsys, vfs.Dir(p)); err != nil {
		return err
	}
	if err := fsys.Mkdir(ctx, p); err != nil && !errors.Is(err, vfs.ErrExist) {
		return err
	}
	return nil
}

func (e *env) read(site, p string) string {
	e.t.Helper()
	r, err := e.stores[site].NewFS().Open(e.t.Context(), p, vfs.OpenOptions{})
	if err != nil {
		return "<" + err.Error() + ">"
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

func (e *env) nav(id int, site, p string) {
	e.t.Helper()
	if err := e.s.Navigate(e.t.Context(), id, vfs.Location{Site: site, Path: p}); err != nil {
		e.t.Fatal(err)
	}
}

// names lists panel id's rows, marking the cursor with ">" and selections with "*".
func (e *env) names(id int) string {
	st := e.s.Panel(id)
	var out []string
	for i, it := range st.Items {
		n := it.Name
		if it.IsDir() && !it.Parent {
			n += "/"
		}
		if it.Selected {
			n = "*" + n
		}
		if i == st.Cursor {
			n = ">" + n
		}
		out = append(out, n)
	}
	return strings.Join(out, " ")
}

func (e *env) want(id int, want string) {
	e.t.Helper()
	if got := e.names(id); got != want {
		e.t.Errorf("panel %d = %q, want %q", id, got, want)
	}
}

// waitFor waits for an event matching cond.
func (e *env) waitFor(what string, cond func(Event) bool) Event {
	e.t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case ev := <-e.events:
			if cond(ev) {
				return ev
			}
		case <-timeout:
			e.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// waitJob waits for job id to finish or stop. Earlier waits may have consumed its
// events, so it asks the engine too.
func (e *env) waitJob(id engine.JobID) engine.JobState {
	e.t.Helper()
	stopped := func(st engine.JobState) bool { return st.State.Done() || st.Resumable }
	timeout := time.After(10 * time.Second)
	for {
		jobs, err := e.s.Jobs(e.t.Context())
		if err != nil {
			e.t.Fatal(err)
		}
		for _, st := range jobs {
			if st.ID == id && stopped(st) {
				return st
			}
		}
		select {
		case ev := <-e.events:
			if ev.Kind == EventJob && ev.Job.ID == id && stopped(*ev.Job) {
				return *ev.Job
			}
		case <-time.After(20 * time.Millisecond):
		case <-timeout:
			e.t.Fatalf("timed out waiting for job %s", id)
		}
	}
}

// waitPanel waits until panel id shows want, ignoring the cursor: refreshes that land
// mid-job may leave it on any entry.
func (e *env) waitPanel(id int, want string) {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	want = strings.ReplaceAll(want, ">", "")
	for strings.ReplaceAll(e.names(id), ">", "") != want {
		if time.Now().After(deadline) {
			e.t.Fatalf("panel %d = %q, want %q", id, e.names(id), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestBrowse(t *testing.T) {
	e := newEnv(t, Options{})
	e.files("a", "file10=x", "file2=yy", "Beta=z", ".hidden=h", "dir/", "Zdir/sub/inner=i")
	e.nav(0, "a", "/")
	// Refreshes as the files appeared may have moved the cursor.
	e.s.SetCursor(0, 0)
	e.want(0, ">dir/ Zdir/ Beta file2 file10")

	e.s.SetShowHidden(0, true)
	e.want(0, ">dir/ Zdir/ .hidden Beta file2 file10")
	e.s.SetShowHidden(0, false)

	e.s.SetSort(0, Sort{Key: SortSize, Reverse: true})
	e.want(0, "Zdir/ >dir/ file2 file10 Beta")
	e.s.SetSort(0, Sort{})

	e.s.SetFilter(0, "FILE")
	e.want(0, ">file2 file10")
	e.s.SetFilter(0, "*1?")
	e.want(0, ">file10")
	e.s.SetFilter(0, "")

	e.s.CursorTo(0, "Zdir")
	if _, err := e.s.Open(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	e.want(0, ">.. sub/")
	e.s.MoveCursor(0, 1)
	if _, err := e.s.Open(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	e.want(0, ">.. inner")
	if err := e.s.Parent(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	e.want(0, ".. >sub/")
	if err := e.s.Back(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	e.want(0, ">.. inner")
	if err := e.s.Back(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	if st := e.s.Panel(0); st.Location.Path != "/Zdir" || !st.CanForward {
		t.Errorf("after two backs: %+v", st.Location)
	}
	if err := e.s.Forward(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	if loc := e.s.Panel(0).Location; loc.Path != "/Zdir/sub" {
		t.Errorf("forward went to %s", loc.Path)
	}

	// Opening a file returns it for viewing.
	e.s.CursorTo(0, "inner")
	res, err := e.s.Open(t.Context(), 0)
	if err != nil || res.View == nil || res.View.Path != "/Zdir/sub/inner" {
		t.Errorf("open file: %+v, %v", res, err)
	}

	// A failed navigation keeps the location.
	if err := e.s.Navigate(t.Context(), 0, vfs.Location{Site: "a", Path: "/nope"}); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("navigate to a missing directory: %v", err)
	}
	if loc := e.s.Panel(0).Location; loc.Path != "/Zdir/sub" {
		t.Errorf("location after a failed navigation: %s", loc.Path)
	}
	if err := e.s.Navigate(t.Context(), 0, vfs.Location{Site: "a", Path: "/file2"}); !errors.Is(err, vfs.ErrNotDir) {
		t.Errorf("navigate to a file: %v", err)
	}
}

func TestNaturalCompare(t *testing.T) {
	got := []string{"a10", "a2", "a02b", "a", "b1", "a1"}
	slices.SortFunc(got, naturalCompare)
	if want := []string{"a", "a1", "a2", "a02b", "a10", "b1"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestSelection(t *testing.T) {
	e := newEnv(t, Options{})
	e.files("a", "a.txt=1", "b.TXT=22", "c.log=333", "d/")
	e.nav(0, "a", "/")
	e.s.ToggleSelect(0) // d/
	e.want(0, "*d/ >a.txt b.TXT c.log")
	if n, err := e.s.SelectPattern(0, "*.txt", true); err != nil || n != 2 {
		t.Errorf("select pattern: %d, %v", n, err)
	}
	e.want(0, "*d/ >*a.txt *b.TXT c.log")
	st := e.s.Panel(0)
	if st.Selected != 3 || st.SelectedSize != 3 {
		t.Errorf("selected %d, %d bytes", st.Selected, st.SelectedSize)
	}
	if _, err := e.s.SelectPattern(0, "*.txt", false); err != nil {
		t.Fatal(err)
	}
	e.s.InvertSelection(0)
	e.want(0, "d/ >*a.txt *b.TXT *c.log")
	var names []string
	for _, t := range e.s.Targets(0) {
		names = append(names, t.Name)
	}
	if !slices.Equal(names, []string{"a.txt", "b.TXT", "c.log"}) {
		t.Errorf("targets = %v", names)
	}
	e.s.ClearSelection(0)
	if got := e.s.Targets(0); len(got) != 1 || got[0].Name != "a.txt" {
		t.Errorf("targets without a selection = %v", got)
	}
	if _, err := e.s.SelectPattern(0, "[", true); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("bad pattern: %v", err)
	}
	// The selection survives a refresh but not a change of directory.
	e.s.ToggleSelect(0)
	if err := e.s.Refresh(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	if e.s.Panel(0).Selected != 1 {
		t.Error("refresh dropped the selection")
	}
	e.nav(0, "a", "/d")
	e.nav(0, "a", "/")
	if e.s.Panel(0).Selected != 0 {
		t.Error("selection kept across directories")
	}
}

func TestCopyRefreshesDestination(t *testing.T) {
	e := newEnv(t, Options{})
	e.files("a", "src/f=data", "src/g=more")
	e.nav(0, "a", "/src")
	e.nav(1, "b", "/")
	e.want(1, "")
	if _, err := e.s.SelectPattern(0, "*", true); err != nil {
		t.Fatal(err)
	}
	id, err := e.s.Copy(t.Context(), 0, e.s.Panel(1).Location, TransferOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if st := e.waitJob(id); st.State != transfer.StateCompleted {
		t.Fatalf("copy %s: %v", st.State, st.Err)
	}
	e.waitPanel(1, ">f g")
	if got := e.read("b", "/g"); got != "more" {
		t.Errorf("copied %q", got)
	}

	// Move empties the source panel.
	e.s.ClearSelection(0)
	if _, err := e.s.SelectPattern(0, "*", true); err != nil {
		t.Fatal(err)
	}
	e.nav(1, "b", "/")
	if err := e.s.Mkdir(t.Context(), 1, "moved"); err != nil {
		t.Fatal(err)
	}
	id, err = e.s.Move(t.Context(), 0, vfs.Location{Site: "b", Path: "/moved"}, TransferOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if st := e.waitJob(id); st.State != transfer.StateCompleted {
		t.Fatalf("move %s: %v", st.State, st.Err)
	}
	e.waitPanel(0, ">..")
}

func TestPrompt(t *testing.T) {
	e := newEnv(t, Options{})
	e.files("a", "f=new")
	e.files("b", "f=old")
	e.nav(0, "a", "/")
	id, err := e.s.Copy(t.Context(), 0, vfs.Location{Site: "b", Path: "/"}, TransferOptions{Conflict: transfer.ConflictAsk})
	if err != nil {
		t.Fatal(err)
	}
	ev := e.waitFor("prompt", func(ev Event) bool { return ev.Kind == EventPrompt })
	if ev.Prompt.Job != id {
		t.Errorf("prompt for job %q, want %q", ev.Prompt.Job, id)
	}
	if err := e.s.AnswerPrompt(t.Context(), ev.Prompt.ID, engine.PromptAnswer{Choice: transfer.ConflictOverwrite.String()}); err != nil {
		t.Fatal(err)
	}
	e.waitFor("prompt closed", func(ev Event) bool { return ev.Kind == EventPromptClosed })
	if st := e.waitJob(id); st.State != transfer.StateCompleted {
		t.Fatalf("copy %s: %v", st.State, st.Err)
	}
	if got := e.read("b", "/f"); got != "new" {
		t.Errorf("destination holds %q", got)
	}
}

func TestDelete(t *testing.T) {
	e := newEnv(t, Options{TrashFallback: transfer.FallbackFail})
	e.files("a", "keep=1", "trash=2", "gone=3")
	e.files("plain", "f=1")
	e.nav(0, "a", "/")
	if info := e.s.DeleteInfo(t.Context(), 0, false); !info.Trash || info.Label == "" {
		t.Errorf("delete info = %+v", info)
	}
	if info := e.s.DeleteInfo(t.Context(), 0, true); info.Trash || info.Label != "Delete permanently" {
		t.Errorf("permanent delete info = %+v", info)
	}
	e.s.CursorTo(0, "trash")
	id, err := e.s.Delete(t.Context(), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if st := e.waitJob(id); st.State != transfer.StateCompleted {
		t.Fatalf("trash %s: %v", st.State, st.Err)
	}
	if got := e.stores["a"].Trashed(); !slices.Equal(got, []string{"/trash"}) {
		t.Errorf("trashed %v", got)
	}
	e.waitPanel(0, ">gone keep")
	id, err = e.s.Delete(t.Context(), 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if st := e.waitJob(id); st.State != transfer.StateCompleted {
		t.Fatalf("delete %s: %v", st.State, st.Err)
	}
	e.waitPanel(0, ">keep")
	if len(e.stores["a"].Trashed()) != 1 {
		t.Error("permanent delete went to the trash")
	}

	e.nav(1, "plain", "/")
	if info := e.s.DeleteInfo(t.Context(), 1, false); info.Trash {
		t.Errorf("delete info without a trash = %+v", info)
	}
}

func TestMkdirRename(t *testing.T) {
	e := newEnv(t, Options{})
	e.files("a", "f=1")
	e.nav(0, "a", "/")
	if err := e.s.Mkdir(t.Context(), 0, "new"); err != nil {
		t.Fatal(err)
	}
	e.want(0, ">new/ f")
	if err := e.s.Mkdir(t.Context(), 0, "new"); !errors.Is(err, vfs.ErrExist) {
		t.Errorf("second mkdir: %v", err)
	}
	for _, bad := range []string{"", ".", "..", "a/b"} {
		if err := e.s.Mkdir(t.Context(), 0, bad); !errors.Is(err, vfs.ErrInvalid) {
			t.Errorf("mkdir %q: %v", bad, err)
		}
	}
	e.s.CursorTo(0, "f")
	if err := e.s.Rename(t.Context(), 0, "a-file"); err != nil {
		t.Fatal(err)
	}
	e.want(0, "new/ >a-file")
}

func TestSync(t *testing.T) {
	e := newEnv(t, Options{})
	e.files("a", "src/same=1", "src/new=2")
	e.files("b", "dst/same=1", "dst/extra=3")
	e.nav(0, "a", "/src")
	dst := vfs.Location{Site: "b", Path: "/dst"}
	id, err := e.s.Sync(t.Context(), 0, dst, SyncOptions{Mirror: true, Permanent: true, DryRun: true, Compare: transfer.CompareSize})
	if err != nil {
		t.Fatal(err)
	}
	st := e.waitJob(id)
	var plan []string
	for _, p := range st.Plan {
		plan = append(plan, p.Op+" "+p.Path)
	}
	slices.Sort(plan)
	if want := []string{"copy /dst/new", "delete /dst/extra"}; !slices.Equal(plan, want) {
		t.Errorf("plan = %v, want %v", plan, want)
	}
	id, err = e.s.Sync(t.Context(), 0, dst, SyncOptions{Mirror: true, Permanent: true, Compare: transfer.CompareSize})
	if err != nil {
		t.Fatal(err)
	}
	if st := e.waitJob(id); st.State != transfer.StateCompleted {
		t.Fatalf("sync %s: %v", st.State, st.Err)
	}
	if got := e.read("b", "/dst/extra"); !strings.Contains(got, "not exist") {
		t.Errorf("extra after mirror: %q", got)
	}
}

func TestView(t *testing.T) {
	e := newEnv(t, Options{CacheDir: t.TempDir()})
	data := strings.Repeat("0123456789", 1000)
	e.files("a", "f="+data)
	e.files("plain", "f="+data)
	for _, site := range []string{"a", "plain"} {
		v, err := e.s.OpenForView(t.Context(), vfs.Location{Site: site, Path: "/f"})
		if err != nil {
			t.Fatal(err)
		}
		if v.Size != int64(len(data)) {
			t.Errorf("%s: size %d", site, v.Size)
		}
		buf := make([]byte, 10)
		for _, off := range []int64{5000, 5010, 3, int64(len(data)) - 4} {
			n, err := v.ReadAt(buf, off)
			want := data[off:min(off+10, int64(len(data)))]
			if string(buf[:n]) != want || (n < 10 && !errors.Is(err, io.EOF)) || (n == 10 && err != nil) {
				t.Errorf("%s: ReadAt(%d) = %q, %v; want %q", site, off, buf[:n], err, want)
			}
		}
		if err := v.Close(); err != nil {
			t.Error(err)
		}
	}
	if _, err := e.s.OpenForView(t.Context(), vfs.Location{Site: "a", Path: "/"}); !errors.Is(err, vfs.ErrIsDir) {
		t.Errorf("view a directory: %v", err)
	}
}

func TestEdit(t *testing.T) {
	cache := t.TempDir()
	e := newEnv(t, Options{CacheDir: cache})
	e.files("a", "f=before")
	e.nav(0, "a", "/")
	ed, err := e.s.BeginEdit(t.Context(), vfs.Location{Site: "a", Path: "/f"})
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(ed.Path); err != nil || string(b) != "before" {
		t.Fatalf("copy holds %q, %v", b, err)
	}
	if changed, err := ed.Finish(t.Context()); err != nil || changed {
		t.Errorf("unchanged: %v, %v", changed, err)
	}
	ed, err = e.s.BeginEdit(t.Context(), vfs.Location{Site: "a", Path: "/f"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ed.Path, []byte("after"), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, err := ed.Finish(t.Context()); err != nil || !changed {
		t.Errorf("changed: %v, %v", changed, err)
	}
	if got := e.read("a", "/f"); got != "after" {
		t.Errorf("uploaded %q", got)
	}
	if left, _ := os.ReadDir(cache); len(left) != 0 {
		t.Errorf("left in the cache: %v", left)
	}
	// Local files are edited in place.
	ed, err = e.s.BeginEdit(t.Context(), vfs.Location{Site: vfs.LocalSite, Path: "/tmp/x"})
	if err != nil || ed.Path != OSPath("/tmp/x") {
		t.Errorf("local edit: %+v, %v", ed, err)
	}
}

func TestBookmarks(t *testing.T) {
	state := t.TempDir()
	e := newEnv(t, Options{StateDir: state})
	e.files("a", "d/")
	e.nav(0, "a", "/d")
	e.nav(0, "a", "/")
	if err := e.s.AddBookmark("docs", vfs.Location{Site: "a", Path: "/d"}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.AddBookmark(" ", vfs.Location{}); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("blank name: %v", err)
	}
	e2 := newEnv(t, Options{StateDir: state})
	if got := e2.s.Bookmarks(); len(got) != 1 || got[0].Name != "docs" || got[0].Location.Path != "/d" {
		t.Errorf("bookmarks after reload = %+v", got)
	}
	if got := e2.s.Recent(); len(got) < 2 || got[0].Path != "/" || got[1].Path != "/d" {
		t.Errorf("recent = %+v", got)
	}
	if err := e2.s.RemoveBookmark("docs"); err != nil {
		t.Fatal(err)
	}
	if err := e2.s.RemoveBookmark("docs"); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("second remove: %v", err)
	}
}

func TestActionsAndUsage(t *testing.T) {
	e := newEnv(t, Options{})
	e.stores["a"].SetCapacity(1 << 20)
	e.files("a", "f=12345")
	e.nav(0, "a", "/")
	deadline := time.Now().Add(5 * time.Second)
	for e.s.Panel(0).Usage == nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if u := e.s.Panel(0).Usage; u == nil || u.Total != 1<<20 || u.Free != 1<<20-5 {
		t.Errorf("usage = %+v", u)
	}
	specs, err := e.s.Actions(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, s := range specs {
		ids = append(ids, s.ID)
	}
	if !slices.Contains(ids, mem.ActionFill) || !slices.Contains(ids, mem.ActionTouch) {
		t.Errorf("actions = %v", ids)
	}
	if _, err := e.s.RunAction(t.Context(), 0, ActionRequest{ID: mem.ActionFill, Params: map[string]string{"name": "made", "size": "3"}}, nil); err != nil {
		t.Fatal(err)
	}
	e.waitPanel(0, ">f made")
}

// Re-entering a directory shows its cached listing at once, then the server's state.
func TestCachedListing(t *testing.T) {
	e := newEnv(t, Options{})
	e.files("cached", "dir/x=", "dir/y=", "other/")
	e.nav(0, "cached", "/dir")
	e.nav(0, "cached", "/other")
	e.files("cached", "dir/z=") // changed on the server, unknown to the engine
	e.slow.Store(int64(500 * time.Millisecond))

	start := time.Now()
	e.nav(0, "cached", "/dir")
	if d := time.Since(start); d > 250*time.Millisecond {
		t.Errorf("re-entering took %v", d)
	}
	e.want(0, ">.. x y")
	if st := e.s.Panel(0); !st.Revalidating || st.Loading {
		t.Errorf("revalidating %v, loading %v", st.Revalidating, st.Loading)
	}
	e.waitPanel(0, ".. x y z")
	if st := e.s.Panel(0); st.Revalidating {
		t.Error("still revalidating")
	}

	// Focus revalidates only listings older than its threshold.
	e.slow.Store(0)
	e.files("cached", "dir/w=")
	if err := e.s.Revalidate(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	if st := e.s.Panel(0); st.Revalidating {
		t.Error("a fresh listing is revalidating on focus")
	}
	e.want(0, ">.. x y z")
	// An explicit refresh lists again.
	if err := e.s.Refresh(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	e.want(0, ">.. w x y z")
}
