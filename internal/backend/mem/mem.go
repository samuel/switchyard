// Package mem is an in-memory vfs backend for tests, with fault injection hooks. It
// implements every vfs capability interface plus action.Actioner, so it doubles as a
// reference backend.
//
// Several FS instances can share one Store, the way several connections to one server see
// the same files. Intermediate path components are never resolved through symlinks.
package mem

import (
	"cmp"
	"context"
	"io/fs"
	"iter"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"samuelks.com/switchyard/internal/vfs"
)

const (
	defaultFileMode fs.FileMode = 0o644
	defaultDirMode  fs.FileMode = 0o755
)

// Store holds the files that FS instances share.
type Store struct {
	mu     sync.RWMutex
	root   *node
	nextID uint64
	trash  []trashItem
	watch  watchers
	limit  int64 // capacity Usage reports; 0 means unknown
}

type node struct {
	id      uint64
	typ     vfs.EntryType
	mode    fs.FileMode // permission bits
	modTime time.Time
	data    []byte // file contents; never modified after it is set
	target  string // symlink target
	owner   string
	group   string
	kids    map[string]*node // directory children
}

type trashItem struct {
	path string
	node *node
}

// SetCapacity sets the size Usage reports, with the bytes stored counted as used. Zero,
// the default, reports the sizes as unknown.
func (s *Store) SetCapacity(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.limit = n
}

// usedLocked returns the bytes of file data in the store.
func (s *Store) usedLocked() int64 {
	var used int64
	var walk func(n *node)
	walk = func(n *node) {
		used += int64(len(n.data))
		for _, k := range n.kids {
			walk(k)
		}
	}
	walk(s.root)
	return used
}

// NewStore returns an empty store with a root directory.
func NewStore() *Store {
	s := &Store{}
	s.root = s.newNode(vfs.TypeDir, defaultDirMode)
	return s
}

// NewFS returns a new FS instance on the store.
func (s *Store) NewFS() *FS {
	return &FS{store: s}
}

// Trashed returns the original paths of trashed items, oldest first.
func (s *Store) Trashed() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	paths := make([]string, len(s.trash))
	for i, t := range s.trash {
		paths[i] = t.path
	}
	return paths
}

// newNode allocates a node. The caller holds s.mu for writing, or owns s exclusively.
func (s *Store) newNode(typ vfs.EntryType, mode fs.FileMode) *node {
	s.nextID++
	n := &node{id: s.nextID, typ: typ, mode: mode.Perm(), modTime: time.Now()}
	if typ == vfs.TypeDir {
		n.kids = make(map[string]*node)
	}
	return n
}

// lookup returns the node at clean path p, or a bare sentinel error. The caller holds
// s.mu.
func (s *Store) lookup(p string) (*node, error) {
	n := s.root
	if p == "/" {
		return n, nil
	}
	for name := range strings.SplitSeq(p[1:], "/") {
		if n.typ != vfs.TypeDir {
			return nil, vfs.ErrNotDir
		}
		child, ok := n.kids[name]
		if !ok {
			return nil, vfs.ErrNotExist
		}
		n = child
	}
	return n, nil
}

// lookupParent returns the directory containing p and p's name, or a bare sentinel error.
// The caller holds s.mu.
func (s *Store) lookupParent(p string) (*node, string, error) {
	if p == "/" {
		return nil, "", vfs.ErrInvalid
	}
	dir, name := vfs.Split(p)
	parent, err := s.lookup(dir)
	if err != nil {
		return nil, "", err
	}
	if parent.typ != vfs.TypeDir {
		return nil, "", vfs.ErrNotDir
	}
	return parent, name, nil
}

func (n *node) entry(p string) vfs.Entry {
	e := vfs.Entry{
		Name:    vfs.Base(p),
		Path:    p,
		Type:    n.typ,
		ModTime: n.modTime,
		Mode:    n.mode,
		Target:  n.target,
		Owner:   n.owner,
		Group:   n.group,
		ID:      strconv.FormatUint(n.id, 10),
	}
	switch n.typ {
	case vfs.TypeDir:
		e.Mode |= fs.ModeDir
	case vfs.TypeSymlink:
		e.Mode |= fs.ModeSymlink
		e.Size = int64(len(n.target))
	default:
		e.Size = int64(len(n.data))
	}
	return e
}

// FS is a backend instance on a Store. It is safe for concurrent use.
type FS struct {
	store  *Store
	closed atomic.Bool
	faults atomic.Pointer[Faults]
}

// New returns an FS on a new, empty store.
func New() *FS {
	return NewStore().NewFS()
}

// Store returns the store the FS operates on.
func (f *FS) Store() *Store {
	return f.store
}

// Info implements vfs.FS.
func (f *FS) Info() vfs.Info {
	return vfs.Info{
		Scheme: "mem",
		Name:   "memory",
		Home:   "/",
		Caps: vfs.Caps{
			ListCache:        vfs.ListCacheNone,
			PreservesModTime: true,
			AtomicRename:     true,
			OpenOffset:       true,
			CreateOffset:     true,
		},
	}
}

// begin runs the checks every operation starts with: closed instance, path validity,
// context, and injected faults.
func (f *FS) begin(ctx context.Context, op string, paths ...string) error {
	if f.closed.Load() {
		return vfs.PathError(op, first(paths), vfs.ErrClosed)
	}
	for _, p := range paths {
		if err := vfs.CheckPath(op, p); err != nil {
			return err
		}
	}
	return f.fault(ctx, op, first(paths), 0)
}

func first(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	return paths[0]
}

// Stat implements vfs.FS.
func (f *FS) Stat(ctx context.Context, p string) (vfs.Entry, error) {
	if err := f.begin(ctx, "stat", p); err != nil {
		return vfs.Entry{}, err
	}
	f.store.mu.RLock()
	defer f.store.mu.RUnlock()
	n, err := f.store.lookup(p)
	if err != nil {
		return vfs.Entry{}, vfs.PathError("stat", p, err)
	}
	return n.entry(p), nil
}

// List implements vfs.FS. It takes a snapshot of the directory, then yields from it.
func (f *FS) List(ctx context.Context, p string) iter.Seq2[vfs.Entry, error] {
	return func(yield func(vfs.Entry, error) bool) {
		if err := f.begin(ctx, "list", p); err != nil {
			yield(vfs.Entry{}, err)
			return
		}
		entries, err := f.snapshot(p)
		if err != nil {
			yield(vfs.Entry{}, err)
			return
		}
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				yield(vfs.Entry{}, vfs.PathError("list", p, err))
				return
			}
			if !yield(e, nil) {
				return
			}
		}
	}
}

func (f *FS) snapshot(p string) ([]vfs.Entry, error) {
	f.store.mu.RLock()
	defer f.store.mu.RUnlock()
	n, err := f.store.lookup(p)
	if err != nil {
		return nil, vfs.PathError("list", p, err)
	}
	if n.typ != vfs.TypeDir {
		return nil, vfs.PathError("list", p, vfs.ErrNotDir)
	}
	entries := make([]vfs.Entry, 0, len(n.kids))
	for name, child := range n.kids {
		entries = append(entries, child.entry(vfs.Join(p, name)))
	}
	slices.SortFunc(entries, func(a, b vfs.Entry) int { return cmp.Compare(a.Name, b.Name) })
	return entries, nil
}

// mkdir does the work of its exported counterpart.FS.
func (f *FS) mkdir(ctx context.Context, p string) error {
	if err := f.begin(ctx, "mkdir", p); err != nil {
		return err
	}
	s := f.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if p == "/" {
		return vfs.PathError("mkdir", p, vfs.ErrExist)
	}
	parent, name, err := s.lookupParent(p)
	if err != nil {
		return vfs.PathError("mkdir", p, err)
	}
	if _, ok := parent.kids[name]; ok {
		return vfs.PathError("mkdir", p, vfs.ErrExist)
	}
	parent.kids[name] = s.newNode(vfs.TypeDir, defaultDirMode)
	return nil
}

// remove does the work of its exported counterpart.FS.
func (f *FS) remove(ctx context.Context, p string) error {
	if err := f.begin(ctx, "remove", p); err != nil {
		return err
	}
	s := f.store
	s.mu.Lock()
	defer s.mu.Unlock()
	parent, name, err := s.lookupParent(p)
	if err != nil {
		return vfs.PathError("remove", p, err)
	}
	n, ok := parent.kids[name]
	if !ok {
		return vfs.PathError("remove", p, vfs.ErrNotExist)
	}
	if n.typ == vfs.TypeDir && len(n.kids) > 0 {
		return vfs.PathError("remove", p, vfs.ErrNotEmpty)
	}
	delete(parent.kids, name)
	return nil
}

// Close implements vfs.FS. The store and other instances on it are unaffected.
func (f *FS) Close() error {
	f.closed.Store(true)
	return nil
}
