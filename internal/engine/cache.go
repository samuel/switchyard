package engine

import (
	"container/list"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
)

// ListTrigger says why a frontend lists a directory, which decides whether a cached
// listing can answer.
type ListTrigger int

// List triggers.
const (
	ListOpen     ListTrigger = iota // a panel shows the directory
	ListFocus                       // a panel showing it regained focus
	ListExplicit                    // the user asked to refresh: always list
	ListEvent                       // after a change event without a delta, or a job ended
	// ListAwait waits for a refresh under way, such as the revalidation an earlier List
	// started, and otherwise answers like ListEvent.
	ListAwait
)

// ListOptions configures List.
type ListOptions struct {
	Trigger ListTrigger
	// Since is a version the caller has; an answer at that version leaves Entries out
	// and sets Unchanged.
	Since uint64
}

// Listing is a directory's entries as List returns them.
type Listing struct {
	Entries []vfs.Entry
	// Version identifies this state of the cached listing, for applying DirDelta events.
	// Versions grow and never repeat within an engine; 0 means the backend's listings
	// aren't cached.
	Version uint64
	Fetched time.Time // when the listing was read from the backend
	Cached  bool      // answered from the cache
	// Revalidating means a refresh is under way: List with ListAwait gets its result,
	// and subscribers to the directory get a DirChanged event with a delta (possibly
	// empty) when it ends.
	Revalidating bool
	// Unchanged means the listing is at ListOptions.Since, and Entries is left out.
	Unchanged bool
}

// DirDelta is how a cached listing changed.
type DirDelta = transfer.DirDelta

// CacheOptions bounds and tunes the listing cache.
type CacheOptions struct {
	// MaxEntries caps the entries held across all cached listings; default 500,000.
	MaxEntries int
	// PollInterval is how often subscribed directories on backends with the default
	// policy and no change watcher are listed again; default 30s, negative for never.
	PollInterval time.Duration
	// PollIntervalAggressive does the same for the aggressive policy; 0 means never.
	PollIntervalAggressive time.Duration

	now      func() time.Time // for tests; default time.Now
	debounce time.Duration    // delay before listing a changed directory; default 200ms
}

// Ages after which a cached listing is revalidated.
const (
	defaultTTL       = 5 * time.Minute
	aggressiveTTL    = 30 * time.Minute
	focusAge         = 10 * time.Second
	aggressiveMinAge = 60 * time.Second
)

// listCache keeps directory listings for interactive browsing. Transfers, sync, and the
// CLI list backends directly and never see it.
type listCache struct {
	pool     *pool
	notify   func(vfs.Location, *DirDelta)
	log      *slog.Logger
	opts     CacheOptions
	now      func() time.Time
	debounce time.Duration
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup

	mu     sync.Mutex
	dirs   map[vfs.Location]*dirCache
	sites  map[string]sitePolicy
	lru    *list.List // stored listings, most recently used first
	total  int        // entries held by stored listings
	serial uint64     // last version given out; versions never repeat
	outbox []note     // events to send once the lock is released
	closed bool
}

type sitePolicy struct {
	policy  vfs.ListCachePolicy
	watched bool // the backend reports outside changes
}

// dirCache is one directory's cache state. It exists while the directory is stored,
// subscribed, or being listed.
type dirCache struct {
	loc     vfs.Location
	entries []vfs.Entry
	have    bool // entries hold a complete listing
	version uint64
	fetched time.Time
	elem    *list.Element // LRU position while stored
	refs    int           // subscribers following the directory
	changes int           // changes made through the engine, counted
	listed  int           // changes when the stored listing was started
	flight  *flight
	again   bool        // list once more when the flight ends
	timer   *time.Timer // pending debounced refresh
}

func (d *dirCache) dirty() bool { return d.changes != d.listed }

// flight is one backend listing shared by every caller that wants it.
type flight struct {
	started time.Time
	changes int
	done    chan struct{}
	// The result, set before done closes.
	listing Listing
	err     error
	next    *flight // the flight that follows, when callers wanted a fresher listing
}

// note is a change event waiting for the cache's lock to be released.
type note struct {
	dir   vfs.Location
	delta *DirDelta
}

func newListCache(p *pool, notify func(vfs.Location, *DirDelta), log *slog.Logger, opts CacheOptions) *listCache {
	if opts.MaxEntries <= 0 {
		opts.MaxEntries = 500_000
	}
	if opts.PollInterval == 0 {
		opts.PollInterval = 30 * time.Second
	}
	if log == nil {
		log = slog.Default()
	}
	if opts.now == nil {
		opts.now = time.Now
	}
	if opts.debounce <= 0 {
		opts.debounce = 200 * time.Millisecond
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &listCache{
		pool: p, notify: notify, log: log, opts: opts, now: opts.now, debounce: opts.debounce,
		ctx: ctx, cancel: cancel,
		dirs: make(map[vfs.Location]*dirCache), sites: make(map[string]sitePolicy), lru: list.New(),
	}
	c.wg.Go(c.pollLoop)
	return c
}

// ttl is how long a listing nobody follows stays usable.
func ttl(policy vfs.ListCachePolicy) time.Duration {
	if policy == vfs.ListCacheAggressive {
		return aggressiveTTL
	}
	return defaultTTL
}

func (c *listCache) close() {
	c.mu.Lock()
	c.closed = true
	for _, d := range c.dirs {
		if d.timer != nil {
			d.timer.Stop()
		}
	}
	c.mu.Unlock()
	c.cancel()
	c.wg.Wait()
}

// dirLocked returns loc's state, creating it.
func (c *listCache) dirLocked(loc vfs.Location) *dirCache {
	d, ok := c.dirs[loc]
	if !ok {
		d = &dirCache{loc: loc}
		c.dirs[loc] = d
	}
	return d
}

// forgetLocked drops d's state once nothing needs it.
func (c *listCache) forgetLocked(d *dirCache) {
	if d.elem == nil && d.refs == 0 && d.flight == nil && d.timer == nil {
		delete(c.dirs, d.loc)
	}
}

// list answers List.
func (c *listCache) list(ctx context.Context, loc vfs.Location, opts ListOptions) (Listing, error) {
	l, err := c.answer(ctx, loc, opts.Trigger)
	if err == nil && opts.Since != 0 && l.Version == opts.Since {
		l.Entries, l.Unchanged = nil, true
	}
	return l, err
}

func (c *listCache) answer(ctx context.Context, loc vfs.Location, trigger ListTrigger) (Listing, error) {
	loc.Path = vfs.Clean(loc.Path)
	now := c.now()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return Listing{}, ErrClosed
	}
	sp, known := c.sites[loc.Site]
	d := c.dirLocked(loc)
	var serve, revalidate bool
	if trigger == ListAwait && d.flight != nil && d.have {
		f := d.flight
		c.mu.Unlock()
		return c.wait(ctx, f)
	}
	if known && sp.policy != vfs.ListCacheNone && d.have && !d.dirty() {
		age := now.Sub(d.fetched)
		expired := age > ttl(sp.policy)
		switch trigger {
		case ListOpen:
			serve = true
			revalidate = sp.policy == vfs.ListCacheDefault || age > aggressiveMinAge
		case ListFocus:
			serve = true
			min := focusAge
			if sp.policy == vfs.ListCacheAggressive {
				min = aggressiveMinAge
			}
			revalidate = age > min
		case ListEvent, ListAwait:
			serve = true
		}
		// Past the TTL, a followed listing is still shown while it refreshes; one nobody
		// follows isn't trusted.
		serve = serve && (!expired || d.refs > 0)
		revalidate = serve && (revalidate || expired)
	}
	if serve {
		l := c.storedLocked(d)
		if revalidate {
			c.startLocked(d, false)
		}
		l.Revalidating = d.flight != nil
		c.mu.Unlock()
		return l, nil
	}
	f := c.startLocked(d, trigger == ListExplicit)
	c.mu.Unlock()
	return c.wait(ctx, f)
}

// wait returns f's listing once it ends.
func (c *listCache) wait(ctx context.Context, f *flight) (Listing, error) {
	select {
	case <-f.done:
	case <-ctx.Done():
		return Listing{}, ctx.Err()
	}
	if f.err != nil {
		return Listing{}, f.err
	}
	l := f.listing
	l.Entries = slices.Clone(l.Entries)
	return l, nil
}

// storedLocked returns d's stored listing, marking it recently used.
func (c *listCache) storedLocked(d *dirCache) Listing {
	if d.elem != nil {
		c.lru.MoveToFront(d.elem)
	}
	return Listing{Entries: slices.Clone(d.entries), Version: d.version, Fetched: d.fetched, Cached: true}
}

// startLocked returns a flight listing d. A flight under way serves unless explicit
// asks for one starting after this call, or d changed since it started; then another
// follows it.
func (c *listCache) startLocked(d *dirCache, explicit bool) *flight {
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	if f := d.flight; f != nil {
		if !explicit && f.changes == d.changes {
			return f
		}
		d.again = true
		return c.nextLocked(d)
	}
	f := &flight{started: c.now(), changes: d.changes, done: make(chan struct{})}
	d.flight = f
	c.wg.Go(func() { c.run(d, f) })
	return f
}

// nextLocked returns the flight that will follow d's current one, created now so
// callers can wait on it.
func (c *listCache) nextLocked(d *dirCache) *flight {
	if d.flight.next == nil {
		d.flight.next = &flight{done: make(chan struct{})}
	}
	return d.flight.next
}

// run lists d for f and commits the result.
func (c *listCache) run(d *dirCache, f *flight) {
	for {
		entries, sp, err := c.fetch(d.loc)
		c.mu.Lock()
		c.commitLocked(d, f, entries, sp, err)
		next := f.next
		close(f.done)
		d.flight = nil
		again := d.again && !c.closed
		d.again = false
		if !again || next == nil {
			if next != nil {
				next.err = ErrClosed
				close(next.done)
			}
			if !c.closed && d.refs > 0 && d.dirty() && d.have {
				c.scheduleLocked(d) // changed while listing
			}
			c.forgetLocked(d)
			c.unlock()
			return
		}
		next.started, next.changes = c.now(), d.changes
		d.flight = next
		f = next
		c.unlock()
	}
}

// fetch lists loc from its backend, following a symlinked directory.
func (c *listCache) fetch(loc vfs.Location) ([]vfs.Entry, sitePolicy, error) {
	ctx := c.ctx
	fsys, err := c.pool.fs(ctx, loc.Site)
	if err != nil {
		return nil, sitePolicy{}, err
	}
	_, watched := vfs.As[vfs.Watcher](fsys)
	sp := sitePolicy{policy: fsys.Info().Caps.ListCache, watched: watched}
	e, err := vfs.StatFollow(ctx, fsys, loc.Path)
	if err != nil {
		return nil, sp, err
	}
	if !e.IsDir() {
		return nil, sp, vfs.PathError("list", loc.Path, vfs.ErrNotDir)
	}
	var entries []vfs.Entry
	for e, err := range fsys.List(ctx, loc.Path) {
		if err != nil {
			return nil, sp, err
		}
		entries = append(entries, e)
	}
	return entries, sp, nil
}

// commitLocked records a listing's outcome and tells subscribers what changed.
func (c *listCache) commitLocked(d *dirCache, f *flight, entries []vfs.Entry, sp sitePolicy, err error) {
	if err != nil {
		f.err = err
		switch {
		case c.closed:
		case errors.Is(err, vfs.ErrConnection):
			c.dropSiteLocked(d.loc.Site)
		case errors.Is(err, vfs.ErrNotExist) || errors.Is(err, vfs.ErrNotDir):
			if d.have {
				c.unstoreLocked(d)
				c.notifyLater(d.loc, nil)
			}
		}
		return
	}
	c.sites[d.loc.Site] = sp
	if sp.policy == vfs.ListCacheNone {
		f.listing = Listing{Entries: entries, Fetched: f.started}
		return
	}
	var delta *DirDelta
	switch {
	case d.have:
		delta = diff(d.entries, entries)
		delta.From = d.version
		if len(delta.Upserts) > 0 || len(delta.Removes) > 0 {
			c.serial++
			d.version = c.serial
		}
		delta.To, delta.Fetched = d.version, f.started
	case d.version > 0:
		c.serial++
		d.version = c.serial
		c.notifyLater(d.loc, nil) // a listing dropped earlier: subscribers list again
	default:
		c.serial++
		d.version = c.serial
	}
	if d.elem != nil {
		c.total -= len(d.entries)
		c.lru.MoveToFront(d.elem)
	} else {
		d.elem = c.lru.PushFront(d)
	}
	d.entries, d.have, d.fetched, d.listed = entries, true, f.started, f.changes
	c.total += len(entries)
	f.listing = Listing{Entries: entries, Version: d.version, Fetched: f.started}
	if delta != nil && d.refs > 0 {
		c.notifyLater(d.loc, delta)
	}
	c.evictLocked()
}

// notifyLater queues a change event for unlock to send.
func (c *listCache) notifyLater(loc vfs.Location, delta *DirDelta) {
	c.outbox = append(c.outbox, note{loc, delta})
}

// unlock releases the lock and sends the queued change events.
func (c *listCache) unlock() {
	out := c.outbox
	c.outbox = nil
	c.mu.Unlock()
	for _, n := range out {
		c.notify(n.dir, n.delta)
	}
}

// unstoreLocked removes d's listing.
func (c *listCache) unstoreLocked(d *dirCache) {
	if d.elem != nil {
		c.lru.Remove(d.elem)
		d.elem = nil
		c.total -= len(d.entries)
	}
	d.entries, d.have = nil, false
}

// evictLocked removes the least recently used listings until the cache fits, keeping
// those that are subscribed or being listed.
func (c *listCache) evictLocked() {
	for e := c.lru.Back(); e != nil && c.total > c.opts.MaxEntries; {
		prev := e.Prev()
		d := e.Value.(*dirCache)
		if d.refs == 0 && d.flight == nil {
			c.unstoreLocked(d)
			c.forgetLocked(d)
		}
		e = prev
	}
}

// dropSiteLocked forgets a site's listings after a connection failure: the backend may
// have reconnected to a server whose state moved on.
func (c *listCache) dropSiteLocked(site string) {
	for _, d := range c.dirs {
		if d.loc.Site == site && d.have {
			c.unstoreLocked(d)
			c.forgetLocked(d)
		}
	}
}

// dropSite is dropSiteLocked for callers outside the cache.
func (c *listCache) dropSite(site string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropSiteLocked(site)
}

// changed records that dir's listing changed, through the engine or as a backend
// watcher reported. A cached listing goes stale; a subscribed one is listed again
// shortly and subscribers get the delta. Otherwise subscribers hear of the change at
// once and list it themselves.
func (c *listCache) changed(dir vfs.Location) {
	c.mu.Lock()
	d, ok := c.dirs[dir]
	if ok {
		d.changes++ // a listing under way may have missed it
	}
	if !ok || !d.have {
		c.mu.Unlock()
		c.notify(dir, nil)
		return
	}
	if d.refs > 0 {
		c.scheduleLocked(d)
	}
	c.mu.Unlock()
}

// scheduleLocked lists d again after the debounce delay, so a burst of changes costs
// one listing.
func (c *listCache) scheduleLocked(d *dirCache) {
	if c.closed || d.timer != nil {
		return
	}
	if d.flight != nil {
		d.again = true
		c.nextLocked(d)
		return
	}
	d.timer = time.AfterFunc(c.debounce, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if d.timer == nil || c.closed {
			return
		}
		d.timer = nil
		c.startLocked(d, false)
	})
}

// subscribe follows dirs for change events until the returned function is called.
func (c *listCache) subscribe(dirs []vfs.Location) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, dir := range dirs {
		c.dirLocked(dir).refs++
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			for _, dir := range dirs {
				if d, ok := c.dirs[dir]; ok {
					d.refs--
					c.forgetLocked(d)
				}
			}
		})
	}
}

// pollTick is how often the poll loop looks for directories due a listing and expired
// listings to drop.
func (c *listCache) pollTick() time.Duration {
	tick := time.Minute
	for _, iv := range []time.Duration{c.opts.PollInterval, c.opts.PollIntervalAggressive} {
		if iv > 0 {
			tick = min(tick, max(iv/4, 10*time.Millisecond), time.Second)
		}
	}
	return tick
}

// pollLoop lists subscribed directories again when their policy's interval passes,
// for backends that can't report changes, and drops expired listings nobody follows.
func (c *listCache) pollLoop() {
	t := time.NewTicker(c.pollTick())
	defer t.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-t.C:
			c.poll()
		}
	}
}

func (c *listCache) poll() {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, d := range c.dirs {
		sp := c.sites[d.loc.Site]
		if d.refs == 0 && d.have && d.flight == nil && now.Sub(d.fetched) > ttl(sp.policy) {
			c.unstoreLocked(d)
			c.forgetLocked(d)
			continue
		}
		if d.refs == 0 || !d.have || d.flight != nil || d.timer != nil {
			continue
		}
		iv := c.opts.PollInterval
		if sp.policy == vfs.ListCacheAggressive {
			iv = c.opts.PollIntervalAggressive
		}
		if sp.watched || sp.policy == vfs.ListCacheNone || iv <= 0 || now.Sub(d.fetched) < iv {
			continue
		}
		c.startLocked(d, false)
	}
}

// diff returns the changes from old to cur, by name.
func diff(old, cur []vfs.Entry) *DirDelta {
	prev := make(map[string]vfs.Entry, len(old))
	for _, e := range old {
		prev[e.Name] = e
	}
	delta := &DirDelta{}
	for _, e := range cur {
		if o, ok := prev[e.Name]; !ok || !sameEntry(o, e) {
			delta.Upserts = append(delta.Upserts, e)
		}
		delete(prev, e.Name)
	}
	for name := range prev {
		delta.Removes = append(delta.Removes, name)
	}
	slices.Sort(delta.Removes)
	return delta
}

func sameEntry(a, b vfs.Entry) bool {
	return a.Path == b.Path && a.Type == b.Type && a.Size == b.Size && a.ModTime.Equal(b.ModTime) &&
		a.Mode == b.Mode && a.Target == b.Target && a.Owner == b.Owner && a.Group == b.Group &&
		a.ID == b.ID && maps.Equal(a.Meta, b.Meta)
}
