// Package action defines custom backend actions: specs, requests, results, and downloads.
// A backend publishes actions by implementing Actioner on its vfs.FS, discovered with a
// type assertion like the vfs capability interfaces.
package action

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/vfs"
)

// Scope says what an action operates on.
type Scope int

// Action scopes.
const (
	ScopeEntries   Scope = iota // the selected entries
	ScopeDirectory              // the current directory
	ScopeBackend                // the backend as a whole
)

func (s Scope) String() string {
	switch s {
	case ScopeEntries:
		return "entries"
	case ScopeDirectory:
		return "directory"
	case ScopeBackend:
		return "backend"
	default:
		return fmt.Sprintf("Scope(%d)", int(s))
	}
}

// Spec describes an action.
type Spec struct {
	ID          string // "<scheme>.<name>", such as "putio.zip_download"
	Label       string
	Description string
	Scope       Scope
	MinEntries  int // for ScopeEntries
	MaxEntries  int // for ScopeEntries; 0 means unlimited
	Params      []vfs.ParamSpec
	Destructive bool // frontends confirm first
}

// Check reports whether the spec is well formed for a backend with the given scheme.
func (s Spec) Check(scheme string) error {
	name, ok := strings.CutPrefix(s.ID, scheme+".")
	if !ok || name == "" {
		return fmt.Errorf("action %q: ID must be %q followed by a name", s.ID, scheme+".")
	}
	if s.Label == "" {
		return fmt.Errorf("action %s: empty label", s.ID)
	}
	if s.MinEntries < 0 || s.MaxEntries < 0 || (s.MaxEntries > 0 && s.MaxEntries < s.MinEntries) {
		return fmt.Errorf("action %s: invalid entry bounds %d..%d", s.ID, s.MinEntries, s.MaxEntries)
	}
	seen := make(map[string]bool, len(s.Params))
	for _, p := range s.Params {
		if err := p.Check(); err != nil {
			return fmt.Errorf("action %s: %w", s.ID, err)
		}
		if seen[p.Key] {
			return fmt.Errorf("action %s: duplicate param %s", s.ID, p.Key)
		}
		seen[p.Key] = true
	}
	return nil
}

// Resolve validates req against the spec and returns req with parameter defaults filled
// in. It does not call Actioner.Applies.
func (s Spec) Resolve(req Request) (Request, error) {
	if req.ID != s.ID {
		return Request{}, fmt.Errorf("action %s: request is for %s", s.ID, req.ID)
	}
	if err := vfs.CheckPath("action", req.Dir); err != nil {
		return Request{}, err
	}
	for _, p := range req.Paths {
		if err := vfs.CheckPath("action", p); err != nil {
			return Request{}, err
		}
	}
	n := len(req.Paths)
	switch {
	case s.Scope != ScopeEntries && n > 0:
		return Request{}, fmt.Errorf("action %s: takes no entries", s.ID)
	case s.Scope == ScopeEntries && n < max(s.MinEntries, 1):
		return Request{}, fmt.Errorf("action %s: needs at least %d entries", s.ID, max(s.MinEntries, 1))
	case s.Scope == ScopeEntries && s.MaxEntries > 0 && n > s.MaxEntries:
		return Request{}, fmt.Errorf("action %s: takes at most %d entries", s.ID, s.MaxEntries)
	}
	params, err := vfs.ResolveParams(s.Params, req.Params, req.Secrets)
	if err != nil {
		return Request{}, fmt.Errorf("action %s: %w", s.ID, err)
	}
	req.Params = params
	return req, nil
}

// Actioner is implemented by backends that publish actions.
type Actioner interface {
	// Actions lists the backend's actions.
	Actions() []Spec
	// Applies reports whether action id applies to a selection, such as only files or
	// only folders.
	Applies(id string, sel []vfs.Entry) bool
	// RunAction runs an action. Callers resolve req with Spec.Resolve first. progress may
	// be nil.
	RunAction(ctx context.Context, req Request, progress ProgressFunc) (Result, error)
}

// Find returns the spec for id.
func Find(a Actioner, id string) (Spec, bool) {
	for _, s := range a.Actions() {
		if s.ID == id {
			return s, true
		}
	}
	return Spec{}, false
}

// Request asks a backend to run an action.
type Request struct {
	ID      string                  // Spec.ID
	Dir     string                  // directory the action runs in
	Paths   []string                // selected entries; empty for ScopeDirectory and ScopeBackend
	Params  map[string]string       // non-secret values
	Secrets map[string]secret.Value // values of params with Kind ParamSecret
}

// ProgressFunc reports progress of a running action. It may be called from any goroutine
// but never concurrently.
type ProgressFunc func(Progress)

// Progress is a progress report.
type Progress struct {
	Message string
	Done    int64 // -1 when unknown
	Total   int64 // -1 when unknown
}

// Report calls f if it is non-nil.
func (f ProgressFunc) Report(p Progress) {
	if f != nil {
		f(p)
	}
}

// Result is what an action returns.
type Result struct {
	Message  string
	Refresh  []string        // paths on the action's backend whose listings changed
	Download *DownloadSource // data the transfer engine should fetch to a local target
	Open     *vfs.Location   // somewhere to navigate, such as a generated archive
}

// DownloadSource is data an action makes available for download.
type DownloadSource struct {
	URL        secret.Value            // may be a signed, expiring URL
	Headers    map[string]secret.Value // request headers
	Name       string                  // suggested local file name
	Size       int64                   // -1 when unknown
	Ranged     bool                    // the server honors Range requests (enables resume)
	RenewToken string                  // token for DownloadRenewer; "" if not renewable
}

// DownloadRenewer is implemented by backends whose actions return expiring URLs. The token
// is meaningful only to the backend that issued it.
type DownloadRenewer interface {
	RenewDownload(ctx context.Context, token string) (DownloadSource, error)
}

// Supports reports whether fsys has the capability interface named name, from this
// package (Actioner, DownloadRenewer) or from vfs.
func Supports(fsys vfs.FS, name string) bool {
	switch name {
	case "Actioner":
		_, ok := vfs.As[Actioner](fsys)
		return ok
	case "DownloadRenewer":
		_, ok := vfs.As[DownloadRenewer](fsys)
		return ok
	}
	return vfs.Supports(fsys, name)
}

// CapabilityNames lists every capability interface by name, from vfs and this package.
func CapabilityNames() []string {
	return append(slices.Clone(vfs.CapabilityNames), "Actioner", "DownloadRenewer")
}
