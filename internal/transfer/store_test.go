package transfer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// memStore is a Store in memory. Freezing it acts as if the process died: job writes are
// dropped, and task writes fail so that nothing the store didn't record happens.
type memStore struct {
	frozen atomic.Bool

	mu    sync.Mutex
	seq   uint64
	jobs  map[JobID]JobRecord
	tasks map[JobID]map[TaskKey]TaskRecord
}

func newMemStore() *memStore {
	return &memStore{jobs: map[JobID]JobRecord{}, tasks: map[JobID]map[TaskKey]TaskRecord{}}
}

func (s *memStore) NextSeq() (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	return s.seq, nil
}

func (s *memStore) LoadJobs() ([]JobRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Values(s.jobs)), nil
}

func (s *memStore) SaveJob(rec JobRecord) error {
	if s.frozen.Load() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs[rec.ID] = rec
	return nil
}

func (s *memStore) LoadTasks(id JobID) ([]TaskRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Values(s.tasks[id])), nil
}

func (s *memStore) SaveTask(id JobID, rec TaskRecord) error {
	if s.frozen.Load() {
		return errKilled
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tasks[id] == nil {
		s.tasks[id] = map[TaskKey]TaskRecord{}
	}
	s.tasks[id][rec.Key] = rec
	return nil
}

func (s *memStore) DeleteTasks(id JobID) error {
	if s.frozen.Load() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tasks, id)
	return nil
}

func (s *memStore) job(id JobID) JobRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jobs[id]
}

// killer stops a runner as a crash would: the store stops recording, then the runner
// closes.
type killer struct {
	store  *memStore
	r      *Runner
	once   sync.Once
	closed chan struct{}
}

func (k *killer) kill() {
	k.once.Do(func() {
		k.store.frozen.Store(true)
		go func() {
			k.r.Close()
			close(k.closed)
		}()
	})
}

var errKilled = errors.New("killed")

// big is a file large enough to be written in several chunks.
var big = strings.Repeat("b", 300000)

// counter counts backend operations by "op path".
type counter struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *counter) observe(fsys *mem.FS, inject func(op, p string, off int64) error) {
	c.n = map[string]int{}
	fsys.SetFaults(mem.Faults{Inject: func(op, p string, off int64) error {
		if inject != nil {
			if err := inject(op, p, off); err != nil {
				return err
			}
		}
		if off == 0 {
			c.mu.Lock()
			c.n[op+" "+p]++
			c.mu.Unlock()
		}
		return nil
	}})
}

func (c *counter) get(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[key]
}

func TestKillAndResume(t *testing.T) {
	copySpec := Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s")}, Dest: loc(dstSite, "/d")}
	copyTree := []string{"s", "s/a", "s/a/.hidden=h", "s/a/f1=1", "s/a/sub", "s/a/sub/f2=2", "s/a/x.tmp=x", "s/big=" + big, "s/link->top", "s/top=t"}
	var srcTree []string
	for _, p := range copyTree[1:] {
		srcTree = append(srcTree, strings.TrimPrefix(p, "s/"))
	}
	moveSpec := Spec{Kind: KindMove, Sources: []vfs.Location{loc(srcSite, "/s")}, Dest: loc(dstSite, "/d")}
	renameSpec := Spec{Kind: KindMove, Sources: []vfs.Location{loc(srcSite, "/s/a"), loc(srcSite, "/s/top")}, Dest: loc(srcSite, "/m")}
	deleteSpec := Spec{Kind: KindDelete, Sources: []vfs.Location{loc(srcSite, "/s/a"), loc(srcSite, "/s/top")}, DeleteMode: DeletePermanent}
	trashSpec := deleteSpec
	trashSpec.DeleteMode = DeleteTrash

	// Each case kills the runner at the first task with op and path when the hook says
	// so: before it runs, or after it ran but before its result was recorded. srcFault
	// and dstFault kill inside a backend operation instead.
	tests := []struct {
		name     string
		spec     Spec
		op       op
		path     string // the task's destination, or source for deletes
		after    bool
		dstFault string // kill at this "op path" on the destination
		srcFault string
		check    func(t *testing.T, e *env, c *counter)
	}{
		{name: "planning", spec: copySpec, srcFault: "list /s/a/sub"},
		{name: "planning move", spec: moveSpec, srcFault: "list /s/a/sub"},
		{name: "mkdir before", spec: copySpec, op: opMkdir, path: "/d/s/a"},
		{name: "mkdir after", spec: copySpec, op: opMkdir, path: "/d/s/a", after: true},
		{name: "copy before", spec: copySpec, op: opCopy, path: "/d/s/top"},
		{name: "copy after", spec: copySpec, op: opCopy, path: "/d/s/top", after: true, check: func(t *testing.T, _ *env, c *counter) {
			if n := c.get("create /d/s/top.switchyard-partial"); n != 1 {
				t.Errorf("a finished copy was written %d times", n)
			}
		}},
		{name: "copy mid-write", spec: copySpec, dstFault: "write /d/s/big.switchyard-partial", check: func(t *testing.T, _ *env, c *counter) {
			if n := c.get("write /d/s/big.switchyard-partial"); n != 1 {
				t.Errorf("partial written from the start %d times; the resume should append to it", n)
			}
		}},
		{name: "symlink after", spec: copySpec, op: opSymlink, path: "/d/s/link", after: true},
		{name: "setattrs before", spec: copySpec, op: opSetAttrs, path: "/d/s/a"},
		{name: "move copied", spec: moveSpec, srcFault: "remove /s/top"},
		{name: "move after", spec: moveSpec, op: opCopy, path: "/d/s/top", after: true},
		{name: "move removing dirs", spec: moveSpec, srcFault: "remove /s/a/sub"},
		{name: "rename after", spec: renameSpec, op: opRename, path: "/m/a", after: true, check: func(t *testing.T, e *env, c *counter) {
			if n := c.get("rename /s/a"); n != 1 {
				t.Errorf("renamed %d times", n)
			}
			wantTree(t, e.src, "/m", "a", "a/.hidden=h", "a/f1=1", "a/sub", "a/sub/f2=2", "a/x.tmp=x", "top=t")
		}},
		{name: "delete after", spec: deleteSpec, op: opRemoveAll, path: "/s/a", after: true},
		{name: "trash after", spec: trashSpec, op: opTrash, path: "/s/a", after: true, check: func(t *testing.T, e *env, _ *counter) {
			if got := e.src.Store().Trashed(); !slices.Equal(got, []string{"/s/a", "/s/top"}) {
				t.Errorf("trashed %v", got)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			seedTree(t, e.src)
			writeFile(t, e.src, "/s/big", big)
			if err := e.src.Symlink(t.Context(), "top", "/s/link"); err != nil {
				t.Fatal(err)
			}
			mkdirs(t, e.dst, "/d")
			mkdirs(t, e.src, "/m")
			store := newMemStore()
			k := &killer{store: store, closed: make(chan struct{})}
			e.opts.Store = store
			e.opts.Workers = 1
			e.opts.hooks.exec = func(tk *task, run func() error) error {
				if store.frozen.Load() {
					return errKilled // a dead process does nothing more
				}
				if tk.op == tc.op && tk.path() == tc.path {
					if !tc.after {
						k.kill()
						return errKilled
					}
					err := run()
					k.kill()
					return err
				}
				return run()
			}
			var dc, sc counter
			var fired atomic.Bool
			fault := func(at string) func(op, p string, off int64) error {
				return func(op, p string, off int64) error {
					if at != "" && op+" "+p == at && (op != "write" || off > 0) && !fired.Swap(true) {
						k.kill()
						return errKilled
					}
					return nil
				}
			}
			dc.observe(e.dst, fault(tc.dstFault))
			sc.observe(e.src, fault(tc.srcFault))
			r := e.runner()
			k.r = r
			id := submit(t, r, tc.spec)
			<-k.closed
			store.frozen.Store(false)

			// A new runner finds the job interrupted and leaves it so.
			e.opts.hooks.exec = nil
			r2 := e.runner()
			st, err := r2.Job(id)
			if err != nil {
				t.Fatal(err)
			}
			wantState(t, st, StateInterrupted)
			if err := r2.Control(id, JobOp{Kind: OpResume}); err != nil {
				t.Fatal(err)
			}
			st = wait(t, r2, id)
			wantState(t, st, StateCompleted)
			if got := store.job(id).State; got != StateCompleted {
				t.Errorf("stored state %s", got)
			}

			switch tc.spec.Kind {
			case KindCopy:
				wantTree(t, e.dst, "/d", copyTree...)
				wantTree(t, e.src, "/s", srcTree...)
			case KindMove:
				if tc.spec.Dest.Site == dstSite {
					wantTree(t, e.dst, "/d", copyTree...)
					if _, err := e.src.Stat(t.Context(), "/s"); !errors.Is(err, vfs.ErrNotExist) {
						t.Errorf("source still there: %v", err)
					}
				}
			case KindDelete:
				wantTree(t, e.src, "/s", "big="+big, "link->top")
			}
			if tc.check != nil {
				tc.check(t, e, mergeCounts(&dc, &sc))
			}
		})
	}
}

// mergeCounts adds b's counts to a.
func mergeCounts(a, b *counter) *counter {
	b.mu.Lock()
	defer b.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, v := range b.n {
		a.n[k] += v
	}
	return a
}

// A conflict decision is made once: the replay writes where the first run decided.
func TestResumeReplaysConflictDecision(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	writeFile(t, e.src, "/s/f", "new")
	writeFile(t, e.dst, "/d/f", "old")
	store := newMemStore()
	k := &killer{store: store, closed: make(chan struct{})}
	e.opts.Store = store
	e.opts.hooks.exec = func(_ *task, run func() error) error {
		err := run()
		k.kill()
		return err
	}
	r := e.runner()
	k.r = r
	id := submit(t, r, Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/f")}, Dest: loc(dstSite, "/d"), Conflict: ConflictRename})
	<-k.closed
	store.frozen.Store(false)
	e.opts.hooks.exec = nil
	r2 := e.runner()
	if err := r2.Control(id, JobOp{Kind: OpResume}); err != nil {
		t.Fatal(err)
	}
	wantState(t, wait(t, r2, id), StateCompleted)
	wantTree(t, e.dst, "/d", "f (1)=new", "f=old")
}

// A failed job keeps its partial file so a resume continues from it; canceling a stopped
// job removes it.
func TestFailedJobKeepsPartial(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	writeFile(t, e.src, "/s/big", strings.Repeat("b", 300000))
	store := newMemStore()
	e.opts.Store = store
	e.opts.MaxRetries = -1
	fail := atomic.Bool{}
	fail.Store(true)
	e.dst.SetFaults(mem.Faults{Inject: func(op, _ string, off int64) error {
		if op == "write" && off > 100000 && fail.Load() {
			return errKilled
		}
		return nil
	}})
	r := e.runner()
	id := submit(t, r, Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/big")}, Dest: loc(dstSite, "/d")})
	wantState(t, wait(t, r, id), StateFailed)
	fail.Store(false)
	if got := tree(t, e.dst, "/d"); len(got) != 1 || !strings.HasPrefix(got[0], "big.switchyard-partial=bbb") {
		t.Fatalf("partial not kept: %q", short(got))
	}

	// Canceling the failed job removes the partial.
	if err := r.Control(id, JobOp{Kind: OpCancel}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, r, id, "partial removed", func(JobState) bool {
		_, err := e.dst.Stat(t.Context(), "/d/big.switchyard-partial")
		return errors.Is(err, vfs.ErrNotExist)
	})
	st, _ := r.Job(id)
	wantState(t, st, StateCanceled)
}

// A prompt with no one to answer stops the job as needing input; resuming with an answer
// finishes it.
func TestNeedsInput(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	writeFile(t, e.src, "/s/a", "new")
	writeFile(t, e.src, "/s/b", "new")
	writeFile(t, e.dst, "/d/a", "old")
	e.opts.Store = newMemStore()
	e.opts.Workers = 1
	r := e.runner()
	id := submit(t, r, Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/a"), loc(srcSite, "/s/b")}, Dest: loc(dstSite, "/d"), Conflict: ConflictAsk})
	st := waitFor(t, r, id, "needs input", func(st JobState) bool { return st.State == StateNeedsInput })
	if !strings.Contains(st.Input, "/d/a") {
		t.Errorf("input %q doesn't name the file", st.Input)
	}
	overwrite := ConflictOverwrite
	if err := r.Control(id, JobOp{Kind: OpResume, Conflict: &overwrite}); err != nil {
		t.Fatal(err)
	}
	wantState(t, wait(t, r, id), StateCompleted)
	wantTree(t, e.dst, "/d", "a=new", "b=new")
}

// Secret options are never stored, so a restart must supply them again.
func TestResumeNeedsSecrets(t *testing.T) {
	e := newEnv(t)
	store := newMemStore()
	k := &killer{store: store, closed: make(chan struct{})}
	e.opts.Store = store
	mkdirs(t, e.src, "/s")
	writeFile(t, e.src, "/s/f", "x")
	e.opts.hooks.exec = func(*task, func() error) error {
		k.kill()
		return errKilled
	}
	r := e.runner()
	k.r = r
	id := submit(t, r, Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/f")}, Dest: loc(dstSite, "/"),
		Secrets: map[string]secret.Value{"key": secret.New("hunter2")}})
	<-k.closed
	store.frozen.Store(false)
	for _, rec := range store.jobs {
		if len(rec.Spec.Secrets) != 0 {
			t.Fatal("stored a secret")
		}
	}
	e.opts.hooks.exec = nil
	r2 := e.runner()
	if err := r2.Control(id, JobOp{Kind: OpResume}); !errors.Is(err, ErrNeedsInput) {
		t.Fatalf("got %v, want ErrNeedsInput", err)
	}
	if err := r2.Control(id, JobOp{Kind: OpResume, Secrets: map[string]secret.Value{"key": secret.New("hunter2")}}); err != nil {
		t.Fatal(err)
	}
	wantState(t, wait(t, r2, id), StateCompleted)
}

// Download URLs are never stored: a resumed download gets a fresh one from its site.
func TestResumeDownload(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.dst, "/d")
	srv := &fileServer{data: "payload", ranged: true, valid: "current"}
	base := startServer(t, srv)
	rn := &renewer{FS: mem.New(), base: base, srv: srv}
	e.conns.set(issuerSite, rn)
	store := newMemStore()
	k := &killer{store: store, closed: make(chan struct{})}
	e.opts.Store = store
	e.opts.hooks.exec = func(*task, func() error) error {
		k.kill()
		return errKilled
	}
	r := e.runner()
	k.r = r
	id := submit(t, r, downloadSpec(base, "current", srv))
	<-k.closed
	store.frozen.Store(false)
	if rec := store.job(id); !rec.Spec.Download.URL.IsZero() {
		t.Fatal("stored the download URL")
	}
	e.opts.hooks.exec = nil
	r2 := e.runner()
	if err := r2.Control(id, JobOp{Kind: OpResume}); err != nil {
		t.Fatal(err)
	}
	wantState(t, wait(t, r2, id), StateCompleted)
	wantTree(t, e.dst, "/d", "out.bin=payload")
	if rn.count != 1 {
		t.Errorf("%d renewals, want 1", rn.count)
	}
}

// promptConns asks a question through the runner before connecting to dstSite, as a
// backend asking for a host key or password does.
type promptConns struct {
	*testConns
	r *Runner
}

func (c *promptConns) Acquire(ctx context.Context, site string) (vfs.FS, func(), error) {
	if site == dstSite {
		ans, err := c.r.Prompter("").Prompt(ctx, registry.Prompt{Key: "test.password", Kind: registry.PromptConfirm, Title: "Connect"})
		if err != nil {
			return nil, nil, fmt.Errorf("connect to %s: %w", site, err)
		}
		if !ans.Yes {
			return nil, nil, fmt.Errorf("connect to %s: %w", site, vfs.ErrAuth)
		}
	}
	return c.testConns.Acquire(ctx, site)
}

// A connection prompt no one answers stops the job as needing input; the prompt carries
// the job's ID, so a client following the job can answer it.
func TestConnectNeedsInput(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	writeFile(t, e.src, "/s/f", "x")
	conns := &promptConns{testConns: e.conns}
	e.opts.Store = newMemStore()
	opts := e.opts
	opts.Conns = conns
	r := New(opts)
	t.Cleanup(func() { r.Close() })
	conns.r = r
	id := submit(t, r, Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/f")}, Dest: loc(dstSite, "/")})
	st := waitFor(t, r, id, "needs input", func(st JobState) bool { return st.State == StateNeedsInput && st.Resumable })
	if !strings.Contains(st.Input, "connect to") {
		t.Errorf("input = %q", st.Input)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events := r.Subscribe(ctx, EventFilter{Jobs: []JobID{id}, Prompts: true})
	if err := r.Control(id, JobOp{Kind: OpResume}); err != nil {
		t.Fatal(err)
	}
	for ev, err := range events {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Prompt != nil {
			if ev.Prompt.Job != id {
				t.Errorf("prompt for job %q, want %q", ev.Prompt.Job, id)
			}
			if err := r.AnswerPrompt(ev.Prompt.ID, registry.Answer{Yes: true}); err != nil {
				t.Fatal(err)
			}
		}
		if ev.Job != nil && ev.Job.State.Done() {
			wantState(t, *ev.Job, StateCompleted)
			break
		}
	}
	wantTree(t, e.dst, "/", "f=x")
}

// A subscriber with NoJobPrompts answers prompts outside any job, and only those.
func TestPromptsOutsideJobs(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	writeFile(t, e.src, "/s/f", "x")
	conns := &promptConns{testConns: e.conns}
	e.opts.Store = newMemStore()
	e.opts.ResumeForPrompts = true
	opts := e.opts
	opts.Conns = conns
	r := New(opts)
	t.Cleanup(func() { r.Close() })
	conns.r = r

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var seen atomic.Int32
	ready := make(chan struct{})
	go func() {
		for ev, err := range r.Subscribe(ctx, EventFilter{Prompts: true, NoJobs: true, NoJobPrompts: true}) {
			if err != nil {
				return
			}
			if ev.Prompt != nil {
				seen.Add(1)
				if ev.Prompt.Job != "" {
					t.Errorf("got a prompt for job %s", ev.Prompt.Job)
				}
				r.AnswerPrompt(ev.Prompt.ID, registry.Answer{Yes: true}) //nolint:errcheck // checked by the asker
			}
		}
	}()
	go func() {
		for {
			r.mu.Lock()
			ok := r.hasPrompterLocked("")
			r.mu.Unlock()
			if ok {
				close(ready)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	<-ready
	ans, err := r.Prompter("").Prompt(ctx, registry.Prompt{Key: "test", Kind: registry.PromptConfirm})
	if err != nil || !ans.Yes {
		t.Fatalf("prompt outside a job: %+v, %v", ans, err)
	}
	id := submit(t, r, Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/f")}, Dest: loc(dstSite, "/")})
	waitFor(t, r, id, "needs input", func(st JobState) bool { return st.State == StateNeedsInput && st.Resumable })
	if n := seen.Load(); n != 1 {
		t.Errorf("subscriber saw %d prompts, want 1", n)
	}
}
