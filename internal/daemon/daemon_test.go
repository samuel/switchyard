//go:build unix

package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/rpc/client"
	"samuelks.com/switchyard/internal/rpc/pb"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/transfer/jobdb"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// shortDir returns a new directory with a path short enough for a socket.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sy-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// world holds what outlives one daemon run: the sites' files and the job database.
type world struct {
	t       *testing.T
	socket  string
	stores  map[string]*mem.Store
	latency time.Duration
	dbPath  string
}

func newWorld(t *testing.T) *world {
	return &world{
		t: t, socket: filepath.Join(shortDir(t), SocketName), stores: map[string]*mem.Store{},
		dbPath: filepath.Join(t.TempDir(), "jobs.db"),
	}
}

func (w *world) store(host string) *mem.Store {
	s, ok := w.stores[host]
	if !ok {
		s = mem.NewStore()
		w.stores[host] = s
	}
	return s
}

func (w *world) registry() *registry.Registry {
	reg := registry.New()
	for host := range map[string]bool{"a": true, "b": true} {
		w.store(host)
	}
	reg.Register("mem", func(_ context.Context, cfg registry.SiteConfig, _ registry.Prompter) (vfs.FS, error) {
		fsys := w.store(cfg.Host).NewFS()
		fsys.SetFaults(mem.Faults{Latency: w.latency})
		if cfg.Host == "cached" {
			return cachedFS{fsys}, nil
		}
		return fsys, nil
	})
	return reg
}

// cachedFS is a mem backend whose listings the engine caches, as for SFTP.
type cachedFS struct{ *mem.FS }

func (c cachedFS) Info() vfs.Info {
	info := c.FS.Info()
	info.Caps.ListCache = vfs.ListCacheDefault
	return info
}

func (c cachedFS) Supports(name string) bool { return name != "Watcher" }

type running struct {
	done chan error
	c    *client.Client
}

// start runs a daemon and connects a client to it.
func (w *world) start(opts Options) *running {
	t := w.t
	t.Helper()
	db, err := jobdb.Open(w.dbPath, jobdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	opts.Socket = w.socket
	opts.Engine = engine.Options{Registry: w.registry(), Transfer: transfer.Options{Store: db, RetryDelay: time.Millisecond}}
	ready := make(chan struct{})
	opts.Ready = func() { close(ready) }
	r := &running{done: make(chan error, 1)}
	go func() {
		err := Run(context.Background(), opts)
		db.Close()
		r.done <- err
	}()
	select {
	case <-ready:
	case err := <-r.done:
		t.Fatal(err)
	}
	r.c = w.dial()
	t.Cleanup(func() {
		if c, err := client.Dial(w.socket); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			c.Stop(ctx, pb.StopMode_STOP_MODE_CANCEL) //nolint:errcheck // may have exited already
			cancel()
			c.Close()
		}
		r.c.Close()
		select {
		case err := <-r.done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("daemon didn't exit")
		}
	})
	return r
}

func (w *world) dial() *client.Client {
	w.t.Helper()
	c, err := client.Dial(w.socket)
	if err != nil {
		w.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(w.t.Context(), 5*time.Second)
	defer cancel()
	if _, err := c.Hello(ctx, "test"); err != nil {
		w.t.Fatal(err)
	}
	return c
}

// exited waits for the daemon to exit.
func (r *running) exited(t *testing.T, within time.Duration) {
	t.Helper()
	select {
	case err := <-r.done:
		if err != nil {
			t.Fatal(err)
		}
		r.done <- nil // for cleanup
	case <-time.After(within):
		t.Fatal("daemon didn't exit")
	}
}

func (r *running) alive(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case err := <-r.done:
		r.done <- err
		t.Fatalf("daemon exited: %v", err)
	case <-time.After(d):
	}
}

func put(t *testing.T, s *mem.Store, data []byte) {
	const p = "/f"
	t.Helper()
	w, err := s.NewFS().Create(t.Context(), p, vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	w.Write(data) //nolint:errcheck // checked by Close
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSocketPath(t *testing.T) {
	base := shortDir(t)
	t.Run("run dir", func(t *testing.T) {
		run := filepath.Join(base, "run")
		got, err := SocketPath(SocketOptions{RunDir: run, TempDir: base})
		if err != nil || got != filepath.Join(run, SocketName) {
			t.Fatalf("got %q, %v", got, err)
		}
		if fi, err := os.Stat(run); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("run dir: %v, %v", fi.Mode(), err)
		}
	})
	t.Run("long path falls back", func(t *testing.T) {
		run := filepath.Join(base, strings.Repeat("x", 120))
		got, err := SocketPath(SocketOptions{RunDir: run, TempDir: base})
		want := filepath.Join(base, "switchyard-"+strconv.Itoa(os.Getuid()), SocketName)
		if err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	})
	t.Run("override", func(t *testing.T) {
		p := filepath.Join(base, "custom", "s.sock")
		got, err := SocketPath(SocketOptions{Override: p, RunDir: filepath.Join(base, "run")})
		if err != nil || got != p {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("open fallback refused", func(t *testing.T) {
		tmp := shortDir(t)
		dir := filepath.Join(tmp, "switchyard-"+strconv.Itoa(os.Getuid()))
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := SocketPath(SocketOptions{TempDir: tmp}); err == nil {
			t.Error("accepted a directory open to other users")
		}
	})
	t.Run("symlinked fallback refused", func(t *testing.T) {
		tmp := shortDir(t)
		if err := os.Symlink(shortDir(t), filepath.Join(tmp, "switchyard-"+strconv.Itoa(os.Getuid()))); err != nil {
			t.Fatal(err)
		}
		if _, err := SocketPath(SocketOptions{TempDir: tmp}); err == nil {
			t.Error("accepted a symlink")
		}
	})
}

func TestSingleInstance(t *testing.T) {
	w := newWorld(t)
	w.start(Options{})
	err := Run(t.Context(), Options{Socket: w.socket, Engine: engine.Options{Registry: w.registry()}})
	if !errors.Is(err, ErrRunning) {
		t.Fatalf("second daemon: %v, want ErrRunning", err)
	}
	if fi, err := os.Stat(w.socket); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("socket mode: %v, %v", fi, err)
	}
}

func TestIdleExit(t *testing.T) {
	w := newWorld(t)
	r := w.start(Options{IdleTimeout: 100 * time.Millisecond})
	r.alive(t, 400*time.Millisecond) // a client is connected
	r.c.Close()
	r.exited(t, 5*time.Second)
	if _, err := os.Stat(w.socket); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket left behind: %v", err)
	}
}

func TestSocketRecreated(t *testing.T) {
	w := newWorld(t)
	r := w.start(Options{CheckInterval: 20 * time.Millisecond})
	if err := os.Remove(w.socket); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(w.socket); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("socket not recreated")
		}
		time.Sleep(10 * time.Millisecond)
	}
	c := w.dial()
	c.Close()
	// The first client's connection survives.
	if _, err := r.c.Status(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func waitJob(t *testing.T, api engine.API, id engine.JobID) engine.JobState {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	st, err := engine.Wait(ctx, api, id, nil)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestTwoClientsShareQueue(t *testing.T) {
	w := newWorld(t)
	put(t, w.store("a"), []byte("hello"))
	r := w.start(Options{})
	other := w.dial()
	defer other.Close()
	id, err := r.c.Submit(t.Context(), engine.JobSpec{
		Kind: transfer.KindCopy, Sources: []vfs.Location{{Site: "mem://a", Path: "/f"}}, Dest: vfs.Location{Site: "mem://b", Path: "/"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if st := waitJob(t, other, id); st.State != transfer.StateCompleted {
		t.Fatalf("job %s: %v", st.State, st.Err)
	}
	jobs, err := other.Jobs(t.Context())
	if err != nil || len(jobs) != 1 || jobs[0].ID != id {
		t.Fatalf("jobs: %v, %v", jobs, err)
	}
}

func TestStopIdleRefusedWhileBusy(t *testing.T) {
	w := newWorld(t)
	put(t, w.store("a"), bytes.Repeat([]byte("x"), 1<<20))
	w.latency = 50 * time.Millisecond
	r := w.start(Options{})
	if _, err := r.c.Submit(t.Context(), engine.JobSpec{
		Kind: transfer.KindCopy, Sources: []vfs.Location{{Site: "mem://a", Path: "/f"}}, Dest: vfs.Location{Site: "mem://b", Path: "/"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.c.Stop(t.Context(), pb.StopMode_STOP_MODE_IDLE); err == nil {
		t.Fatal("idle stop accepted with an active job")
	}
	r.alive(t, 100*time.Millisecond)
}

func TestResumeAtStart(t *testing.T) {
	w := newWorld(t)
	data := bytes.Repeat([]byte("0123456789abcdef"), 64<<10) // 1 MiB, 16 reads of 64 KiB
	put(t, w.store("a"), data)
	w.latency = 30 * time.Millisecond
	r := w.start(Options{})
	id, err := r.c.Submit(t.Context(), engine.JobSpec{
		Kind: transfer.KindCopy, Sources: []vfs.Location{{Site: "mem://a", Path: "/f"}}, Dest: vfs.Location{Site: "mem://b", Path: "/"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Wait for the copy to be under way, then stop the daemon.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for ev, err := range r.c.Subscribe(ctx, engine.EventFilter{Jobs: []engine.JobID{id}}) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Job != nil && ev.Job.Progress.Bytes > 0 {
			break
		}
	}
	if err := r.c.Stop(t.Context(), pb.StopMode_STOP_MODE_INTERRUPT); err != nil {
		t.Fatal(err)
	}
	r.exited(t, 10*time.Second)

	w.latency = 0
	r2 := w.start(Options{})
	if st := waitJob(t, r2.c, id); st.State != transfer.StateCompleted {
		t.Fatalf("job %s: %v", st.State, st.Err)
	}
	got := w.store("b").NewFS()
	rd, err := got.Open(t.Context(), "/f", vfs.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(rd); err != nil || !bytes.Equal(buf.Bytes(), data) {
		t.Fatalf("copied %d bytes, %v", buf.Len(), err)
	}
}

// TestPromptRouting: a prompt goes to the client that answers prompts; when it leaves
// unanswered the job waits for input, the idle daemon exits, and the next client that
// answers prompts gets the question from a new daemon.
func TestPromptRouting(t *testing.T) {
	w := newWorld(t)
	put(t, w.store("a"), []byte("new"))
	put(t, w.store("b"), []byte("old"))
	r := w.start(Options{IdleTimeout: 100 * time.Millisecond})
	asker := w.dial()
	ctx, cancel := context.WithCancel(t.Context())
	prompts := asker.Subscribe(ctx, engine.EventFilter{Prompts: true, NoJobs: true})
	id, err := r.c.Submit(t.Context(), engine.JobSpec{
		Kind: transfer.KindCopy, Sources: []vfs.Location{{Site: "mem://a", Path: "/f"}}, Dest: vfs.Location{Site: "mem://b", Path: "/"},
		Conflict: transfer.ConflictAsk,
	})
	if err != nil {
		t.Fatal(err)
	}
	for ev, err := range prompts {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Prompt != nil {
			if ev.Prompt.Job != id {
				t.Fatalf("prompt for job %s", ev.Prompt.Job)
			}
			break
		}
	}
	// The asker leaves without answering.
	cancel()
	asker.Close()
	if st := waitJob(t, r.c, id); st.State != transfer.StateNeedsInput {
		t.Fatalf("job %s, want needs-input", st.State)
	}
	r.c.Close()
	r.exited(t, 5*time.Second)

	r2 := w.start(Options{IdleTimeout: time.Minute})
	answered := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for ev, err := range r2.c.Subscribe(ctx, engine.EventFilter{Prompts: true, NoJobs: true}) {
			if err != nil {
				answered <- err
				return
			}
			if ev.Prompt != nil {
				answered <- r2.c.AnswerPrompt(ctx, ev.Prompt.ID, registry.Answer{Choice: transfer.ConflictOverwrite.String()})
				return
			}
		}
	}()
	select {
	case err := <-answered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no prompt after reattaching")
	}
	other := w.dial()
	defer other.Close()
	if st := waitJob(t, other, id); st.State != transfer.StateCompleted {
		t.Fatalf("job %s: %v", st.State, st.Err)
	}
}

// Clients list through the daemon's cache and hear of changes as deltas.
func TestListCache(t *testing.T) {
	w := newWorld(t)
	r := w.start(Options{})
	other := w.dial()
	defer other.Close()
	ctx := t.Context()
	store := w.store("cached")
	for i := range 600 { // more than one stream message
		w, err := store.NewFS().Create(ctx, fmt.Sprintf("/f%03d", i), vfs.CreateOptions{})
		if err == nil {
			err = w.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := vfs.Location{Site: "mem://cached", Path: "/"}
	l, err := r.c.List(ctx, dir, engine.ListOptions{Trigger: engine.ListOpen})
	if err != nil || l.Cached || len(l.Entries) != 600 || l.Version == 0 {
		t.Fatalf("first listing: %d entries, cached %v, version %d, %v", len(l.Entries), l.Cached, l.Version, err)
	}

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan engine.Event, 10)
	ready := make(chan struct{})
	go func() {
		for ev, err := range other.Subscribe(subCtx, engine.EventFilter{Dirs: []vfs.Location{dir}, NoJobs: true}) {
			if err != nil {
				return
			}
			if ev.Ready {
				close(ready)
			}
			if ev.DirChanged != nil {
				events <- ev
			}
		}
	}()
	<-ready
	l2, err := other.List(ctx, dir, engine.ListOptions{Trigger: engine.ListEvent})
	if err != nil || !l2.Cached || l2.Version != l.Version || len(l2.Entries) != 600 {
		t.Fatalf("second client's listing: %d entries, cached %v, version %d, %v", len(l2.Entries), l2.Cached, l2.Version, err)
	}
	fsys, err := r.c.FS(ctx, dir.Site)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.Mkdir(ctx, "/new"); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		d := ev.DirDelta
		if d == nil || d.From != l.Version || d.To != l.Version+1 || len(d.Upserts) != 1 || d.Upserts[0].Name != "new" {
			t.Fatalf("delta = %+v", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no delta")
	}
}
