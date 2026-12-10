package transfer

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/vfs"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

const (
	srcSite = "mem://src"
	dstSite = "mem://dst"
)

// testConns serves fixed backends by site.
type testConns struct {
	mu    sync.Mutex
	sites map[string]vfs.FS
}

func (c *testConns) Acquire(_ context.Context, site string) (vfs.FS, func(), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, ok := c.sites[site]
	if !ok {
		return nil, nil, fmt.Errorf("site %s: %w", site, vfs.ErrNotExist)
	}
	return f, func() {}, nil
}

func (c *testConns) set(site string, f vfs.FS) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sites[site] = f
}

type env struct {
	t     *testing.T
	conns *testConns
	src   *mem.FS
	dst   *mem.FS
	opts  Options

	mu      sync.Mutex
	planned []string
}

// newEnv returns separate mem backends at srcSite and dstSite.
func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, src: mem.New(), dst: mem.New(), conns: &testConns{sites: map[string]vfs.FS{}}}
	e.conns.set(srcSite, e.src)
	e.conns.set(dstSite, e.dst)
	e.opts = Options{RetryDelay: time.Millisecond, ProgressInterval: 10 * time.Millisecond}
	return e
}

// runner starts a runner with e.opts, recording planned tasks.
func (e *env) runner() *Runner {
	opts := e.opts
	opts.Conns = e.conns
	opts.hooks.planned = func(t *task) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.planned = append(e.planned, describe(t))
	}
	if e.opts.hooks.exec != nil {
		opts.hooks.exec = e.opts.hooks.exec
	}
	r := New(opts)
	e.t.Cleanup(func() { r.Close() })
	return r
}

func (e *env) plan() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.planned)
}

// describe formats a task for golden plans.
func describe(t *task) string {
	var b strings.Builder
	if t.post {
		b.WriteString("post ")
	}
	b.WriteString(t.op.String())
	if t.srcPath != "" {
		b.WriteString(" " + t.srcPath)
	}
	if t.dstPath != "" {
		if t.srcPath != "" {
			b.WriteString(" ->")
		}
		b.WriteString(" " + t.dstPath)
	}
	return b.String()
}

// run submits spec on a new runner and waits for it to finish.
func (e *env) run(spec Spec) JobState {
	e.t.Helper()
	r := e.runner()
	return wait(e.t, r, submit(e.t, r, spec))
}

func submit(t *testing.T, r *Runner, spec Spec) JobID {
	t.Helper()
	id, err := r.Submit(spec)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// wait waits up to 10 seconds for job id to finish.
func wait(t *testing.T, r *Runner, id JobID) JobState {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for ev, err := range r.Subscribe(ctx, EventFilter{Jobs: []JobID{id}}) {
		if err != nil {
			t.Fatalf("waiting for job %s: %v", id, err)
		}
		if ev.Job != nil && ev.Job.State.Done() {
			return *ev.Job
		}
	}
	t.Fatal("subscription ended")
	return JobState{}
}

// waitFor polls job id until cond holds.
func waitFor(t *testing.T, r *Runner, id JobID, what string, cond func(JobState) bool) JobState {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st, err := r.Job(id)
		if err != nil {
			t.Fatal(err)
		}
		if cond(st) {
			return st
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
	return JobState{}
}

func loc(site, p string) vfs.Location { return vfs.Location{Site: site, Path: p} }

func writeFile(t *testing.T, fsys vfs.FS, p, data string) {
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

func mkdirs(t *testing.T, fsys vfs.FS, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := fsys.Mkdir(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
}

func readFile(t *testing.T, fsys vfs.FS, p string) string {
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

// tree lists everything below root as "path" for directories, "path=content" for files,
// and "path->target" for links, sorted.
func tree(t *testing.T, fsys vfs.FS, root string) []string {
	t.Helper()
	var out []string
	err := vfs.Walk(t.Context(), fsys, root, func(e vfs.Entry, err error) error {
		if err != nil {
			return err
		}
		if e.Path == root {
			return nil
		}
		rel := strings.TrimPrefix(e.Path, strings.TrimSuffix(root, "/")+"/")
		switch e.Type {
		case vfs.TypeFile:
			out = append(out, rel+"="+readFile(t, fsys, e.Path))
		case vfs.TypeSymlink:
			out = append(out, rel+"->"+e.Target)
		default:
			out = append(out, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func wantTree(t *testing.T, fsys vfs.FS, root string, want ...string) {
	t.Helper()
	got := tree(t, fsys, root)
	if want == nil {
		want = []string{}
	}
	if got == nil {
		got = []string{}
	}
	if !slices.Equal(got, want) {
		t.Errorf("tree %s:\n got %q\nwant %q", root, short(got), short(want))
	}
}

// short abbreviates long entries for messages.
func short(list []string) []string {
	out := make([]string, len(list))
	for i, s := range list {
		if len(s) > 60 {
			s = fmt.Sprintf("%s... (%d bytes)", s[:40], len(s))
		}
		out[i] = s
	}
	return out
}

func wantState(t *testing.T, st JobState, want State) {
	t.Helper()
	if st.State != want {
		t.Errorf("job state = %s, want %s (err %q, errors %+v)", st.State, want, st.Err, st.Errors)
	}
}

// coreOnly hides every optional capability of a backend.
type coreOnly struct{ vfs.FS }

// withCaps overrides a backend's caps and hides its optional capabilities.
type withCaps struct {
	vfs.FS
	caps vfs.Caps
}

func (w withCaps) Info() vfs.Info {
	info := w.FS.Info()
	info.Caps = w.caps
	return info
}
