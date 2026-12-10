package transfer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// ErrClosed is returned after the runner is closed.
var ErrClosed = errors.New("transfer engine closed")

// ErrUnknownJob is returned for a job ID the runner doesn't know.
var ErrUnknownJob = errors.New("unknown job")

// ErrNeedsInput is returned when a job can't restart without more input, such as secret
// options that were not stored.
var ErrNeedsInput = errors.New("job needs input")

// Conns gives the runner connections to sites.
type Conns interface {
	// Acquire returns a backend instance for site. The caller calls release when done
	// with it.
	Acquire(ctx context.Context, site string) (fsys vfs.FS, release func(), err error)
}

// Options configures a Runner. Zero values get defaults.
type Options struct {
	Conns            Conns
	Workers          int           // tasks running at once; default 4
	PerSite          int           // tasks touching one site at once; default 4
	MaxRetries       int           // retries of a retryable failure; default 3, negative for none
	RetryDelay       time.Duration // first retry delay, doubled each time; default 1s
	PartialSuffix    string        // default ".switchyard-partial"
	MaxPending       int           // planned but unfinished tasks per job before planning waits; default 10000
	ProgressInterval time.Duration // progress event interval; default 100ms
	HTTPClient       *http.Client  // for downloads; default http.DefaultClient
	Logger           *slog.Logger  // default slog.Default()
	// Store persists jobs so interrupted ones can resume. Nil means jobs are ephemeral.
	// The runner doesn't close it.
	Store Store
	// Prompter answers prompts while no subscriber answers them, for a frontend in the
	// same process. Calls are serialized. Nil means such prompts fail with
	// registry.ErrNoAnswer.
	Prompter registry.Prompter
	// ResumeForPrompts resumes jobs that stopped for want of a prompt answer when a
	// subscriber that answers prompts arrives.
	ResumeForPrompts bool

	hooks hooks
}

// hooks let tests observe planning and wrap execution.
type hooks struct {
	planned func(t *task)                         // called with Runner.mu held as each task is added
	exec    func(t *task, run func() error) error // wraps each task's execution
}

func (o *Options) setDefaults() {
	if o.Workers <= 0 {
		o.Workers = 4
	}
	if o.PerSite <= 0 {
		o.PerSite = 4
	}
	switch {
	case o.MaxRetries == 0:
		o.MaxRetries = 3
	case o.MaxRetries < 0:
		o.MaxRetries = 0
	}
	if o.RetryDelay <= 0 {
		o.RetryDelay = time.Second
	}
	if o.PartialSuffix == "" {
		o.PartialSuffix = ".switchyard-partial"
	}
	if o.MaxPending <= 0 {
		o.MaxPending = 10000
	}
	if o.ProgressInterval <= 0 {
		o.ProgressInterval = 100 * time.Millisecond
	}
	if o.HTTPClient == nil {
		o.HTTPClient = http.DefaultClient
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
}

// Runner plans and runs jobs on a shared worker pool. It is safe for concurrent use.
type Runner struct {
	opts   Options
	log    *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc
	stop   chan struct{} // closed by Close
	wg     sync.WaitGroup

	localPrompt sync.Mutex // serializes Options.Prompter calls

	mu         sync.Mutex
	work       *sync.Cond // workers wait for runnable tasks
	jobs       []*job     // in submission order
	byID       map[JobID]*job
	nextJob    uint64
	nextTask   uint64
	nextPrompt uint64
	siteBusy   map[string]int
	subs       map[*subscriber]struct{}
	prompts    map[PromptID]*pendingPrompt
	closed     bool
}

// New starts a runner.
func New(opts Options) *Runner {
	opts.setDefaults()
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runner{
		opts:     opts,
		log:      opts.Logger,
		ctx:      ctx,
		cancel:   cancel,
		byID:     make(map[JobID]*job),
		siteBusy: make(map[string]int),
		subs:     make(map[*subscriber]struct{}),
		prompts:  make(map[PromptID]*pendingPrompt),
	}
	r.work = sync.NewCond(&r.mu)
	r.stop = make(chan struct{})
	if opts.Store != nil {
		r.load()
	}
	r.wg.Add(opts.Workers + 1)
	for range opts.Workers {
		go r.worker()
	}
	go r.ticker()
	return r
}

// Close cancels every job, waits for workers to stop, and ends subscriptions.
func (r *Runner) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	for _, j := range r.jobs {
		if r.opts.Store != nil {
			j.interruptLocked(StateInterrupted, "")
		} else {
			j.cancelLocked(errJobCanceled)
		}
	}
	r.work.Broadcast()
	r.mu.Unlock()
	close(r.stop)
	if r.opts.Store != nil {
		// Interrupted jobs get a moment to stop on their own and keep their partials.
		done := make(chan struct{})
		go func() {
			r.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(interruptGrace):
		}
	}
	r.cancel()
	r.wg.Wait()
	r.mu.Lock()
	for s := range r.subs {
		s.close()
	}
	for _, p := range r.prompts {
		p.withdraw()
	}
	r.mu.Unlock()
	return nil
}

// Submit validates spec and queues it as a new job.
func (r *Runner) Submit(spec Spec) (JobID, error) {
	if err := spec.Validate(); err != nil {
		return "", fmt.Errorf("%w: %w", vfs.ErrInvalid, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return "", ErrClosed
	}
	seq := r.nextJob + 1
	st := r.opts.Store
	if st != nil {
		// Processes sharing a store take IDs from it.
		var err error
		if seq, err = st.NextSeq(); err != nil {
			return "", fmt.Errorf("save job: %w", err)
		}
	}
	r.nextJob = max(r.nextJob, seq)
	j := newJob(r, JobID(strconv.FormatUint(seq, 10)), seq, spec)
	if st != nil {
		if err := st.SaveJob(j.recordOfLocked()); err != nil {
			return "", fmt.Errorf("save job: %w", err)
		}
	}
	r.jobs = append(r.jobs, j)
	r.byID[j.id] = j
	j.log.Info("job submitted", "kind", spec.Kind, "sources", len(spec.Sources))
	j.emitLocked()
	j.planners++
	r.wg.Go(j.plan)
	return j.id, nil
}

// Jobs returns snapshots of every job, highest priority first, then oldest first.
func (r *Runner) Jobs() []JobState {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]JobState, 0, len(r.jobs))
	for _, j := range r.ordered() {
		out = append(out, j.snapshotLocked())
	}
	return out
}

// Job returns a snapshot of one job.
func (r *Runner) Job(id JobID) (JobState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.byID[id]
	if !ok {
		return JobState{}, fmt.Errorf("job %s: %w", id, ErrUnknownJob)
	}
	return j.snapshotLocked(), nil
}

// Control pauses, resumes, cancels, or reprioritizes a job or one of its tasks.
func (r *Runner) Control(id JobID, op JobOp) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.byID[id]
	if !ok {
		return fmt.Errorf("job %s: %w", id, ErrUnknownJob)
	}
	if j.final {
		return r.controlStoppedLocked(j, op)
	}
	if op.Task != 0 {
		return j.controlTaskLocked(op)
	}
	switch op.Kind {
	case OpPause:
		j.pauseLocked()
	case OpResume:
		j.resumeLocked()
	case OpCancel:
		j.cancelLocked(errJobCanceled)
	case OpInterrupt:
		if r.opts.Store == nil {
			j.cancelLocked(errJobCanceled)
		} else {
			j.interruptLocked(StateInterrupted, "")
		}
	case OpPriority:
		j.priority = op.Priority
		j.emitLocked()
	default:
		return fmt.Errorf("unknown op %d: %w", op.Kind, vfs.ErrInvalid)
	}
	r.work.Broadcast()
	return nil
}

// ordered returns jobs by priority, then submission order.
func (r *Runner) ordered() []*job {
	jobs := slices.Clone(r.jobs)
	slices.SortStableFunc(jobs, func(a, b *job) int { return cmp.Compare(b.priority, a.priority) })
	return jobs
}

// worker runs tasks until the runner closes.
func (r *Runner) worker() {
	defer r.wg.Done()
	for {
		r.mu.Lock()
		t := r.nextLocked()
		for t == nil && !r.closed {
			r.work.Wait()
			t = r.nextLocked()
		}
		if t == nil {
			r.mu.Unlock()
			return
		}
		t.job.startLocked(t)
		r.mu.Unlock()
		t.job.run(t)
	}
}

// scanLimit bounds how far into a job's queue a worker looks for a task whose sites have
// room; tasks of one job nearly always share sites.
const scanLimit = 64

// nextLocked picks the next runnable task, honoring priority and per-site limits.
func (r *Runner) nextLocked() *task {
	if r.closed {
		return nil
	}
	for _, j := range r.ordered() {
		if j.paused || j.final {
			continue
		}
		for i, t := range j.runnable {
			if i >= scanLimit {
				break
			}
			if r.siteFree(t.srcSite) && r.siteFree(t.dstSite) {
				j.runnable = slices.Delete(j.runnable, i, i+1)
				r.takeSites(t, 1)
				return t
			}
		}
	}
	return nil
}

func (r *Runner) siteFree(site string) bool {
	return site == "" || r.siteBusy[site] < r.opts.PerSite
}

func (r *Runner) takeSites(t *task, n int) {
	for _, s := range t.sites() {
		r.siteBusy[s] += n
		if r.siteBusy[s] <= 0 {
			delete(r.siteBusy, s)
		}
	}
}

// ticker sends throttled progress events.
func (r *Runner) ticker() {
	defer r.wg.Done()
	tick := time.NewTicker(r.opts.ProgressInterval)
	defer tick.Stop()
	for {
		select {
		case <-r.stop:
			return
		case now := <-tick.C:
			r.mu.Lock()
			for _, j := range r.jobs {
				if !j.final {
					j.tickLocked(now)
				}
			}
			r.mu.Unlock()
		}
	}
}

// subscriber buffers events for one Subscribe call. Progress events for a job replace an
// undelivered earlier one, so a slow reader never makes the queue grow without bound.
type subscriber struct {
	filter EventFilter
	notify chan struct{}

	mu     sync.Mutex
	queue  []Event
	jobIdx map[JobID]int
	dirs   map[vfs.Location]int // queue index of each directory's event
	done   bool
}

func (s *subscriber) push(ev Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return
	}
	if ev.Job != nil {
		if i, ok := s.jobIdx[ev.Job.ID]; ok {
			s.queue[i] = ev
			return
		}
		s.jobIdx[ev.Job.ID] = len(s.queue)
	}
	if d := ev.DirChanged; d != nil {
		if i, ok := s.dirs[*d]; ok {
			// Two queued changes to one directory: a delta can't be dropped, so a merge
			// without one makes the subscriber list again.
			if s.queue[i].DirDelta != nil || ev.DirDelta != nil {
				s.queue[i] = Event{DirChanged: d}
			}
			return
		}
		if s.dirs == nil {
			s.dirs = make(map[vfs.Location]int)
		}
		s.dirs[*d] = len(s.queue)
	}
	s.queue = append(s.queue, ev)
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *subscriber) take() ([]Event, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.queue
	s.queue = nil
	clear(s.jobIdx)
	clear(s.dirs)
	return q, s.done
}

func (s *subscriber) close() {
	s.mu.Lock()
	s.done = true
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// broadcastLocked sends ev to every matching subscriber.
func (r *Runner) broadcastLocked(job JobID, ev Event) {
	for s := range r.subs {
		switch {
		case !s.filter.matches(job):
		case (ev.Prompt != nil || ev.PromptClosed != "") && !s.filter.answers(job):
		case ev.Job != nil && s.filter.NoJobs:
		case ev.DirChanged != nil && !slices.Contains(s.filter.Dirs, *ev.DirChanged):
		default:
			s.push(ev)
		}
	}
}

// NotifyDir tells subscribers watching dir that its listing changed.
func (r *Runner) NotifyDir(dir vfs.Location) {
	r.NotifyDirDelta(dir, nil)
}

// NotifyDirDelta tells subscribers watching dir how its cached listing changed.
func (r *Runner) NotifyDirDelta(dir vfs.Location, delta *DirDelta) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.broadcastLocked("", Event{DirChanged: &dir, DirDelta: delta})
}

// Subscribe streams events matching filter until ctx ends or the runner closes; the last
// value carries the reason. It starts with the current state of matching jobs and any
// pending prompts.
func (r *Runner) Subscribe(ctx context.Context, filter EventFilter) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		s := &subscriber{filter: filter, notify: make(chan struct{}, 1), jobIdx: make(map[JobID]int)}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			yield(Event{}, ErrClosed)
			return
		}
		r.subs[s] = struct{}{}
		s.push(Event{Ready: true})
		for _, j := range r.jobs {
			if filter.matches(j.id) && !filter.NoJobs {
				st := j.snapshotLocked()
				s.push(Event{Job: &st})
			}
		}
		var waiting []JobID
		if filter.Prompts {
			for _, p := range r.prompts {
				if filter.answers(p.req.Job) {
					req := p.req
					s.push(Event{Prompt: &req})
				}
			}
			if r.opts.ResumeForPrompts {
				for _, j := range r.jobs {
					if j.final && j.state == StateNeedsInput && filter.answers(j.id) {
						waiting = append(waiting, j.id)
					}
				}
			}
		}
		r.mu.Unlock()
		defer r.unsubscribe(s)
		for _, id := range waiting {
			if err := r.Control(id, JobOp{Kind: OpResume}); err != nil {
				r.opts.Logger.Info("job still needs input", "job", id, "err", err)
			}
		}

		for {
			events, done := s.take()
			for _, ev := range events {
				if !yield(ev, nil) {
					return
				}
			}
			if done {
				yield(Event{}, ErrClosed)
				return
			}
			select {
			case <-ctx.Done():
				yield(Event{}, ctx.Err())
				return
			case <-s.notify:
			}
		}
	}
}

func (r *Runner) unsubscribe(s *subscriber) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.subs[s]; !ok {
		return
	}
	delete(r.subs, s)
	if s.filter.Prompts {
		for _, p := range r.prompts {
			if !r.hasPrompterLocked(p.req.Job) {
				p.withdraw()
			}
		}
	}
}

type pendingPrompt struct {
	req    PromptRequest
	answer chan registry.Answer // buffered; receives at most one answer
	gone   chan struct{}        // closed when no one is left to answer
	once   sync.Once
}

func (p *pendingPrompt) withdraw() {
	p.once.Do(func() { close(p.gone) })
}

// Prompter returns a prompter that sends prompts to subscribers answering them. Prompts
// for a job carry its ID; with job "", prompts made with a job's context, such as a
// connection's host key or password prompts, carry that job's ID.
func (r *Runner) Prompter(job JobID) registry.Prompter {
	return runnerPrompter{r: r, job: job}
}

type runnerPrompter struct {
	r   *Runner
	job JobID
}

func (p runnerPrompter) Prompt(ctx context.Context, q registry.Prompt) (registry.Answer, error) {
	job := p.job
	if job == "" {
		job, _ = ctx.Value(jobKey{}).(JobID)
	}
	return p.r.prompt(ctx, job, q)
}

// jobKey keys the ID of the job a context belongs to.
type jobKey struct{}

func (r *Runner) prompt(ctx context.Context, jobID JobID, q registry.Prompt) (registry.Answer, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return registry.Answer{}, registry.ErrNoAnswer
	}
	if !r.hasPrompterLocked(jobID) {
		r.mu.Unlock()
		return r.promptLocal(ctx, jobID, q)
	}
	r.nextPrompt++
	p := &pendingPrompt{
		req:    PromptRequest{ID: PromptID("p" + strconv.FormatUint(r.nextPrompt, 10)), Job: jobID, Prompt: q},
		answer: make(chan registry.Answer, 1),
		gone:   make(chan struct{}),
	}
	r.prompts[p.req.ID] = p
	j := r.byID[jobID]
	if j != nil {
		j.prompting++
		j.updateStateLocked()
	}
	req := p.req
	r.broadcastLocked(jobID, Event{Prompt: &req})
	r.mu.Unlock()

	var ans registry.Answer
	var err error
	select {
	case ans = <-p.answer:
	case <-p.gone:
		err = registry.ErrNoAnswer
	case <-ctx.Done():
		err = fmt.Errorf("prompt: %w", ctx.Err())
	}

	r.mu.Lock()
	delete(r.prompts, p.req.ID)
	if j != nil {
		j.prompting--
		j.updateStateLocked()
	}
	r.broadcastLocked(jobID, Event{PromptClosed: p.req.ID})
	r.mu.Unlock()
	return ans, err
}

// promptLocal asks Options.Prompter.
func (r *Runner) promptLocal(ctx context.Context, jobID JobID, q registry.Prompt) (registry.Answer, error) {
	if r.opts.Prompter == nil {
		return registry.Answer{}, registry.ErrNoAnswer
	}
	r.mu.Lock()
	j := r.byID[jobID]
	if j != nil {
		j.prompting++
		j.updateStateLocked()
	}
	r.mu.Unlock()
	r.localPrompt.Lock()
	ans, err := r.opts.Prompter.Prompt(ctx, q)
	r.localPrompt.Unlock()
	r.mu.Lock()
	if j != nil {
		j.prompting--
		j.updateStateLocked()
	}
	r.mu.Unlock()
	return ans, err
}

func (r *Runner) hasPrompterLocked(job JobID) bool {
	for s := range r.subs {
		if s.filter.answers(job) {
			return true
		}
	}
	return false
}

// AnswerPrompt answers an outstanding prompt.
func (r *Runner) AnswerPrompt(id PromptID, ans registry.Answer) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.prompts[id]
	if !ok {
		return fmt.Errorf("prompt %s: %w", id, vfs.ErrNotExist)
	}
	select {
	case p.answer <- ans:
		return nil
	default:
		return fmt.Errorf("prompt %s already answered: %w", id, vfs.ErrInvalid)
	}
}

// load reads stored jobs. Jobs that were active when their engine stopped become
// interrupted; the runner never restarts them on its own.
func (r *Runner) load() {
	recs, err := r.opts.Store.LoadJobs()
	if err != nil {
		r.log.Warn("loading jobs", "err", err)
		return
	}
	slices.SortFunc(recs, func(a, b JobRecord) int { return cmp.Compare(a.Seq, b.Seq) })
	for _, rec := range recs {
		j := newJob(r, rec.ID, rec.Seq, rec.Spec)
		j.final = true
		j.state = rec.State
		j.priority = rec.Priority
		j.secretKeys = rec.SecretKeys
		j.answers = maps.Clone(rec.Answers)
		if j.answers == nil {
			j.answers = make(map[string]registry.Answer)
		}
		j.progress = rec.Progress
		j.bytesDone.Store(rec.Progress.Bytes)
		j.errors, j.errCount, j.jobErr, j.input = rec.Errors, rec.ErrorCount, rec.Err, rec.Input
		j.created, j.startedAt, j.finished = rec.Created, rec.Started, rec.Finished
		j.cancel(context.Canceled)
		if !j.state.Done() && j.state != StateNeedsInput && j.state != StateInterrupted {
			j.state = StateInterrupted
			if err := r.opts.Store.SaveJob(j.recordOfLocked()); err != nil {
				r.log.Warn("saving job", "job", string(j.id), "err", err)
			}
		}
		r.jobs = append(r.jobs, j)
		r.byID[j.id] = j
		r.nextJob = max(r.nextJob, rec.Seq)
	}
}

// resumable reports whether a stopped job can restart.
func resumable(s State) bool {
	return s == StateInterrupted || s == StateNeedsInput || s == StateFailed
}

// controlStoppedLocked handles a control request for a job that isn't running.
func (r *Runner) controlStoppedLocked(j *job, op JobOp) error {
	switch {
	case op.Task != 0:
	case op.Kind == OpResume && resumable(j.state) && r.opts.Store != nil:
		return r.restartLocked(j, op)
	case op.Kind == OpCancel && resumable(j.state):
		r.discardLocked(j)
		return nil
	}
	return fmt.Errorf("job %s is %s: %w", j.id, j.state, vfs.ErrInvalid)
}

// restartLocked runs a stopped job again. Tasks recorded as done are not repeated, and
// tasks that had started replay their recorded decisions.
func (r *Runner) restartLocked(old *job, op JobOp) error {
	if r.closed {
		return ErrClosed
	}
	spec := old.spec
	if op.Conflict != nil {
		spec.Conflict = *op.Conflict
	}
	if op.TrashFallback != nil {
		spec.TrashFallback = *op.TrashFallback
	}
	if len(op.Secrets) > 0 {
		spec.Secrets = maps.Clone(spec.Secrets)
		if spec.Secrets == nil {
			spec.Secrets = make(map[string]secret.Value, len(op.Secrets))
		}
		maps.Copy(spec.Secrets, op.Secrets)
	}
	var missing []string
	for _, k := range old.secretKeys {
		if spec.Secrets[k].IsZero() {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("job %s: secret options %s must be given again: %w", old.id, strings.Join(missing, ", "), ErrNeedsInput)
	}
	recs, err := r.opts.Store.LoadTasks(old.id)
	if err != nil {
		return fmt.Errorf("job %s: load tasks: %w", old.id, err)
	}
	j := newJob(r, old.id, old.seq, spec)
	j.priority = old.priority
	j.created = old.created
	j.answers = maps.Clone(old.answers)
	j.records = make(map[TaskKey]TaskRecord, len(recs))
	for _, rec := range recs {
		j.records[rec.Key] = rec
		if rec.Partial != "" && (rec.State == RecordRunning || rec.State == RecordFailed) {
			j.partials[partialRef{spec.Dest.Site, rec.Partial}] = true
		}
	}
	if err := r.opts.Store.SaveJob(j.recordOfLocked()); err != nil {
		return fmt.Errorf("save job: %w", err)
	}
	i := slices.Index(r.jobs, old)
	r.jobs[i] = j
	r.byID[j.id] = j
	j.log.Info("job resumed", "records", len(recs))
	j.emitLocked()
	j.planners++
	r.wg.Go(j.plan)
	r.work.Broadcast()
	return nil
}

// discardLocked cancels a stopped job: its partial files are removed and it becomes
// canceled.
func (r *Runner) discardLocked(j *job) {
	j.state = StateCanceled
	j.finished = time.Now()
	rec := j.recordOfLocked()
	j.emitLocked()
	st := r.opts.Store
	if st == nil {
		return
	}
	r.wg.Go(func() {
		recs, err := st.LoadTasks(j.id)
		if err != nil {
			j.log.Warn("loading task records", "err", err)
		}
		// The runner may be closing; removal still gets its time.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), 30*time.Second)
		defer cancel()
		for _, tr := range recs {
			if tr.Partial == "" || tr.State == RecordDone {
				continue
			}
			if err := j.removePartial(ctx, partialRef{rec.Spec.Dest.Site, tr.Partial}); err != nil {
				j.log.Warn("removing partial file", "path", tr.Partial, "err", err)
			}
		}
		if err := st.SaveJob(rec); err != nil {
			j.log.Warn("saving job", "err", err)
		}
		if err := st.DeleteTasks(j.id); err != nil {
			j.log.Warn("deleting task records", "err", err)
		}
	})
}
