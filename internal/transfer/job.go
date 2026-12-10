package transfer

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// maxErrors bounds JobState.Errors.
const maxErrors = 1000

// Cancellation causes.
var (
	errJobCanceled  = errors.New("job canceled")
	errPaused       = errors.New("paused")
	errTaskCanceled = errors.New("task canceled")
	errInterrupted  = errors.New("job interrupted")
)

// maxPlan bounds JobState.Plan.
const maxPlan = 10000

// interruptGrace is how long an interrupted job's running operations get to stop on
// their own, committing partial files, before their context is canceled.
const interruptGrace = 2 * time.Second

type op int

const (
	opMkdir     op = iota // create a destination directory
	opCopy                // copy a file, removing the source afterward for moves
	opSymlink             // recreate a symlink
	opRename              // move within a site with Rename
	opRemove              // remove a file, link, or empty directory
	opRemoveAll           // remove a tree
	opTrash               // move an item to the trash
	opSetAttrs            // set a created directory's mtime and mode
	opDownload            // fetch a DownloadSource
)

var opNames = []string{"mkdir", "copy", "symlink", "rename", "remove", "removeall", "trash", "setattrs", "download"}

func (o op) String() string { return enumName(opNames, o) }

type taskState int

const (
	taskWaiting  taskState = iota // waiting for its directory
	taskRunnable                  // queued for a worker
	taskRunning
	taskHeld    // paused by the user
	taskDelayed // waiting to retry
	taskDone
)

// node tracks a directory of a job's plan. Tasks inside it wait until it is ready (its
// mkdir succeeded, or it already existed); its post tasks (removing a source directory,
// setting attributes) run once it is listed and everything inside it has finished.
type node struct {
	parent    *node
	ready     bool
	failed    error // the mkdir failed; tasks inside are skipped
	waiting   []*task
	open      int // unfinished tasks and child nodes inside
	listed    bool
	post      []*task
	postLeft  int
	postStart bool
	done      bool
	names     map[string]string // folded name to source name, for collisions
}

type task struct {
	id      TaskID
	job     *job
	op      op
	srcSite string
	srcPath string
	dstSite string
	dstPath string
	src     vfs.Entry // the source entry; the followed target for SymlinksFollow
	node    *node     // the directory it runs in; nil for none
	creates *node     // for opMkdir: the node it makes ready
	post    bool      // a post task of node
	move    bool      // remove the source after copying
	// allowNotEmpty makes ErrNotEmpty a silent skip when removing a directory that
	// filters or failures left entries in.
	allowNotEmpty bool
	counts        bool // counts as a file in Progress
	size          int64
	// sync replaces an existing destination file; with checkHash, only when its
	// checksum differs.
	sync      bool
	checkHash bool
	// keepSite and keepPath name a mirror deletion's source counterpart: the deletion
	// is skipped if it exists by the time the task runs.
	keepSite string
	keepPath string
	planOp   string      // the PlanEntry op for a dry run; "" to leave the task out
	replay   *TaskRecord // the record of an earlier run that started this task

	// guarded by Runner.mu
	state    taskState
	attempts int
	cancel   context.CancelCauseFunc
	held     bool   // pause requested by the user
	partial  string // the partial file being written, if any

	bytes atomic.Int64 // bytes of this task done so far
}

func (t *task) sites() []string {
	switch {
	case t.srcSite == "" || t.srcSite == t.dstSite:
		return compact(t.dstSite)
	case t.dstSite == "":
		return compact(t.srcSite)
	default:
		return []string{t.srcSite, t.dstSite}
	}
}

func compact(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

// path is the path shown for the task.
func (t *task) path() string {
	if t.dstPath != "" {
		return t.dstPath
	}
	return t.srcPath
}

type partialRef struct{ site, path string }

type job struct {
	r      *Runner
	id     JobID
	seq    uint64
	spec   Spec
	ctx    context.Context
	cancel context.CancelCauseFunc
	log    *slog.Logger
	root   *node
	// promptMu serializes a job's prompts, so an "apply to all" answer covers prompts
	// that were waiting behind it.
	promptMu sync.Mutex

	bytesDone   atomic.Int64 // includes skipped files
	transferred atomic.Int64 // bytes actually moved, for the rate
	dirty       atomic.Bool

	// guarded by Runner.mu
	state     State
	final     bool
	paused    bool
	canceled  bool
	priority  int
	planners  int
	started   bool
	prompting int
	runnable  []*task
	live      map[*task]struct{} // unfinished tasks
	progress  Progress
	errors    []TaskError
	errCount  int
	jobErr    string
	answers   map[string]registry.Answer // "apply to all" answers by prompt key
	reserved  map[string]bool            // destination paths claimed by rename
	partials  map[partialRef]bool
	orphans   []partialRef // partials of canceled tasks, removed however the job ends
	// records are task records from earlier runs, read-only once the job starts.
	records     map[TaskKey]TaskRecord
	interrupted bool        // stopped to resume later; canceled is set too
	stopping    atomic.Bool // interrupted: streams stop at their next write
	suspend     State       // StateInterrupted or StateNeedsInput, once interrupted
	input       string
	secretKeys  []string // secret option keys the spec had when stored
	dryPlan     []PlanEntry
	planTotal   int
	writes      sync.WaitGroup // task record writes in flight
	created     time.Time
	startedAt   time.Time
	finished    time.Time
	lastTick    time.Time
	lastBytes   int64
	rate        float64
	space       *sync.Cond // the planner waits here while too many tasks are pending
}

func newJob(r *Runner, id JobID, seq uint64, spec Spec) *job {
	ctx, cancel := context.WithCancelCause(context.WithValue(r.ctx, jobKey{}, id))
	j := &job{
		r:        r,
		id:       id,
		seq:      seq,
		spec:     spec,
		ctx:      ctx,
		cancel:   cancel,
		log:      r.log.With("job", string(id)),
		root:     &node{ready: true},
		priority: spec.Priority,
		live:     make(map[*task]struct{}),
		answers:  make(map[string]registry.Answer),
		reserved: make(map[string]bool),
		partials: make(map[partialRef]bool),
		created:  time.Now(),
		state:    StateQueued,
	}
	j.space = sync.NewCond(&r.mu)
	return j
}

// newNode adds a directory node inside parent.
func (j *job) newNodeLocked(parent *node, ready bool) *node {
	n := &node{parent: parent, ready: ready}
	if parent != nil {
		parent.open++
		if parent.failed != nil {
			n.ready, n.failed = false, parent.failed
		}
	}
	return n
}

// addLocked registers a planned task. Post tasks are added with addPostLocked.
func (j *job) addLocked(t *task) {
	j.r.nextTask++
	t.id = TaskID(j.r.nextTask)
	t.job = j
	j.live[t] = struct{}{}
	if h := j.r.opts.hooks.planned; h != nil {
		h(t)
	}
	if t.counts {
		j.progress.FilesTotal++
		j.progress.BytesTotal += t.size
	}
	if t.creates != nil {
		// A mkdir counts toward its own node too, so the node can't finish before it.
		t.creates.open++
	}
	n := t.node
	if n != nil {
		n.open++
	}
	if j.dryRun() && t.planOp != "" {
		j.planTotal++
		if len(j.dryPlan) < maxPlan {
			j.dryPlan = append(j.dryPlan, PlanEntry{Op: t.planOp, Path: t.path(), Size: t.size})
		}
	}
	switch {
	case j.canceled:
		j.dropLocked(t)
	case n != nil && n.failed != nil:
		j.finishLocked(t, outcomeSkipped, nil)
	case n != nil && !n.ready:
		t.state = taskWaiting
		n.waiting = append(n.waiting, t)
	default:
		j.pushLocked(t)
	}
	j.dirty.Store(true)
}

// addPostLocked registers a task to run after everything inside n finishes.
func (j *job) addPostLocked(n *node, t *task) {
	j.r.nextTask++
	t.id = TaskID(j.r.nextTask)
	t.job = j
	t.node, t.post = n, true
	t.state = taskWaiting
	j.live[t] = struct{}{}
	if h := j.r.opts.hooks.planned; h != nil {
		h(t)
	}
	n.post = append(n.post, t)
	n.postLeft++
}

func (j *job) pushLocked(t *task) {
	t.state = taskRunnable
	j.runnable = append(j.runnable, t)
	j.r.work.Signal()
}

// listedLocked marks n fully planned.
func (j *job) listedLocked(n *node) {
	n.listed = true
	j.checkNodeLocked(n)
}

// checkNodeLocked starts n's post tasks, or completes it, once it has nothing open.
func (j *job) checkNodeLocked(n *node) {
	if n.done || !n.listed || n.open > 0 || n.postStart {
		return
	}
	n.postStart = true
	if n.postLeft == 0 {
		j.completeNodeLocked(n)
		return
	}
	for _, t := range n.post {
		if n.failed != nil || j.canceled {
			j.finishLocked(t, outcomeSkipped, nil)
		} else {
			j.pushLocked(t)
		}
	}
}

func (j *job) completeNodeLocked(n *node) {
	n.done = true
	if p := n.parent; p != nil {
		p.open--
		j.checkNodeLocked(p)
	}
}

// startLocked moves t to running.
func (j *job) startLocked(t *task) {
	t.state = taskRunning
	t.attempts++
	if !j.started {
		j.started = true
		j.startedAt = time.Now()
	}
	j.updateStateLocked()
}

type outcome int

const (
	outcomeDone outcome = iota
	outcomeSkipped
	outcomeFailed
	outcomeCanceled // dropped because the job was canceled
)

// finishLocked retires t and releases whatever was waiting on it.
func (j *job) finishLocked(t *task, o outcome, err error) {
	if t.state == taskDone {
		return
	}
	if t.state == taskRunnable {
		if i := slices.Index(j.runnable, t); i >= 0 {
			j.runnable = slices.Delete(j.runnable, i, i+1)
		}
	}
	t.state = taskDone
	delete(j.live, t)
	switch o {
	case outcomeDone:
		if t.counts {
			j.progress.Files++
			j.addBytes(t.size - t.bytes.Load())
		}
	case outcomeSkipped:
		if t.counts {
			j.progress.Files++
			j.progress.Skipped++
			j.addBytes(t.size - t.bytes.Load())
		}
	case outcomeFailed:
		j.progress.Failed++
		j.recordLocked(t, err, false)
	case outcomeCanceled:
	}
	if c := t.creates; c != nil {
		if o == outcomeDone {
			c.ready = true
			for _, w := range c.waiting {
				j.pushLocked(w)
			}
		} else {
			c.failed = errors.New("parent directory not created")
			for _, w := range c.waiting {
				j.finishLocked(w, outcomeSkipped, nil)
			}
		}
		c.waiting = nil
		c.open--
		j.checkNodeLocked(c)
	}
	if n := t.node; n != nil {
		if t.post {
			n.postLeft--
			if n.postLeft == 0 {
				j.completeNodeLocked(n)
			}
		} else {
			n.open--
			j.checkNodeLocked(n)
		}
	}
	j.dirty.Store(true)
	j.space.Broadcast()
	j.maybeFinishLocked()
}

// dropLocked retires a task that never ran because the job was canceled.
func (j *job) dropLocked(t *task) {
	j.finishLocked(t, outcomeCanceled, nil)
}

func (j *job) addBytes(n int64) {
	j.bytesDone.Add(n)
}

// recordLocked adds a TaskError.
func (j *job) recordLocked(t *task, err error, skipped bool) {
	if err == nil {
		return
	}
	j.errCount++
	e := TaskError{Op: t.op.String(), Path: t.path(), Err: err.Error(), Attempts: t.attempts, Skipped: skipped, Time: time.Now()}
	if len(j.errors) == maxErrors {
		j.errors = slices.Delete(j.errors, 0, 1)
	}
	j.errors = append(j.errors, e)
	level := slog.LevelWarn
	if skipped {
		level = slog.LevelInfo
	}
	j.log.Log(context.Background(), level, "task "+e.Op, "path", e.Path, "err", e.Err, "skipped", skipped)
}

// planErrorLocked records a planning failure for one entry.
func (j *job) planErrorLocked(o op, p string, err error, skipped bool) {
	t := &task{op: o, srcPath: p}
	if !skipped {
		j.progress.Failed++
	}
	j.recordLocked(t, err, skipped)
	j.dirty.Store(true)
}

// waitSpaceLocked blocks the planner while the job has too many unfinished tasks.
func (j *job) waitSpaceLocked() {
	for len(j.live) >= j.r.opts.MaxPending && !j.canceled && !j.r.closed {
		j.space.Wait()
	}
}

// waitUnpausedLocked blocks the planner while the job is paused.
func (j *job) waitUnpausedLocked() {
	for j.paused && !j.canceled && !j.r.closed {
		j.space.Wait()
	}
}

func (j *job) pauseLocked() {
	if j.paused {
		return
	}
	j.paused = true
	for t := range j.live {
		if t.state == taskRunning && t.cancel != nil {
			t.cancel(errPaused)
		}
	}
	j.log.Info("job paused")
	j.updateStateLocked()
}

func (j *job) resumeLocked() {
	if !j.paused {
		return
	}
	j.paused = false
	j.space.Broadcast()
	j.log.Info("job resumed")
	j.updateStateLocked()
}

// interruptLocked stops the job so it can resume later: running tasks stop, partial
// files stay, and the job ends in state (StateInterrupted or StateNeedsInput).
func (j *job) interruptLocked(state State, input string) {
	if j.canceled || j.final {
		return
	}
	j.interrupted, j.suspend, j.input = true, state, input
	j.stopping.Store(true)
	j.cancelLocked(errInterrupted)
}

func (j *job) cancelLocked(cause error) {
	if j.canceled || j.final {
		return
	}
	j.canceled = true
	if j.interrupted {
		time.AfterFunc(interruptGrace, func() { j.cancel(cause) })
	} else {
		j.cancel(cause)
	}
	for t := range j.live {
		if t.state != taskRunning {
			j.dropLocked(t)
		}
	}
	j.space.Broadcast()
	if j.interrupted {
		j.log.Info("job interrupted", "state", j.suspend)
	} else {
		j.log.Info("job canceled")
	}
	j.updateStateLocked()
	j.maybeFinishLocked()
}

func (j *job) controlTaskLocked(op JobOp) error {
	var t *task
	for lt := range j.live {
		if lt.id == op.Task {
			t = lt
			break
		}
	}
	if t == nil {
		return errors.Join(vfs.ErrNotExist, errors.New("task not found or finished"))
	}
	switch op.Kind {
	case OpPause:
		t.held = true
		switch t.state {
		case taskRunning:
			t.cancel(errPaused)
		case taskRunnable:
			j.runnable = slices.DeleteFunc(j.runnable, func(x *task) bool { return x == t })
			t.state = taskHeld
		}
	case OpResume:
		t.held = false
		if t.state == taskHeld {
			j.pushLocked(t)
		}
	case OpCancel:
		if t.state == taskRunning {
			t.cancel(errTaskCanceled)
		} else {
			j.finishLocked(t, outcomeSkipped, nil)
		}
	default:
		return errors.Join(vfs.ErrInvalid, errors.New("unsupported task operation"))
	}
	j.dirty.Store(true)
	return nil
}

// updateStateLocked derives the state and sends an event when it changes.
func (j *job) updateStateLocked() {
	if j.final {
		return
	}
	s := StateQueued
	switch {
	case j.paused:
		s = StatePaused
	case j.prompting > 0:
		s = StateNeedsInput
	case j.started:
		s = StateRunning
	case j.planners > 0:
		s = StatePlanning
	}
	if s != j.state {
		j.state = s
		j.emitLocked()
	}
}

// maybeFinishLocked finishes the job once planning is over and nothing is left.
func (j *job) maybeFinishLocked() {
	if j.final || j.planners > 0 || len(j.live) > 0 {
		return
	}
	j.final = true // no new work; the state is set once partials are cleaned up
	partials := slices.Clone(j.orphans)
	// Partials stay for a resume: when the job is interrupted, or failed with a store to
	// resume from.
	failed := j.progress.Failed > 0 && !j.canceled
	if j.canceled && !j.interrupted || failed && j.r.opts.Store == nil {
		for p := range j.partials {
			partials = append(partials, p)
		}
	}
	j.r.wg.Go(func() { j.finalize(partials) })
}

// finalize removes leftover partial files and sets the final state.
func (j *job) finalize(partials []partialRef) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(j.ctx), 30*time.Second)
	defer cancel()
	for _, p := range partials {
		if err := j.removePartial(ctx, p); err != nil {
			j.r.mu.Lock()
			j.recordLocked(&task{op: opRemove, dstPath: p.path}, err, false)
			j.r.mu.Unlock()
		}
	}
	j.writes.Wait()
	j.r.mu.Lock()
	switch {
	case j.interrupted:
		j.state = j.suspend
	case j.canceled:
		j.state = StateCanceled
	case j.progress.Failed > 0 || j.jobErr != "":
		j.state = StateFailed
	default:
		j.state = StateCompleted
	}
	if j.state.Done() {
		j.finished = time.Now()
	}
	j.progress.Planning = false
	j.log.Info("job finished", "state", j.state, "files", j.progress.Files, "failed", j.progress.Failed)
	rec := j.recordOfLocked()
	st := j.r.opts.Store
	if st != nil {
		// Saved before anyone hears the job finished.
		if err := st.SaveJob(rec); err != nil {
			j.log.Warn("saving job", "err", err)
		}
	}
	j.emitLocked()
	j.r.mu.Unlock()
	j.cancel(context.Canceled)
	if st != nil {
		if rec.State == StateCompleted || rec.State == StateCanceled {
			if err := st.DeleteTasks(j.id); err != nil {
				j.log.Warn("deleting task records", "err", err)
			}
		}
	}
}

// recordOfLocked builds the job's store record.
func (j *job) recordOfLocked() JobRecord {
	spec, keys := sanitize(j.spec)
	if len(keys) == 0 {
		keys = j.secretKeys
	}
	st := j.snapshotLocked()
	st.Progress.Current = nil
	return JobRecord{
		ID: j.id, Seq: j.seq, Spec: spec, SecretKeys: keys, State: st.State, Priority: j.priority,
		Answers: cleanAnswers(j.answers), Progress: st.Progress, Errors: st.Errors, ErrorCount: st.ErrorCount,
		Err: st.Err, Input: st.Input, Created: j.created, Started: j.startedAt, Finished: j.finished,
	}
}

// dryRun reports whether the job only plans.
func (j *job) dryRun() bool {
	return j.spec.Sync != nil && j.spec.Sync.DryRun
}

// taskKey returns t's key in the store.
func taskKey(t *task) TaskKey {
	return TaskKey{Op: t.op.String(), SrcSite: t.srcSite, SrcPath: t.srcPath, DstPath: t.dstPath}
}

// saveTask writes a task record, if the job has a store. It must not be called with
// Runner.mu held.
func (j *job) saveTask(rec TaskRecord) {
	st := j.r.opts.Store
	if st == nil {
		return
	}
	if err := st.SaveTask(j.id, rec); err != nil {
		j.log.Warn("saving task record", "path", rec.Key.DstPath, "err", err)
	}
}

func (j *job) removePartial(ctx context.Context, p partialRef) error {
	fsys, release, err := j.r.opts.Conns.Acquire(ctx, p.site)
	if err != nil {
		return err
	}
	defer release()
	if err := fsys.Remove(ctx, p.path); err != nil && !errors.Is(err, vfs.ErrNotExist) {
		return err
	}
	return nil
}

// failJobLocked records why the job as a whole failed.
func (j *job) failJobLocked(err error) {
	if j.jobErr == "" {
		j.jobErr = err.Error()
		j.log.Warn("job failed", "err", j.jobErr)
	}
}

// snapshotLocked builds a JobState.
func (j *job) snapshotLocked() JobState {
	p := j.progress
	p.Bytes = j.bytesDone.Load()
	p.Planning = j.planners > 0
	p.Rate = j.rate
	if !p.Planning && j.rate > 0 && p.BytesTotal > p.Bytes {
		p.ETA = time.Duration(float64(p.BytesTotal-p.Bytes) / j.rate * float64(time.Second)).Round(time.Second)
	}
	for t := range j.live {
		if t.state == taskRunning {
			p.Current = append(p.Current, CurrentTask{ID: t.id, Op: t.op.String(), Path: t.path(), Bytes: t.bytes.Load(), Size: t.size})
		}
	}
	slices.SortFunc(p.Current, func(a, b CurrentTask) int { return int(a.ID - b.ID) })
	return JobState{
		ID:         j.id,
		Spec:       j.spec,
		State:      j.state,
		Progress:   p,
		Errors:     slices.Clone(j.errors),
		ErrorCount: j.errCount,
		Err:        j.jobErr,
		Input:      j.input,
		Resumable:  j.final && j.r.opts.Store != nil && resumable(j.state),
		Plan:       slices.Clone(j.dryPlan),
		PlanTotal:  j.planTotal,
		Created:    j.created,
		Started:    j.startedAt,
		Finished:   j.finished,
	}
}

func (j *job) emitLocked() {
	st := j.snapshotLocked()
	j.r.broadcastLocked(j.id, Event{Job: &st})
	j.dirty.Store(false)
}

// rateWindow is the time constant of the transfer rate's moving average.
const rateWindow = 5 * time.Second

// tickLocked updates the rate and sends a progress event if anything changed.
func (j *job) tickLocked(now time.Time) {
	b := j.transferred.Load()
	if !j.lastTick.IsZero() && j.started && !j.paused {
		dt := now.Sub(j.lastTick).Seconds()
		if dt > 0 {
			inst := float64(b-j.lastBytes) / dt
			alpha := 1 - math.Exp(-dt/rateWindow.Seconds())
			if j.rate == 0 {
				j.rate = inst
			} else {
				j.rate += alpha * (inst - j.rate)
			}
		}
	}
	j.lastTick, j.lastBytes = now, b
	if j.dirty.Load() {
		j.emitLocked()
	}
}
