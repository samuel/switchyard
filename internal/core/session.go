package core

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"sync"
	"time"

	"samuelks.com/switchyard/internal/config"
	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
)

// Options configures a Session.
type Options struct {
	Engine engine.API
	// StateDir holds bookmarks and recent locations; "" keeps them in memory.
	StateDir string
	// CacheDir holds temporary copies for the viewer and editor; "" means os.TempDir.
	CacheDir string
	// Panels is the number of panels; default 2.
	Panels int
	// Start is where panels open; the zero value means the local root.
	Start []vfs.Location
	// ShowHidden shows entries whose names start with "." in new panels.
	ShowHidden bool
	// DeletePermanent makes Delete permanent unless asked for the trash.
	DeletePermanent bool
	// TrashFallback applies to deletes on locations without a trash.
	TrashFallback transfer.TrashFallback
	// Sites manages configured sites for the connection manager; nil disables it.
	Sites  SiteStore
	Logger *slog.Logger
}

// SiteStore reads and edits the configured sites.
type SiteStore interface {
	Sites() (map[string]config.Site, error)
	AddSite(name string, s config.Site) error
	RemoveSite(name string) error
	// SetSecret stores a site's password or key passphrase; the zero Value removes it.
	SetSecret(name string, v secret.Value) error
}

// Session is a frontend's state: panels and their listings, bookmarks, and the engine's
// jobs and prompts. Its methods are safe for concurrent use; those that take a context
// may block on the network, so a frontend calls them off its UI thread.
type Session struct {
	eng    engine.API
	opts   Options
	log    *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	marks  *marks

	mu     sync.Mutex
	panels []*panel
	subs   map[*subscriber]struct{}
	dirs   []vfs.Location     // directories the engine subscription watches
	resub  context.CancelFunc // restarts the engine subscription
	closed bool
}

// New starts a session.
func New(opts Options) (*Session, error) {
	if opts.Engine == nil {
		return nil, errors.New("core: no engine")
	}
	if opts.Panels <= 0 {
		opts.Panels = 2
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	marks, err := loadMarks(opts.StateDir)
	if err != nil {
		opts.Logger.Warn("loading bookmarks", "err", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{eng: opts.Engine, opts: opts, log: opts.Logger, ctx: ctx, cancel: cancel, marks: marks,
		subs: make(map[*subscriber]struct{})}
	for i := range opts.Panels {
		loc := vfs.Location{Site: vfs.LocalSite, Path: "/"}
		if i < len(opts.Start) && opts.Start[i].Site != "" {
			loc = opts.Start[i]
		}
		s.panels = append(s.panels, newPanel(i, loc, opts.ShowHidden))
	}
	s.wg.Go(s.follow)
	return s, nil
}

// Close stops the session.
func (s *Session) Close() error {
	s.mu.Lock()
	s.closed = true
	for sub := range s.subs {
		sub.close()
	}
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
	return nil
}

// Engine returns the session's engine.
func (s *Session) Engine() engine.API { return s.eng }

// EventKind says what an Event reports.
type EventKind int

// Event kinds.
const (
	EventPanel        EventKind = iota // a panel's state changed
	EventJob                           // a job changed state or made progress
	EventPrompt                        // a question needs an answer
	EventPromptClosed                  // a prompt was answered or withdrawn
	EventError                         // something failed in the background
)

// Event is a change for the frontend to show.
type Event struct {
	Kind     EventKind
	Panel    int
	Job      *engine.JobState
	Prompt   *transfer.PromptRequest
	PromptID engine.PromptID
	Err      error
}

// Subscribe streams events until ctx ends or the session closes; the last value carries
// the reason. Panel and job events are coalesced, so a slow subscriber sees the latest
// state rather than every step.
func (s *Session) Subscribe(ctx context.Context) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		sub := &subscriber{notify: make(chan struct{}, 1)}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			yield(Event{}, engine.ErrClosed)
			return
		}
		s.subs[sub] = struct{}{}
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.subs, sub)
			s.mu.Unlock()
		}()
		for {
			evs, done := sub.take()
			for _, ev := range evs {
				if !yield(ev, nil) {
					return
				}
			}
			if done {
				yield(Event{}, engine.ErrClosed)
				return
			}
			select {
			case <-ctx.Done():
				yield(Event{}, ctx.Err())
				return
			case <-sub.notify:
			}
		}
	}
}

// emit sends ev to every subscriber.
func (s *Session) emit(ev Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		sub.push(ev)
	}
}

type subscriber struct {
	notify chan struct{}

	mu     sync.Mutex
	queue  []Event
	closed bool
}

func (sub *subscriber) push(ev Event) {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	// Replace a queued update of the same panel or job.
	for i, q := range sub.queue {
		if q.Kind != ev.Kind {
			continue
		}
		if (ev.Kind == EventPanel && q.Panel == ev.Panel) || (ev.Kind == EventJob && q.Job.ID == ev.Job.ID) {
			sub.queue = slices.Delete(sub.queue, i, i+1)
			break
		}
	}
	sub.queue = append(sub.queue, ev)
	select {
	case sub.notify <- struct{}{}:
	default:
	}
}

func (sub *subscriber) take() ([]Event, bool) {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	q := sub.queue
	sub.queue = nil
	return q, sub.closed
}

func (sub *subscriber) close() {
	sub.mu.Lock()
	sub.closed = true
	sub.mu.Unlock()
	select {
	case sub.notify <- struct{}{}:
	default:
	}
}

// follow relays the engine's events, resubscribing when the panels' directories change
// and backing off while the engine is unreachable.
func (s *Session) follow() {
	delay := 100 * time.Millisecond
	for s.ctx.Err() == nil {
		ctx, cancel := context.WithCancel(s.ctx)
		s.mu.Lock()
		dirs := s.panelDirsLocked()
		s.dirs = dirs
		s.resub = cancel
		s.mu.Unlock()
		var err error
		for ev, e := range s.eng.Subscribe(ctx, engine.EventFilter{Prompts: true, Dirs: dirs}) {
			if e != nil {
				err = e
				break
			}
			delay = 100 * time.Millisecond
			s.relay(ev)
		}
		cancel()
		if s.ctx.Err() != nil {
			return
		}
		if ctx.Err() != nil {
			continue // the directories changed
		}
		s.log.Warn("event subscription ended", "err", err)
		s.emit(Event{Kind: EventError, Err: fmt.Errorf("lost the engine's events: %w", err)})
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, 5*time.Second)
	}
}

func (s *Session) relay(ev engine.Event) {
	switch {
	case ev.Job != nil:
		st := *ev.Job
		s.emit(Event{Kind: EventJob, Job: &st})
	case ev.Prompt != nil:
		p := *ev.Prompt
		s.emit(Event{Kind: EventPrompt, Prompt: &p})
	case ev.PromptClosed != "":
		s.emit(Event{Kind: EventPromptClosed, PromptID: ev.PromptClosed})
	case ev.DirChanged != nil:
		s.dirChanged(*ev.DirChanged)
	}
}

// dirChanged reloads the panels showing dir.
func (s *Session) dirChanged(dir vfs.Location) {
	s.mu.Lock()
	var ids []int
	for _, p := range s.panels {
		if p.loc == dir {
			ids = append(ids, p.id)
		}
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.wg.Go(func() {
			if err := s.Refresh(s.ctx, id); err != nil && s.ctx.Err() == nil {
				s.log.Debug("refreshing a changed directory", "dir", dir, "err", err)
			}
		})
	}
}

func (s *Session) panelDirsLocked() []vfs.Location {
	var dirs []vfs.Location
	for _, p := range s.panels {
		if !slices.Contains(dirs, p.loc) {
			dirs = append(dirs, p.loc)
		}
	}
	return dirs
}

// watchDirsLocked restarts the engine subscription if the panels' directories changed.
func (s *Session) watchDirsLocked() {
	dirs := s.panelDirsLocked()
	if slices.Equal(dirs, s.dirs) {
		return
	}
	s.dirs = dirs
	if s.resub != nil {
		s.resub()
	}
}

// Jobs returns the engine's jobs.
func (s *Session) Jobs(ctx context.Context) ([]engine.JobState, error) {
	return s.eng.Jobs(ctx)
}

// ControlJob pauses, resumes, or cancels a job.
func (s *Session) ControlJob(ctx context.Context, id engine.JobID, op engine.JobOp) error {
	return s.eng.Control(ctx, id, op)
}

// AnswerPrompt answers a prompt event.
func (s *Session) AnswerPrompt(ctx context.Context, id engine.PromptID, ans engine.PromptAnswer) error {
	return s.eng.AnswerPrompt(ctx, id, ans)
}
