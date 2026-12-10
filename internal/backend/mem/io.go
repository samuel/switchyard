package mem

import (
	"context"
	"io"
	"time"

	"samuelks.com/switchyard/internal/vfs"
)

// Open implements vfs.FS.
func (f *FS) Open(ctx context.Context, p string, opts vfs.OpenOptions) (vfs.Reader, error) {
	if err := f.begin(ctx, "open", p); err != nil {
		return nil, err
	}
	if opts.Offset < 0 {
		return nil, vfs.PathError("open", p, vfs.ErrInvalid)
	}
	resolved, _, err := vfs.ResolveLinks(ctx, f, p)
	if err != nil {
		return nil, err
	}
	data, err := f.fileData(resolved)
	if err != nil {
		return nil, vfs.PathError("open", p, err)
	}
	start := min(opts.Offset, int64(len(data)))
	data = data[start:]
	if opts.Length > 0 && opts.Length < int64(len(data)) {
		data = data[:opts.Length]
	}
	return &reader{fs: f, ctx: ctx, p: p, data: data, off: start}, nil
}

// fileData returns the contents of the file at p, or a bare sentinel error.
func (f *FS) fileData(p string) ([]byte, error) {
	f.store.mu.RLock()
	defer f.store.mu.RUnlock()
	n, err := f.store.lookup(p)
	if err != nil {
		return nil, err
	}
	if n.typ == vfs.TypeDir {
		return nil, vfs.ErrIsDir
	}
	return n.data, nil
}

type reader struct {
	fs     *FS
	ctx    context.Context
	p      string
	data   []byte // remaining window; shared with the node and never modified
	off    int64  // absolute offset of data[0]
	closed bool
}

func (r *reader) Read(b []byte) (int, error) {
	if r.closed {
		return 0, vfs.PathError("read", r.p, vfs.ErrClosed)
	}
	if err := r.fs.fault(r.ctx, "read", r.p, r.off); err != nil {
		return 0, err
	}
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(b, r.data)
	r.data = r.data[n:]
	r.off += int64(n)
	return n, nil
}

func (r *reader) Close() error {
	r.closed = true
	return nil
}

// Create implements vfs.FS. Data is staged in memory and committed on Close.
func (f *FS) Create(ctx context.Context, p string, opts vfs.CreateOptions) (vfs.Writer, error) {
	if err := f.begin(ctx, "create", p); err != nil {
		return nil, err
	}
	if opts.Offset < 0 {
		return nil, vfs.PathError("create", p, vfs.ErrInvalid)
	}
	s := f.store
	s.mu.RLock()
	defer s.mu.RUnlock()
	parent, name, err := s.lookupParent(p)
	if err != nil {
		return nil, vfs.PathError("create", p, err)
	}
	existing := parent.kids[name]
	if err := checkCreate(existing, opts); err != nil {
		return nil, vfs.PathError("create", p, err)
	}
	var buf []byte
	if opts.Offset > 0 {
		buf = make([]byte, opts.Offset, max(opts.Offset, opts.Size))
		copy(buf, existing.data)
	} else if opts.Size > 0 {
		buf = make([]byte, 0, opts.Size)
	}
	return &writer{fs: f, ctx: ctx, p: p, opts: opts, buf: buf}, nil
}

// checkCreate validates creating over existing (nil if absent) with opts.
func checkCreate(existing *node, opts vfs.CreateOptions) error {
	switch {
	case existing != nil && existing.typ == vfs.TypeDir:
		return vfs.ErrIsDir
	case existing != nil && opts.Exclusive:
		return vfs.ErrExist
	case opts.Offset > 0 && existing == nil:
		return vfs.ErrNotExist
	case opts.Offset > 0 && (existing.typ != vfs.TypeFile || int64(len(existing.data)) < opts.Offset):
		return vfs.ErrInvalid
	}
	return nil
}

type writer struct {
	fs   *FS
	ctx  context.Context
	p    string
	opts vfs.CreateOptions
	buf  []byte
	done bool // committed or aborted
}

func (w *writer) Write(b []byte) (int, error) {
	if w.done {
		return 0, vfs.PathError("write", w.p, vfs.ErrClosed)
	}
	if err := w.fs.fault(w.ctx, "write", w.p, int64(len(w.buf))); err != nil {
		return 0, err
	}
	w.buf = append(w.buf, b...)
	return len(b), nil
}

func (w *writer) Abort() error {
	w.done = true
	w.buf = nil
	return nil
}

func (w *writer) close() error {
	if w.done {
		return nil
	}
	w.done = true
	if err := w.fs.fault(w.ctx, "close", w.p, 0); err != nil {
		return err
	}
	s := w.fs.store
	s.mu.Lock()
	defer s.mu.Unlock()
	parent, name, err := s.lookupParent(w.p)
	if err != nil {
		return vfs.PathError("close", w.p, err)
	}
	existing := parent.kids[name]
	if err := checkCreate(existing, w.opts); err != nil {
		return vfs.PathError("close", w.p, err)
	}
	n := existing
	if n == nil || n.typ != vfs.TypeFile {
		mode := w.opts.Mode
		if mode == 0 {
			mode = defaultFileMode
		}
		n = s.newNode(vfs.TypeFile, mode)
		parent.kids[name] = n
	}
	n.data = w.buf
	n.modTime = time.Now()
	if !w.opts.ModTime.IsZero() {
		n.modTime = w.opts.ModTime
	}
	return nil
}
