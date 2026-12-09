package mem

import (
	"context"
	"sync"

	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// NewFactory returns a registry factory for the "mem" scheme. Sites with the same host
// share a Store for the factory's lifetime, so "mem://a" opened twice sees the same files.
func NewFactory() registry.Factory {
	var mu sync.Mutex
	stores := make(map[string]*Store)
	return func(_ context.Context, cfg registry.SiteConfig, _ registry.Prompter) (vfs.FS, error) {
		mu.Lock()
		defer mu.Unlock()
		s, ok := stores[cfg.Host]
		if !ok {
			s = NewStore()
			stores[cfg.Host] = s
		}
		return s.NewFS(), nil
	}
}
