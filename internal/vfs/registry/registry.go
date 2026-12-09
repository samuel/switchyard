// Package registry maps URI schemes to backend factories and defines the site
// configuration and Prompter that factories receive.
package registry

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"samuelks.com/switchyard/internal/vfs"
)

// SiteConfig is everything a factory needs to connect. It comes from a configured site or
// from an ad-hoc location URI.
type SiteConfig struct {
	Name    string            // configured site name; "" for an ad-hoc connection
	Scheme  string            // "file", "sftp", "mem", ...
	Host    string            // without port
	Port    int               // 0 means the backend default
	User    string            // "" means the backend default
	Path    string            // base path; "" means the backend default
	Options map[string]string // backend-specific settings and option defaults
}

// Factory opens a backend instance. The Prompter answers questions such as host key
// confirmations; it may be called during Open and later, from any goroutine.
type Factory func(ctx context.Context, cfg SiteConfig, p Prompter) (vfs.FS, error)

// Registry maps schemes to factories. It is safe for concurrent use.
type Registry struct {
	mu        sync.RWMutex
	factories map[string]Factory
}

// New returns an empty registry.
func New() *Registry {
	return &Registry{factories: make(map[string]Factory)}
}

// Register adds a factory for scheme. Registering a scheme twice panics.
func (r *Registry) Register(scheme string, f Factory) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.factories[scheme]; ok {
		panic("registry: scheme registered twice: " + scheme)
	}
	r.factories[scheme] = f
}

// Open opens a backend for cfg with the factory registered for cfg.Scheme.
func (r *Registry) Open(ctx context.Context, cfg SiteConfig, p Prompter) (vfs.FS, error) {
	r.mu.RLock()
	f, ok := r.factories[cfg.Scheme]
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown scheme %q: %w", cfg.Scheme, vfs.ErrNotSupported)
	}
	return f(ctx, cfg, p)
}

// Schemes returns the registered schemes, sorted.
func (r *Registry) Schemes() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	schemes := make([]string, 0, len(r.factories))
	for s := range r.factories {
		schemes = append(schemes, s)
	}
	slices.Sort(schemes)
	return schemes
}
