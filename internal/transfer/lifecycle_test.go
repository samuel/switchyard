package transfer

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/vfs"
)

const mib = 1 << 20

// bigFile writes n bytes of a repeating pattern to /s/big.
func bigFile(t *testing.T, fsys vfs.FS, n int) string {
	t.Helper()
	data := strings.Repeat("0123456789abcdef", n/16)
	writeFile(t, fsys, "/s/big", data)
	return data
}

func TestCancelRemovesPartials(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	bigFile(t, e.src, 4*mib)
	e.dst.SetFaults(mem.Faults{Latency: 20 * time.Millisecond})
	r := e.runner()
	id := submit(t, r, Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/big")}, Dest: loc(dstSite, "/d")})
	waitFor(t, r, id, "progress", func(st JobState) bool { return st.Progress.Bytes > 0 })
	if err := r.Control(id, JobOp{Kind: OpCancel}); err != nil {
		t.Fatal(err)
	}
	st := wait(t, r, id)
	wantState(t, st, StateCanceled)
	e.dst.SetFaults(mem.Faults{})
	wantTree(t, e.dst, "/d")
	if err := r.Control(id, JobOp{Kind: OpResume}); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("control of a finished job: %v", err)
	}
}

func TestRetryResumesFromPartial(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	data := bigFile(t, e.src, 2*mib)
	var mu sync.Mutex
	var reads []int64
	failed := false
	e.src.SetFaults(mem.Faults{Inject: func(op, _ string, off int64) error {
		if op != "read" {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		reads = append(reads, off)
		if off >= mib && !failed {
			failed = true
			return vfs.ErrConnection
		}
		return nil
	}})
	st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/big")}, Dest: loc(dstSite, "/d")})
	wantState(t, st, StateCompleted)
	if got := readFile(t, e.dst, "/d/big"); got != data {
		t.Errorf("content differs (%d bytes, want %d)", len(got), len(data))
	}
	mu.Lock()
	defer mu.Unlock()
	// After the failure only the tail check (the 64 KiB before the partial's end) and the
	// rest of the file are read.
	i := slices.IndexFunc(reads, func(off int64) bool { return off >= mib })
	if i < 0 || i+1 >= len(reads) || slices.ContainsFunc(reads[i+1:], func(off int64) bool { return off < mib-tailCheck }) {
		t.Errorf("reads at %v: the retry should continue from the partial", reads)
	}
	if st.Progress.Bytes != int64(len(data)) || st.Progress.BytesTotal != int64(len(data)) {
		t.Errorf("bytes %d of %d", st.Progress.Bytes, st.Progress.BytesTotal)
	}
}

func TestNonRetryableError(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	writeFile(t, e.src, "/s/f", "x")
	writeFile(t, e.src, "/s/g", "y")
	e.dst.SetFaults(mem.Faults{Inject: func(op, p string, _ int64) error {
		if op == "create" && strings.HasPrefix(p, "/d/f") {
			return vfs.ErrPermission
		}
		return nil
	}})
	st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/f"), loc(srcSite, "/s/g")}, Dest: loc(dstSite, "/d")})
	wantState(t, st, StateFailed)
	e.dst.SetFaults(mem.Faults{})
	wantTree(t, e.dst, "/d", "g=y")
	if len(st.Errors) != 1 || st.Errors[0].Attempts != 1 || st.Errors[0].Path != "/d/f" {
		t.Errorf("errors = %+v, want one failure after one attempt", st.Errors)
	}
}

func TestRetriesExhausted(t *testing.T) {
	e := newEnv(t)
	e.opts.MaxRetries = 2
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	writeFile(t, e.src, "/s/f", "x")
	e.src.SetFaults(mem.Faults{Inject: func(op, _ string, _ int64) error {
		if op == "open" {
			return vfs.ErrConnection
		}
		return nil
	}})
	st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/f")}, Dest: loc(dstSite, "/d")})
	wantState(t, st, StateFailed)
	if len(st.Errors) != 1 || st.Errors[0].Attempts != 3 {
		t.Errorf("errors = %+v, want one after 3 attempts", st.Errors)
	}
}

func TestPauseResume(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	data := bigFile(t, e.src, 2*mib)
	e.dst.SetFaults(mem.Faults{Latency: 5 * time.Millisecond})
	r := e.runner()
	id := submit(t, r, Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/big")}, Dest: loc(dstSite, "/d")})
	waitFor(t, r, id, "progress", func(st JobState) bool { return st.Progress.Bytes > 0 })
	if err := r.Control(id, JobOp{Kind: OpPause}); err != nil {
		t.Fatal(err)
	}
	st := waitFor(t, r, id, "paused with nothing running", func(st JobState) bool {
		return st.State == StatePaused && len(st.Progress.Current) == 0
	})
	time.Sleep(30 * time.Millisecond)
	if again, _ := r.Job(id); again.Progress.Bytes != st.Progress.Bytes || again.State != StatePaused {
		t.Errorf("paused job moved: %d -> %d bytes, state %s", st.Progress.Bytes, again.Progress.Bytes, again.State)
	}
	if err := r.Control(id, JobOp{Kind: OpResume}); err != nil {
		t.Fatal(err)
	}
	wantState(t, wait(t, r, id), StateCompleted)
	e.dst.SetFaults(mem.Faults{})
	if got := readFile(t, e.dst, "/d/big"); got != data {
		t.Error("content differs after pause and resume")
	}
}

func TestPriority(t *testing.T) {
	e := newEnv(t)
	e.opts.Workers = 1
	release := make(chan struct{})
	var mu sync.Mutex
	var order []string
	first := true
	e.opts.hooks.exec = func(t *task, run func() error) error {
		mu.Lock()
		order = append(order, t.srcPath)
		block := first
		first = false
		mu.Unlock()
		if block {
			<-release
		}
		return run()
	}
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	for _, n := range []string{"a1", "a2", "b1"} {
		writeFile(t, e.src, "/s/"+n, n)
	}
	r := e.runner()
	a := submit(t, r, Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/a1"), loc(srcSite, "/s/a2")}, Dest: loc(dstSite, "/d")})
	waitFor(t, r, a, "first task running", func(st JobState) bool { return len(st.Progress.Current) == 1 })
	waitFor(t, r, a, "planning done", func(st JobState) bool { return !st.Progress.Planning })
	b := submit(t, r, Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/b1")}, Dest: loc(dstSite, "/d")})
	waitFor(t, r, b, "planning done", func(st JobState) bool { return !st.Progress.Planning })
	if err := r.Control(b, JobOp{Kind: OpPriority, Priority: 10}); err != nil {
		t.Fatal(err)
	}
	if jobs := r.Jobs(); jobs[0].ID != b {
		t.Errorf("Jobs()[0] = %s, want the higher priority job %s", jobs[0].ID, b)
	}
	close(release)
	wantState(t, wait(t, r, a), StateCompleted)
	wantState(t, wait(t, r, b), StateCompleted)
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"/s/a1", "/s/b1", "/s/a2"}; !slices.Equal(order, want) {
		t.Errorf("ran %v, want %v", order, want)
	}
}

func TestCancelTask(t *testing.T) {
	e := newEnv(t)
	e.opts.Workers = 1
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	bigFile(t, e.src, 2*mib)
	writeFile(t, e.src, "/s/small", "s")
	e.dst.SetFaults(mem.Faults{Latency: 10 * time.Millisecond})
	r := e.runner()
	id := submit(t, r, Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/big"), loc(srcSite, "/s/small")}, Dest: loc(dstSite, "/d")})
	st := waitFor(t, r, id, "big file progress", func(st JobState) bool {
		return len(st.Progress.Current) == 1 && st.Progress.Current[0].Bytes > 0
	})
	if err := r.Control(id, JobOp{Kind: OpCancel, Task: st.Progress.Current[0].ID}); err != nil {
		t.Fatal(err)
	}
	st = wait(t, r, id)
	wantState(t, st, StateCompleted)
	e.dst.SetFaults(mem.Faults{})
	wantTree(t, e.dst, "/d", "small=s")
	if st.Progress.Skipped != 1 || st.Progress.Files != 2 {
		t.Errorf("progress %+v", st.Progress)
	}
}

// Directories are created before anything inside them, and removed after everything
// inside them.
func TestExecutionOrder(t *testing.T) {
	e := newEnv(t)
	e.opts.Workers = 8
	var mu sync.Mutex
	var events []string
	e.opts.hooks.exec = func(t *task, run func() error) error {
		mu.Lock()
		events = append(events, "start "+describe(t))
		mu.Unlock()
		err := run()
		mu.Lock()
		events = append(events, "end "+describe(t))
		mu.Unlock()
		return err
	}
	mkdirs(t, e.src, "/s")
	for i := range 3 {
		d := fmt.Sprintf("/s/d%d", i)
		mkdirs(t, e.src, d, d+"/sub")
		for k := range 4 {
			writeFile(t, e.src, fmt.Sprintf("%s/f%d", d, k), "x")
			writeFile(t, e.src, fmt.Sprintf("%s/sub/g%d", d, k), "y")
		}
	}
	mkdirs(t, e.dst, "/d")
	r := e.runner()
	wantState(t, wait(t, r, submit(t, r, Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s")}, Dest: loc(dstSite, "/d")})), StateCompleted)
	wantState(t, wait(t, r, submit(t, r, Spec{
		Kind: KindDelete, DeleteMode: DeletePermanent, Sources: []vfs.Location{loc(srcSite, "/s")},
		Filters: Filters{Exclude: []string{"nothing"}}, // forces a file-by-file plan
	})), StateCompleted)
	wantTree(t, e.src, "/")

	mu.Lock()
	defer mu.Unlock()
	pos := func(ev string) int {
		i := slices.Index(events, ev)
		if i < 0 {
			t.Fatalf("no event %q", ev)
		}
		return i
	}
	for _, ev := range events {
		desc, ok := strings.CutPrefix(ev, "start ")
		if !ok {
			continue
		}
		switch {
		case strings.HasPrefix(desc, "copy "), strings.HasPrefix(desc, "mkdir "), strings.HasPrefix(desc, "post setattrs "):
			// The parent directory's mkdir ended first.
			dst := desc[strings.LastIndex(desc, " ")+1:]
			parent := vfs.Dir(dst)
			if parent == "/d" {
				continue
			}
			mk := pos("end mkdir " + strings.TrimPrefix(parent, "/d") + " -> " + parent)
			if mk > pos(ev) {
				t.Errorf("%q started before its directory was made", desc)
			}
		case strings.HasPrefix(desc, "post remove "):
			dir := strings.TrimPrefix(desc, "post remove ")
			for _, other := range events {
				od, ok := strings.CutPrefix(other, "end ")
				if !ok || od == desc {
					continue
				}
				if p := od[strings.LastIndex(od, " ")+1:]; vfs.IsWithin(p, dir) && p != dir && pos(other) > pos(ev) {
					t.Errorf("%q started before %q ended", desc, od)
				}
			}
		}
	}
}

func TestProgressEvents(t *testing.T) {
	e := newEnv(t)
	e.opts.ProgressInterval = time.Hour // only state changes send events
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	for i := range 50 {
		writeFile(t, e.src, fmt.Sprintf("/s/f%02d", i), "data")
	}
	r := e.runner()
	ctx := t.Context()
	var events []JobState
	done := make(chan struct{})
	ready := make(chan struct{})
	go func() {
		defer close(done)
		first := true
		for ev, err := range r.Subscribe(ctx, EventFilter{}) {
			if first {
				first = false
				close(ready)
			}
			if err != nil {
				return
			}
			if ev.Job != nil {
				events = append(events, *ev.Job)
				if ev.Job.State.Done() {
					return
				}
			}
		}
	}()
	// The first event is the job's own; subscribe before it exists.
	r.mu.Lock()
	for len(r.subs) == 0 {
		r.mu.Unlock()
		time.Sleep(time.Millisecond)
		r.mu.Lock()
	}
	r.mu.Unlock()
	submit(t, r, Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s")}, Dest: loc(dstSite, "/d")})
	<-ready
	<-done
	if len(events) > 8 {
		t.Errorf("%d events for 50 files with progress throttled away", len(events))
	}
	last := events[len(events)-1]
	if last.State != StateCompleted || last.Progress.Files != 50 || last.Progress.Bytes != 200 || last.Progress.BytesTotal != 200 {
		t.Errorf("final progress %+v", last.Progress)
	}
}

func TestRateAndETA(t *testing.T) {
	r := New(Options{Conns: &testConns{}})
	defer r.Close()
	r.mu.Lock()
	defer r.mu.Unlock()
	j := newJob(r, "x", 1, Spec{})
	j.started = true
	j.progress.BytesTotal = 1000
	now := time.Now()
	j.tickLocked(now)
	for i := 1; i <= 50; i++ {
		j.transferred.Add(10) // 100 bytes per second
		j.bytesDone.Add(10)
		j.tickLocked(now.Add(time.Duration(i) * 100 * time.Millisecond))
	}
	st := j.snapshotLocked()
	if st.Progress.Rate < 95 || st.Progress.Rate > 105 {
		t.Errorf("rate = %v, want about 100", st.Progress.Rate)
	}
	if st.Progress.ETA != 5*time.Second {
		t.Errorf("ETA = %v, want 5s", st.Progress.ETA)
	}
}
