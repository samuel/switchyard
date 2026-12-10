package sftp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"iter"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"samuelks.com/switchyard/internal/vfs"
)

// connector opens SFTP sessions to one server as one user.
type connector interface {
	// session opens a new SFTP session.
	session(ctx context.Context) (io.ReadWriteCloser, error)
	// server identifies the server and user: instances with the same server can copy
	// between each other server-side.
	server() string
	// release is called once, when the FS closes.
	release()
}

// FS is an SFTP server. It is safe for concurrent use: requests are pipelined on one
// session, which is reopened if the connection drops.
type FS struct {
	conn  connector
	info  vfs.Info
	exts  map[string]string // the server's extensions, from the first session
	names *idNames
	sem   chan struct{} // held while opening a session

	mu     sync.Mutex
	cl     *client
	closed bool
}

var _ vfs.FS = (*FS)(nil)

// newFS connects and returns the FS. home is the initial directory; "" means the
// server's starting directory.
func newFS(ctx context.Context, conn connector, name, home string) (*FS, error) {
	f := &FS{conn: conn, names: newIDNames(), sem: make(chan struct{}, 1)}
	c, err := f.client(ctx)
	if err != nil {
		conn.release()
		return nil, err
	}
	f.exts = maps.Clone(c.exts)
	if home == "" {
		if home, err = c.realpath(ctx, "."); err != nil {
			f.Close()
			return nil, err
		}
		if vfs.CheckPath("home", home) != nil {
			home = "/"
		}
	}
	f.info = vfs.Info{
		Scheme: "sftp",
		Name:   name,
		Home:   home,
		Caps: vfs.Caps{
			// OpenSSH allows 10 sessions per connection by default.
			MaxConns:         8,
			ListCache:        vfs.ListCacheDefault,
			PreservesModTime: true,
			AtomicRename:     f.has("posix-rename@openssh.com"),
			OpenOffset:       true,
			CreateOffset:     true,
		},
	}
	return f, nil
}

// Info implements vfs.FS.
func (f *FS) Info() vfs.Info { return f.info }

func (f *FS) has(ext string) bool {
	_, ok := f.exts[ext]
	return ok
}

// client returns the session, opening a new one if the last one failed.
func (f *FS) client(ctx context.Context) (*client, error) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil, vfs.ErrClosed
	}
	if c := f.cl; c != nil && c.alive() {
		f.mu.Unlock()
		return c, nil
	}
	f.mu.Unlock()

	select {
	case f.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-f.sem }()
	f.mu.Lock()
	old := f.cl
	switch {
	case f.closed:
		f.mu.Unlock()
		return nil, vfs.ErrClosed
	case old != nil && old.alive():
		f.mu.Unlock()
		return old, nil
	}
	f.cl = nil
	f.mu.Unlock()
	if old != nil {
		old.close()
	}
	rw, err := f.conn.session(ctx)
	if err != nil {
		return nil, err
	}
	c, err := newClient(ctx, rw)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		c.close()
		return nil, vfs.ErrClosed
	}
	f.cl = c
	return c, nil
}

// begin runs the checks every operation starts with and returns the session.
func (f *FS) begin(ctx context.Context, op string, paths ...string) (*client, error) {
	var p string
	if len(paths) > 0 {
		p = paths[0]
	}
	f.mu.Lock()
	closed := f.closed
	f.mu.Unlock()
	if closed {
		return nil, vfs.PathError(op, p, vfs.ErrClosed)
	}
	for _, p := range paths {
		if err := vfs.CheckPath(op, p); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, vfs.PathError(op, p, err)
	}
	c, err := f.client(ctx)
	if err != nil {
		return nil, vfs.PathError(op, p, err)
	}
	return c, nil
}

// fail wraps an error from a request on p.
func fail(ctx context.Context, op, p string, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		err = cerr
	}
	return vfs.PathError(op, p, err)
}

// explain turns a FAILURE status for op on p into the sentinel the paths show: ErrExist
// if exist is set and p exists, and ErrNotDir or ErrNotExist when p's parent isn't a
// directory. OpenSSH reports most errno values as FAILURE.
func explain(ctx context.Context, c *client, op, p string, err error, exist bool) error {
	if !isFailure(err) || ctx.Err() != nil {
		return fail(ctx, op, p, err)
	}
	if exist {
		if _, lerr := c.lstat(ctx, p); lerr == nil {
			return vfs.PathError(op, p, vfs.ErrExist)
		}
	}
	if parent := vfs.Dir(p); parent != p {
		a, serr := c.stat(ctx, parent)
		switch {
		case serr == nil && a.flags&attrPermissions != 0 && a.perm&sIFMT != sIFDIR:
			return vfs.PathError(op, p, vfs.ErrNotDir)
		case errors.Is(serr, vfs.ErrNotExist) || isFailure(serr):
			return vfs.PathError(op, p, vfs.ErrNotExist)
		}
	}
	return fail(ctx, op, p, err)
}

func isDir(a attrs) bool { return a.flags&attrPermissions != 0 && a.perm&sIFMT == sIFDIR }

// isRegular reports whether a describes a regular file; without permissions, assume so.
func isRegular(a attrs) bool { return a.flags&attrPermissions == 0 || a.perm&sIFMT == sIFREG }

// Stat implements vfs.FS.
func (f *FS) Stat(ctx context.Context, p string) (vfs.Entry, error) {
	c, err := f.begin(ctx, "stat", p)
	if err != nil {
		return vfs.Entry{}, err
	}
	a, err := c.lstat(ctx, p)
	if err != nil {
		return vfs.Entry{}, explain(ctx, c, "stat", p, err, false)
	}
	e := f.entry(p, a)
	if e.Type == vfs.TypeSymlink {
		e.Target, _ = c.readlink(ctx, p)
	}
	f.names.resolve(ctx, c, []*vfs.Entry{&e}, []attrs{a})
	return e, nil
}

// entry builds an Entry from attributes; Owner and Group are filled in by resolve.
func (f *FS) entry(p string, a attrs) vfs.Entry {
	e := vfs.Entry{Name: vfs.Base(p), Path: p, Size: -1, Mode: a.mode()}
	if a.flags&attrSize != 0 {
		e.Size = int64(min(a.size, 1<<63-1)) //nolint:gosec // clamped
	}
	if a.flags&attrACModTime != 0 {
		e.ModTime = time.Unix(int64(a.mtime), 0)
	}
	switch {
	case a.flags&attrPermissions == 0:
		e.Type = vfs.TypeFile
	case e.Mode.IsDir():
		e.Type = vfs.TypeDir
		e.Size = 0
	case e.Mode.IsRegular():
		e.Type = vfs.TypeFile
	case e.Mode&fs.ModeSymlink != 0:
		e.Type = vfs.TypeSymlink
	case e.Mode&fs.ModeDevice != 0:
		e.Type = vfs.TypeDevice
	default:
		e.Type = vfs.TypeOther
	}
	return e
}

// List implements vfs.FS.
func (f *FS) List(ctx context.Context, p string) iter.Seq2[vfs.Entry, error] {
	return func(yield func(vfs.Entry, error) bool) {
		c, err := f.begin(ctx, "list", p)
		if err != nil {
			yield(vfs.Entry{}, err)
			return
		}
		h, err := c.opendir(ctx, p)
		if err != nil {
			// OpenSSH reports ENOTDIR as "no such file".
			if (isFailure(err) || errors.Is(err, vfs.ErrNotExist)) && ctx.Err() == nil {
				if a, lerr := c.lstat(ctx, p); lerr == nil && !isDir(a) {
					yield(vfs.Entry{}, vfs.PathError("list", p, vfs.ErrNotDir))
					return
				}
			}
			yield(vfs.Entry{}, explain(ctx, c, "list", p, err, false))
			return
		}
		defer c.closeLater(h)
		for {
			batch, err := c.readdir(ctx, h)
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				yield(vfs.Entry{}, fail(ctx, "list", p, err))
				return
			}
			for _, e := range f.batch(ctx, c, p, batch) {
				if err := ctx.Err(); err != nil {
					yield(vfs.Entry{}, vfs.PathError("list", p, err))
					return
				}
				if !yield(e, nil) {
					return
				}
			}
			if err := ctx.Err(); err != nil {
				yield(vfs.Entry{}, vfs.PathError("list", p, err))
				return
			}
		}
	}
}

// batch turns a READDIR batch into entries: symlink targets are read in one round of
// pipelined requests, and owner names come from the long names or the server.
func (f *FS) batch(ctx context.Context, c *client, dir string, batch []nameEntry) []vfs.Entry {
	entries := make([]vfs.Entry, 0, len(batch))
	as := make([]attrs, 0, len(batch))
	type link struct {
		i  int
		cl *call
	}
	var links []link
	for _, ne := range batch {
		if ne.name == "." || ne.name == ".." || ne.name == "" || strings.Contains(ne.name, "/") {
			continue
		}
		e := f.entry(vfs.Join(dir, ne.name), ne.attrs)
		if nlink, owner, group, ok := parseLong(ne.long); ok {
			if _, err := strconv.ParseUint(nlink, 10, 64); err == nil {
				e.Meta = map[string]string{vfs.MetaLinkCount: nlink}
			}
			f.names.learn(ne.attrs, owner, group)
		}
		if e.Type == vfs.TypeSymlink {
			id, b := c.begin(fxpReadlink)
			if cl, err := c.send(ctx, id, b.string(e.Path)); err == nil {
				links = append(links, link{len(entries), cl})
			}
		}
		entries = append(entries, e)
		as = append(as, ne.attrs)
	}
	for _, l := range links {
		if r, err := c.wait(ctx, l.cl); err == nil {
			entries[l.i].Target, _ = oneName(r)
		}
	}
	ptrs := make([]*vfs.Entry, len(entries))
	for i := range entries {
		ptrs[i] = &entries[i]
	}
	f.names.resolve(ctx, c, ptrs, as)
	return entries
}

// Mkdir implements vfs.FS.
func (f *FS) Mkdir(ctx context.Context, p string) error {
	c, err := f.begin(ctx, "mkdir", p)
	if err != nil {
		return err
	}
	if err := c.mkdir(ctx, p); err != nil {
		return explain(ctx, c, "mkdir", p, err, true)
	}
	return nil
}

// Remove implements vfs.FS.
func (f *FS) Remove(ctx context.Context, p string) error {
	c, err := f.begin(ctx, "remove", p)
	if err != nil {
		return err
	}
	a, err := c.lstat(ctx, p)
	if err != nil {
		return explain(ctx, c, "remove", p, err, false)
	}
	if !isDir(a) {
		if err := c.remove(ctx, p); err != nil {
			return fail(ctx, "remove", p, err)
		}
		return nil
	}
	if err := c.rmdir(ctx, p); err != nil {
		if isFailure(err) && ctx.Err() == nil {
			if a, lerr := c.lstat(ctx, p); lerr == nil && isDir(a) {
				return vfs.PathError("remove", p, vfs.ErrNotEmpty)
			}
		}
		return fail(ctx, "remove", p, err)
	}
	return nil
}

// Close implements vfs.FS.
func (f *FS) Close() error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil
	}
	f.closed = true
	c := f.cl
	f.cl = nil
	f.mu.Unlock()
	if c != nil {
		c.close()
	}
	f.conn.release()
	return nil
}

// tempName returns a hidden temporary name in p's directory.
func tempName(p string) string {
	var b [8]byte
	rand.Read(b[:])
	return vfs.Join(vfs.Dir(p), ".switchyard-"+hex.EncodeToString(b[:])+".tmp")
}

// cleanup runs fn after ctx has ended, with a short deadline of its own, to remove what
// a canceled operation left behind.
func cleanup(ctx context.Context, fn func(ctx context.Context)) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	fn(ctx)
}

// idNames maps user and group IDs to names, learned from long names in listings or
// asked of the server with users-groups-by-id@openssh.com.
type idNames struct {
	mu     sync.Mutex
	users  map[uint32]string
	groups map[uint32]string
}

func newIDNames() *idNames {
	return &idNames{users: make(map[uint32]string), groups: make(map[uint32]string)}
}

// learn records the names a long name gave for a's IDs.
func (n *idNames) learn(a attrs, owner, group string) {
	if a.flags&attrUIDGID == 0 {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if _, ok := n.users[a.uid]; !ok {
		n.users[a.uid] = owner
	}
	if _, ok := n.groups[a.gid]; !ok {
		n.groups[a.gid] = group
	}
}

// resolve fills in Owner and Group, asking the server about IDs not seen before. IDs
// without a name are shown as numbers.
func (n *idNames) resolve(ctx context.Context, c *client, entries []*vfs.Entry, as []attrs) {
	var uids, gids []uint32
	n.mu.Lock()
	for _, a := range as {
		if a.flags&attrUIDGID == 0 {
			continue
		}
		if _, ok := n.users[a.uid]; !ok && !containsID(uids, a.uid) {
			uids = append(uids, a.uid)
		}
		if _, ok := n.groups[a.gid]; !ok && !containsID(gids, a.gid) {
			gids = append(gids, a.gid)
		}
	}
	n.mu.Unlock()
	if (len(uids) > 0 || len(gids) > 0) && c.has("users-groups-by-id@openssh.com") {
		users, groups, err := c.idNames(ctx, uids, gids)
		if err == nil {
			n.mu.Lock()
			for i, id := range uids {
				n.users[id] = users[i]
			}
			for i, id := range gids {
				n.groups[id] = groups[i]
			}
			n.mu.Unlock()
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for i, e := range entries {
		a := as[i]
		if a.flags&attrUIDGID == 0 {
			continue
		}
		e.Owner = nameOr(n.users[a.uid], a.uid)
		e.Group = nameOr(n.groups[a.gid], a.gid)
	}
}

// id returns the ID for an owner or group given as a name or a number.
func (n *idNames) id(name string, group bool) (uint32, bool) {
	if v, err := strconv.ParseUint(name, 10, 32); err == nil {
		return uint32(v), true
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.users
	if group {
		m = n.groups
	}
	for id, nm := range m {
		if nm == name {
			return id, true
		}
	}
	return 0, false
}

func containsID(ids []uint32, id uint32) bool {
	return slices.Contains(ids, id)
}

func nameOr(name string, id uint32) string {
	if name != "" {
		return name
	}
	return strconv.FormatUint(uint64(id), 10)
}
