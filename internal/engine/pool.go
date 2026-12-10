package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// pool keeps backend instances per site. A site gets one instance at first; more open,
// up to the site's limit, when every instance is in use.
type pool struct {
	reg      *registry.Registry
	resolve  SiteResolver
	prompter registry.Prompter
	perSite  int
	notify   func(vfs.Location) // directory changes made through pooled instances
	lost     func(site string)  // a pooled instance's operation failed with ErrConnection

	mu     sync.Mutex
	sites  map[string]*sitePool
	closed bool
}

type sitePool struct {
	cfg     registry.SiteConfig
	conns   []*conn
	opening int
	limit   int        // 0 until the first instance reports its caps
	changed *sync.Cond // an open finished
}

type conn struct {
	fs    vfs.FS
	users int
}

func newPool(reg *registry.Registry, resolve SiteResolver, prompter registry.Prompter, perSite int) *pool {
	return &pool{reg: reg, resolve: resolve, prompter: prompter, perSite: perSite, sites: make(map[string]*sitePool)}
}

// Acquire implements transfer.Conns.
func (p *pool) Acquire(ctx context.Context, site string) (vfs.FS, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, nil, ErrClosed
	}
	sp, ok := p.sites[site]
	if !ok {
		cfg, err := p.resolve(site)
		if err != nil {
			return nil, nil, err
		}
		sp = &sitePool{cfg: cfg, changed: sync.NewCond(&p.mu)}
		p.sites[site] = sp
	}
	for {
		var least *conn
		for _, c := range sp.conns {
			if least == nil || c.users < least.users {
				least = c
			}
		}
		limit := sp.limit
		if limit == 0 {
			limit = 1 // learn the backend's limit from the first instance
		}
		room := len(sp.conns)+sp.opening < limit
		if least != nil && (least.users == 0 || !room) {
			least.users++
			return least.fs, p.releaser(least), nil
		}
		if room {
			sp.opening++
			p.mu.Unlock()
			fsys, err := p.reg.Open(ctx, sp.cfg, p.prompter)
			p.mu.Lock()
			sp.opening--
			sp.changed.Broadcast()
			if err != nil {
				return nil, nil, fmt.Errorf("connect to %s: %w", site, err)
			}
			if p.closed {
				fsys.Close() // the pool is gone; nothing to report to
				return nil, nil, ErrClosed
			}
			if sp.limit == 0 {
				sp.limit = p.perSite
				if m := fsys.Info().Caps.MaxConns; m > 0 {
					sp.limit = min(sp.limit, m)
				}
			}
			fsys = &notifyFS{FS: fsys, site: site, notify: p.notify, lost: p.lost}
			c := &conn{fs: fsys, users: 1}
			sp.conns = append(sp.conns, c)
			return fsys, p.releaser(c), nil
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		// The first instance is still opening.
		sp.changed.Wait()
		if p.closed {
			return nil, nil, ErrClosed
		}
	}
}

func (p *pool) releaser(c *conn) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			c.users--
			p.mu.Unlock()
		})
	}
}

// fs returns a shared instance for site without holding it.
func (p *pool) fs(ctx context.Context, site string) (vfs.FS, error) {
	fsys, release, err := p.Acquire(ctx, site)
	if err != nil {
		return nil, err
	}
	release()
	return fsys, nil
}

// conns returns how many instances site has open.
func (p *pool) conns(site string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if sp, ok := p.sites[site]; ok {
		return len(sp.conns)
	}
	return 0
}

func (p *pool) close() error {
	p.mu.Lock()
	p.closed = true
	var all []vfs.FS
	for _, sp := range p.sites {
		for _, c := range sp.conns {
			all = append(all, c.fs)
		}
		sp.conns = nil
		sp.changed.Broadcast()
	}
	p.mu.Unlock()
	var errs []error
	for _, f := range slices.Backward(all) {
		if err := f.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
