package engine

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// policyFS is a mem backend with a listing cache policy and, unless watched, no
// change watcher, like an SFTP server.
type policyFS struct {
	*mem.FS
	policy  vfs.ListCachePolicy
	watched bool
}

func (p policyFS) Info() vfs.Info {
	info := p.FS.Info()
	info.Caps.ListCache = p.policy
	return info
}

func (p policyFS) Supports(name string) bool {
	return name != "Watcher" || p.watched
}

func (p policyFS) CanCopyFrom(src vfs.FS) bool {
	if s, ok := src.(policyFS); ok {
		src = s.FS
	}
	return p.FS.CanCopyFrom(src)
}

func (p policyFS) CopyFrom(ctx context.Context, src vfs.FS, from, to string) error {
	if s, ok := src.(policyFS); ok {
		src = s.FS
	}
	return p.FS.CopyFrom(ctx, src, from, to)
}

// clock is a settable time.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// cacheEnv is an engine whose sites are mem stores: "def" with the default policy,
// "agg" aggressive, "none" uncached, and "watched" default with a watcher.
type cacheEnv struct {
	t      *testing.T
	e      *Engine
	clock  *clock
	stores map[string]*mem.Store
	lists  atomic.Int64                  // backend listings
	block  atomic.Pointer[chan struct{}] // blocks backend listings until closed
	fail   atomic.Pointer[error]
}

func newCacheEnv(t *testing.T, opts CacheOptions) *cacheEnv {
	t.Helper()
	c := &cacheEnv{t: t, clock: &clock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}, stores: map[string]*mem.Store{}}
	policies := map[string]vfs.ListCachePolicy{
		"def": vfs.ListCacheDefault, "agg": vfs.ListCacheAggressive, "none": vfs.ListCacheNone, "watched": vfs.ListCacheDefault,
	}
	for name := range policies {
		c.stores[name] = mem.NewStore()
	}
	reg := registry.New()
	reg.Register("c", func(_ context.Context, cfg registry.SiteConfig, _ registry.Prompter) (vfs.FS, error) {
		fsys := c.stores[cfg.Name].NewFS()
		fsys.SetFaults(mem.Faults{Inject: func(op, _ string, _ int64) error {
			if op != "list" {
				return nil
			}
			c.lists.Add(1)
			if b := c.block.Load(); b != nil {
				<-*b
			}
			if err := c.fail.Load(); err != nil {
				return *err
			}
			return nil
		}})
		return policyFS{FS: fsys, policy: policies[cfg.Name], watched: cfg.Name == "watched"}, nil
	})
	sites := map[string]registry.SiteConfig{}
	for name := range policies {
		sites[name] = registry.SiteConfig{Name: name, Scheme: "c"}
	}
	opts.now = c.clock.Now
	opts.debounce = 5 * time.Millisecond
	if opts.PollInterval == 0 {
		opts.PollInterval = -1
	}
	c.e = New(Options{Registry: reg, Resolve: Sites(sites), Cache: opts, Transfer: transfer.Options{RetryDelay: time.Millisecond}})
	t.Cleanup(func() {
		if err := c.e.Close(); err != nil {
			t.Error(err)
		}
	})
	return c
}

func (c *cacheEnv) fs(site string) vfs.FS {
	c.t.Helper()
	fsys, err := c.e.FS(c.t.Context(), site)
	if err != nil {
		c.t.Fatal(err)
	}
	return fsys
}

// outside writes a file without the engine knowing, creating its parents.
func (c *cacheEnv) outside(site, p string) {
	c.t.Helper()
	fsys := c.stores[site].NewFS()
	var dir string
	for part := range strings.SplitSeq(strings.TrimPrefix(vfs.Dir(p), "/"), "/") {
		if part == "" {
			continue
		}
		dir += "/" + part
		if err := fsys.Mkdir(c.t.Context(), dir); err != nil && !errors.Is(err, vfs.ErrExist) {
			c.t.Fatal(err)
		}
	}
	w, err := fsys.Create(c.t.Context(), p, vfs.CreateOptions{})
	if err != nil {
		c.t.Fatal(err)
	}
	if _, err := io.WriteString(w, "x"); err != nil {
		c.t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		c.t.Fatal(err)
	}
}

func (c *cacheEnv) list(site, p string, trigger ListTrigger) Listing {
	c.t.Helper()
	l, err := c.e.List(c.t.Context(), vfs.Location{Site: site, Path: p}, ListOptions{Trigger: trigger})
	if err != nil {
		c.t.Fatalf("list %s:%s: %v", site, p, err)
	}
	return l
}

func names(l Listing) string {
	var out []string
	for _, e := range l.Entries {
		out = append(out, e.Name)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// subscribe follows dir and returns its change events.
func (c *cacheEnv) subscribe(dir vfs.Location) <-chan Event {
	c.t.Helper()
	ctx, cancel := context.WithCancel(c.t.Context())
	ch := make(chan Event, 100)
	ready := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev, err := range c.e.Subscribe(ctx, EventFilter{Dirs: []vfs.Location{dir}, NoJobs: true}) {
			if err != nil {
				return
			}
			if ev.Ready {
				close(ready)
			}
			if ev.DirChanged != nil {
				ch <- ev
			}
		}
	}()
	<-ready
	c.t.Cleanup(func() {
		cancel()
		<-done
	})
	return ch
}

func waitEvent(t *testing.T, ch <-chan Event) Event {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(10 * time.Second):
		t.Fatal("no directory event")
		return Event{}
	}
}

// waitLists waits until the backend has listed n times in all.
func (c *cacheEnv) waitLists(n int64) {
	c.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for c.lists.Load() < n {
		if time.Now().After(deadline) {
			c.t.Fatalf("backend listed %d times, want %d", c.lists.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestListCacheRevalidates(t *testing.T) {
	c := newCacheEnv(t, CacheOptions{})
	c.outside("def", "/a")
	dir := vfs.Location{Site: "def", Path: "/"}
	events := c.subscribe(dir)

	l := c.list("def", "/", ListOpen)
	if l.Cached || l.Version != 1 || names(l) != "a" {
		t.Fatalf("first listing = %+v", l)
	}
	// Opening again answers from the cache and revalidates; an outside change arrives
	// as a delta.
	c.outside("def", "/b")
	l = c.list("def", "/", ListOpen)
	if !l.Cached || !l.Revalidating || names(l) != "a" {
		t.Fatalf("second listing = %+v", l)
	}
	ev := waitEvent(t, events)
	d := ev.DirDelta
	if *ev.DirChanged != dir || d == nil || d.From != 1 || d.To != 2 || len(d.Upserts) != 1 || d.Upserts[0].Name != "b" || len(d.Removes) != 0 {
		t.Fatalf("event = %+v, delta %+v", ev, d)
	}
	if l := c.list("def", "/", ListEvent); !l.Cached || l.Version != 2 || names(l) != "a b" {
		t.Errorf("after the delta = %+v", l)
	}
	// A revalidation that finds nothing new says so with an empty delta.
	c.list("def", "/", ListOpen)
	ev = waitEvent(t, events)
	if d := ev.DirDelta; d == nil || d.From != 2 || d.To != 2 || len(d.Upserts)+len(d.Removes) != 0 {
		t.Errorf("unchanged revalidation = %+v", d)
	}

	// A caller can wait for the revalidation it started instead of an event.
	block := make(chan struct{})
	c.block.Store(&block)
	c.outside("def", "/c")
	l = c.list("def", "/", ListOpen)
	if !l.Revalidating || names(l) != "a b" {
		t.Fatalf("listing = %+v", l)
	}
	awaited := make(chan Listing)
	go func() {
		l, err := c.e.List(t.Context(), dir, ListOptions{Trigger: ListAwait, Since: l.Version})
		if err != nil {
			t.Error(err)
		}
		awaited <- l
	}()
	time.Sleep(10 * time.Millisecond) // usually joins the revalidation
	close(block)
	c.block.Store(nil)
	// It may also arrive after the revalidation ended and find version 3 cached.
	if l := <-awaited; l.Unchanged || l.Version != 3 || names(l) != "a b c" {
		t.Errorf("awaited listing = %+v", l)
	}
	// With nothing under way it answers from the cache, leaving out what the caller has.
	if l := c.list("def", "/", ListAwait); !l.Cached || l.Version != 3 {
		t.Errorf("await with nothing under way = %+v", l)
	}
	l, err := c.e.List(t.Context(), dir, ListOptions{Trigger: ListAwait, Since: 3})
	if err != nil || !l.Unchanged || l.Entries != nil {
		t.Errorf("since the current version = %+v, %v", l, err)
	}
}

func TestListCacheWriteThrough(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		setup  []string
		change func(t *testing.T, fsys vfs.FS)
		want   string
	}{
		{"create", nil, func(t *testing.T, fsys vfs.FS) {
			w, err := fsys.Create(ctx, "/new", vfs.CreateOptions{})
			if err == nil {
				err = w.Close()
			}
			check(t, err)
		}, "f new"},
		{"mkdir", nil, func(t *testing.T, fsys vfs.FS) { check(t, fsys.Mkdir(ctx, "/d")) }, "d f"},
		{"remove", nil, func(t *testing.T, fsys vfs.FS) { check(t, fsys.Remove(ctx, "/f")) }, ""},
		{"rename", nil, func(t *testing.T, fsys vfs.FS) {
			r, _ := vfs.As[vfs.Renamer](fsys)
			check(t, r.Rename(ctx, "/f", "/g", vfs.RenameOptions{}))
		}, "g"},
		{"rename out", []string{"/sub/x"}, func(t *testing.T, fsys vfs.FS) {
			r, _ := vfs.As[vfs.Renamer](fsys)
			check(t, r.Rename(ctx, "/sub/x", "/x", vfs.RenameOptions{}))
		}, "f sub x"},
		{"copy", nil, func(t *testing.T, fsys vfs.FS) {
			cp, _ := vfs.As[vfs.Copier](fsys)
			check(t, cp.CopyFrom(ctx, fsys, "/f", "/copy"))
		}, "copy f"},
		{"remove all", []string{"/sub/x"}, func(t *testing.T, fsys vfs.FS) {
			ra, _ := vfs.As[vfs.RemoveAller](fsys)
			check(t, ra.RemoveAll(ctx, "/sub"))
		}, "f"},
		{"trash", nil, func(t *testing.T, fsys vfs.FS) {
			tr, _ := vfs.As[vfs.Trasher](fsys)
			check(t, tr.Trash(ctx, "/f"))
		}, ""},
		{"chmod", nil, func(t *testing.T, fsys vfs.FS) {
			ch, _ := vfs.As[vfs.Chmoder](fsys)
			check(t, ch.Chmod(ctx, "/f", 0o600))
		}, "f"},
		{"chtimes", nil, func(t *testing.T, fsys vfs.FS) {
			ch, _ := vfs.As[vfs.Chtimeser](fsys)
			check(t, ch.Chtimes(ctx, "/f", time.Unix(1, 0)))
		}, "f"},
		{"symlink", nil, func(t *testing.T, fsys vfs.FS) {
			s, _ := vfs.As[vfs.Symlinker](fsys)
			check(t, s.Symlink(ctx, "f", "/link"))
		}, "f link"},
		{"action refresh", nil, func(t *testing.T, fsys vfs.FS) {
			a, _ := vfs.As[action.Actioner](fsys)
			_, err := a.RunAction(ctx, action.Request{ID: mem.ActionTouch, Dir: "/", Paths: []string{"/f"}}, nil)
			check(t, err)
		}, "f"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, subscribed := range []bool{false, true} {
				c := newCacheEnv(t, CacheOptions{})
				c.outside("def", "/f")
				for _, p := range tc.setup {
					c.outside("def", p)
				}
				root := vfs.Location{Site: "def", Path: "/"}
				var events <-chan Event
				if subscribed {
					events = c.subscribe(root)
				}
				before := c.list("def", "/", ListOpen)
				tc.change(t, c.fs("def"))
				if subscribed {
					ev := waitEvent(t, events)
					if ev.DirDelta == nil {
						t.Fatalf("subscribed: no delta in %+v", ev)
					}
				}
				// The change made the cached listing stale: it isn't served as is.
				l := c.list("def", "/", ListEvent)
				if names(l) != tc.want {
					t.Errorf("subscribed %v: listing after the change = %q, want %q", subscribed, names(l), tc.want)
				}
				if tc.want == names(before) && (tc.name == "chmod" || tc.name == "chtimes" || tc.name == "action refresh") {
					if l.Version == before.Version {
						t.Errorf("subscribed %v: version %d unchanged after an attribute change", subscribed, l.Version)
					}
				}
			}
		})
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestListCacheSharesListings(t *testing.T) {
	c := newCacheEnv(t, CacheOptions{})
	c.outside("def", "/a")
	block := make(chan struct{})
	c.block.Store(&block)
	const callers = 8
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			if l := c.list("def", "/", ListOpen); names(l) != "a" {
				t.Errorf("listing = %q", names(l))
			}
		})
	}
	c.waitLists(1)
	time.Sleep(20 * time.Millisecond) // let every caller join
	close(block)
	wg.Wait()
	c.block.Store(nil)
	if n := c.lists.Load(); n != 1 {
		t.Errorf("%d callers listed %d times, want once", callers, n)
	}

	// An explicit refresh doesn't settle for a listing that started before it.
	block = make(chan struct{})
	c.block.Store(&block)
	c.lists.Store(0)
	c.list("def", "/", ListOpen) // starts a revalidation, which blocks
	c.waitLists(1)
	done := make(chan Listing)
	go func() { done <- c.list("def", "/", ListExplicit) }()
	time.Sleep(20 * time.Millisecond)
	c.outside("def", "/b")
	close(block)
	l := <-done
	c.block.Store(nil)
	if l.Cached || names(l) != "a b" || c.lists.Load() != 2 {
		t.Errorf("explicit refresh = %+v after %d listings", l, c.lists.Load())
	}
}

func TestListCacheTriggers(t *testing.T) {
	c := newCacheEnv(t, CacheOptions{})
	for _, site := range []string{"def", "agg", "none"} {
		c.outside(site, "/a")
		c.list(site, "/", ListOpen)
	}
	c.waitLists(3)
	for _, tc := range []struct {
		site     string
		age      time.Duration
		trigger  ListTrigger
		cached   bool
		listings int64 // backend listings it causes
	}{
		{"def", 0, ListOpen, true, 1},
		{"def", 0, ListEvent, true, 0},
		{"def", 5 * time.Second, ListFocus, true, 0},
		{"def", 11 * time.Second, ListFocus, true, 1},
		{"def", 0, ListExplicit, false, 1},
		{"agg", 30 * time.Second, ListOpen, true, 0},
		{"agg", 61 * time.Second, ListOpen, true, 1},
		{"agg", 30 * time.Second, ListFocus, true, 0},
		{"agg", 61 * time.Second, ListFocus, true, 1},
		{"agg", 31 * time.Minute, ListEvent, false, 1}, // past the TTL
		{"none", 0, ListOpen, false, 1},
		{"none", 0, ListEvent, false, 1},
	} {
		// Bring the listing up to date, then age it.
		c.list(tc.site, "/", ListExplicit)
		c.clock.advance(tc.age)
		before := c.lists.Load()
		l := c.list(tc.site, "/", tc.trigger)
		if l.Cached != tc.cached {
			t.Errorf("%s %v at %v: cached %v, want %v", tc.site, tc.trigger, tc.age, l.Cached, tc.cached)
		}
		c.waitLists(before + tc.listings)
		time.Sleep(10 * time.Millisecond)
		if got := c.lists.Load() - before; got != tc.listings {
			t.Errorf("%s %v at %v: %d listings, want %d", tc.site, tc.trigger, tc.age, got, tc.listings)
		}
		if tc.site == "none" && l.Version != 0 {
			t.Errorf("uncached listing has version %d", l.Version)
		}
	}
}

func TestListCachePolls(t *testing.T) {
	c := newCacheEnv(t, CacheOptions{PollInterval: 30 * time.Second, PollIntervalAggressive: 0})
	for _, site := range []string{"def", "agg", "watched"} {
		c.outside(site, "/a")
		c.subscribe(vfs.Location{Site: site, Path: "/"})
		c.list(site, "/", ListExplicit)
	}
	c.outside("def", "/sub/x")
	c.list("def", "/sub", ListExplicit) // not subscribed
	before := c.lists.Load()
	c.clock.advance(31 * time.Second)
	c.waitLists(before + 1)
	time.Sleep(100 * time.Millisecond) // several poll ticks
	if got := c.lists.Load() - before; got != 1 {
		t.Errorf("poll listed %d directories, want only def:/", got)
	}
	if l := c.list("def", "/", ListEvent); l.Fetched != c.clock.Now() {
		t.Errorf("def:/ fetched %v, want the poll's time", l.Fetched)
	}
}

func TestListCacheBounds(t *testing.T) {
	c := newCacheEnv(t, CacheOptions{MaxEntries: 4})
	for _, d := range []string{"/one", "/two", "/three"} {
		c.outside("def", d+"/a")
		c.outside("def", d+"/b")
	}
	c.subscribe(vfs.Location{Site: "def", Path: "/one"})
	for _, d := range []string{"/one", "/two", "/three"} {
		c.list("def", d, ListExplicit)
	}
	// Two entries each against a limit of four: /two, the oldest unsubscribed listing,
	// is gone, and the subscribed /one stays.
	if l := c.list("def", "/one", ListEvent); !l.Cached {
		t.Error("the subscribed listing was evicted")
	}
	if l := c.list("def", "/three", ListEvent); !l.Cached {
		t.Error("the newest listing was evicted")
	}
	if l := c.list("def", "/two", ListEvent); l.Cached {
		t.Error("the oldest listing is still cached")
	}
}

func TestListCacheExpires(t *testing.T) {
	// Polls are due an hour after a listing; the loop ticks every 10ms.
	c := newCacheEnv(t, CacheOptions{PollInterval: time.Hour, PollIntervalAggressive: 40 * time.Millisecond})
	c.outside("def", "/one/a")
	c.outside("def", "/two/a")
	c.subscribe(vfs.Location{Site: "def", Path: "/one"})
	c.list("def", "/one", ListExplicit)
	c.list("def", "/two", ListExplicit)
	c.clock.advance(6 * time.Minute)
	// The followed listing is shown while it refreshes; the other is dropped.
	if l := c.list("def", "/one", ListEvent); !l.Cached || !l.Revalidating {
		t.Errorf("followed listing past the TTL = %+v", l)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.e.cache.mu.Lock()
		_, kept := c.e.cache.dirs[vfs.Location{Site: "def", Path: "/two"}]
		c.e.cache.mu.Unlock()
		if !kept {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expired listing not dropped")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestListCacheFailures(t *testing.T) {
	c := newCacheEnv(t, CacheOptions{})
	c.outside("def", "/d/a")
	c.list("def", "/", ListExplicit)
	c.list("def", "/d", ListExplicit)

	// A failed listing keeps the complete one.
	failure := vfs.ErrPermission
	c.fail.Store(&failure)
	if _, err := c.e.List(t.Context(), vfs.Location{Site: "def", Path: "/d"}, ListOptions{Trigger: ListExplicit}); !errors.Is(err, vfs.ErrPermission) {
		t.Fatalf("failing listing: %v", err)
	}
	c.fail.Store(nil)
	if l := c.list("def", "/d", ListEvent); !l.Cached || names(l) != "a" {
		t.Errorf("after a failed listing = %+v", l)
	}

	// A connection failure drops every listing of the site.
	failure = vfs.ErrConnection
	c.fail.Store(&failure)
	if _, err := c.e.List(t.Context(), vfs.Location{Site: "def", Path: "/d"}, ListOptions{Trigger: ListExplicit}); !errors.Is(err, vfs.ErrConnection) {
		t.Fatalf("failing listing: %v", err)
	}
	c.fail.Store(nil)
	for _, p := range []string{"/", "/d"} {
		if l := c.list("def", p, ListEvent); l.Cached {
			t.Errorf("%s still cached after a connection failure", p)
		}
	}

	// A failed first listing isn't cached either.
	c.fail.Store(&failure)
	if _, err := c.e.List(t.Context(), vfs.Location{Site: "def", Path: "/e"}, ListOptions{}); err == nil {
		t.Fatal("listing succeeded")
	}
	c.fail.Store(nil)

	// A subscribed directory that disappears is reported without a delta.
	events := c.subscribe(vfs.Location{Site: "def", Path: "/d"})
	if err := c.stores["def"].NewFS().Remove(t.Context(), "/d/a"); err != nil {
		t.Fatal(err)
	}
	if err := c.stores["def"].NewFS().Remove(t.Context(), "/d"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.e.List(t.Context(), vfs.Location{Site: "def", Path: "/d"}, ListOptions{Trigger: ListExplicit}); !errors.Is(err, vfs.ErrNotExist) {
		t.Fatalf("listing a removed directory: %v", err)
	}
	ev := waitEvent(t, events)
	for ev.DirDelta != nil {
		ev = waitEvent(t, events)
	}
}
