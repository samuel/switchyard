// Package engine combines the connection pool and the transfer engine behind engine.API.
// The daemon hosts it, or it runs in-process.
package engine

import (
	"context"
	"fmt"
	"iter"

	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// The job model lives in transfer; the engine's API re-exports it.
type (
	// JobSpec describes a job.
	JobSpec = transfer.Spec
	// JobID identifies a job.
	JobID = transfer.JobID
	// JobState is a job's state and progress.
	JobState = transfer.JobState
	// JobOp controls a job or one of its tasks.
	JobOp = transfer.JobOp
	// Event is a job update or prompt.
	Event = transfer.Event
	// EventFilter selects events for Subscribe.
	EventFilter = transfer.EventFilter
	// PromptID identifies a prompt.
	PromptID = transfer.PromptID
	// PromptAnswer answers a prompt.
	PromptAnswer = registry.Answer
)

// ErrClosed is returned after the engine is closed.
var ErrClosed = transfer.ErrClosed

// API is how frontends reach file systems and jobs, in-process or through the daemon.
type API interface {
	// FS returns a backend for site, connecting or reusing a pooled connection. site is a
	// vfs.Location's Site.
	FS(ctx context.Context, site string) (vfs.FS, error)
	// Submit queues a job.
	Submit(ctx context.Context, spec JobSpec) (JobID, error)
	// Jobs returns every job, highest priority first.
	Jobs(ctx context.Context) ([]JobState, error)
	// Job returns one job.
	Job(ctx context.Context, id JobID) (JobState, error)
	// Control pauses, resumes, cancels, or reprioritizes a job or task.
	Control(ctx context.Context, id JobID, op JobOp) error
	// List lists a directory for browsing, answering from the listing cache when the
	// backend's policy and trigger allow. Transfers and other correctness paths list
	// through FS instead.
	List(ctx context.Context, loc vfs.Location, opts ListOptions) (Listing, error)
	// Subscribe streams events until ctx ends; the last value carries the reason.
	Subscribe(ctx context.Context, filter EventFilter) iter.Seq2[Event, error]
	// AnswerPrompt answers a prompt event.
	AnswerPrompt(ctx context.Context, id PromptID, answer PromptAnswer) error
}

// SiteResolver maps a Location's Site to the configuration to connect with.
type SiteResolver func(site string) (registry.SiteConfig, error)

// Sites resolves configured site names from sites and ad-hoc URIs with
// registry.ParseSite.
func Sites(sites map[string]registry.SiteConfig) SiteResolver {
	return func(site string) (registry.SiteConfig, error) {
		if cfg, ok := sites[site]; ok {
			return cfg, nil
		}
		if (vfs.Location{Site: site}).Scheme() == "" {
			return registry.SiteConfig{}, fmt.Errorf("unknown site %q: %w", site, vfs.ErrNotExist)
		}
		return registry.ParseSite(site)
	}
}

// Options configures an Engine.
type Options struct {
	Registry *registry.Registry
	Resolve  SiteResolver // default Sites(nil)
	// ConnsPerSite caps the instances opened per site, further capped by the backend's
	// Caps.MaxConns; default 4.
	ConnsPerSite int
	// Transfer configures the transfer runner; its Conns is set by the engine.
	Transfer transfer.Options
	// Cache bounds and tunes the listing cache.
	Cache CacheOptions
}

// Engine is the in-process API implementation.
type Engine struct {
	pool    *pool
	runner  *transfer.Runner
	watches *watches
	cache   *listCache
}

var _ API = (*Engine)(nil)

// New starts an engine.
func New(opts Options) *Engine {
	if opts.Resolve == nil {
		opts.Resolve = Sites(nil)
	}
	if opts.ConnsPerSite <= 0 {
		opts.ConnsPerSite = 4
	}
	e := &Engine{}
	e.pool = newPool(opts.Registry, opts.Resolve, nil, opts.ConnsPerSite)
	opts.Transfer.Conns = e.pool
	e.runner = transfer.New(opts.Transfer)
	e.pool.prompter = e.runner.Prompter("")
	e.cache = newListCache(e.pool, e.runner.NotifyDirDelta, opts.Transfer.Logger, opts.Cache)
	e.pool.notify = e.cache.changed
	e.pool.lost = e.cache.dropSite
	e.watches = newWatches(e.pool, e.cache.changed, opts.Transfer.Logger)
	return e
}

// Close stops every job and closes every connection.
func (e *Engine) Close() error {
	e.watches.close()
	e.cache.close()
	rerr := e.runner.Close()
	perr := e.pool.close()
	if rerr != nil {
		return rerr
	}
	return perr
}

// FS implements API.
func (e *Engine) FS(ctx context.Context, site string) (vfs.FS, error) {
	return e.pool.fs(ctx, site)
}

// Submit implements API. It checks that every site resolves before queuing.
func (e *Engine) Submit(_ context.Context, spec JobSpec) (JobID, error) {
	sites := []string{spec.Dest.Site, spec.DownloadSite}
	for _, l := range spec.Sources {
		sites = append(sites, l.Site)
	}
	for _, s := range sites {
		if s == "" {
			continue
		}
		if _, err := e.pool.resolve(s); err != nil {
			return "", err
		}
	}
	return e.runner.Submit(spec)
}

// Jobs implements API.
func (e *Engine) Jobs(context.Context) ([]JobState, error) {
	return e.runner.Jobs(), nil
}

// Job implements API.
func (e *Engine) Job(_ context.Context, id JobID) (JobState, error) {
	return e.runner.Job(id)
}

// Control implements API.
func (e *Engine) Control(_ context.Context, id JobID, op JobOp) error {
	return e.runner.Control(id, op)
}

// List implements API.
func (e *Engine) List(ctx context.Context, loc vfs.Location, opts ListOptions) (Listing, error) {
	return e.cache.list(ctx, loc, opts)
}

// Subscribe implements API. Subscribing to directories watches them for outside changes
// where the backend can, and keeps their cached listings current.
func (e *Engine) Subscribe(ctx context.Context, filter EventFilter) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		release := e.watches.add(filter.Dirs)
		defer release()
		unsubscribe := e.cache.subscribe(filter.Dirs)
		defer unsubscribe()
		for ev, err := range e.runner.Subscribe(ctx, filter) {
			if !yield(ev, err) {
				return
			}
		}
	}
}

// NotifyDir records that a directory's listing changed outside the engine's own
// operations, such as through an action.
func (e *Engine) NotifyDir(dir vfs.Location) {
	e.cache.changed(dir)
}

// Runner returns the engine's transfer runner.
func (e *Engine) Runner() *transfer.Runner {
	return e.runner
}

// AnswerPrompt implements API.
func (e *Engine) AnswerPrompt(_ context.Context, id PromptID, answer PromptAnswer) error {
	return e.runner.AnswerPrompt(id, answer)
}

// Wait blocks until job id finishes and returns its final state. Each state seen on the
// way, progress included, goes to onState when it is not nil.
func Wait(ctx context.Context, api API, id JobID, onState func(JobState)) (JobState, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for ev, err := range api.Subscribe(ctx, EventFilter{Jobs: []JobID{id}}) {
		if err != nil {
			return JobState{}, err
		}
		if ev.Job == nil {
			continue
		}
		if onState != nil {
			onState(*ev.Job)
		}
		if ev.Job.State.Done() || ev.Job.Resumable {
			return *ev.Job, nil
		}
	}
	return JobState{}, ctx.Err()
}
