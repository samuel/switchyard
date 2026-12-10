package core

import (
	"context"
	"errors"

	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/vfs"
)

// SiteStore returns the store of configured sites, or nil when the session has none.
func (s *Session) SiteStore() SiteStore { return s.opts.Sites }

// TestSite connects to the configured site name and lists its base path, returning the
// number of entries.
func (s *Session) TestSite(ctx context.Context, name string) (int, error) {
	if s.opts.Sites == nil {
		return 0, errors.New("no site store")
	}
	sites, err := s.opts.Sites.Sites()
	if err != nil {
		return 0, err
	}
	site, ok := sites[name]
	if !ok {
		return 0, vfs.PathError("test", name, vfs.ErrNotExist)
	}
	base := "/"
	if site.Path != "" {
		base = vfs.Clean(site.Path)
	}
	l, err := s.eng.List(ctx, vfs.Location{Site: name, Path: base}, engine.ListOptions{Trigger: engine.ListExplicit})
	return len(l.Entries), err
}
