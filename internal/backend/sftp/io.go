package sftp

import (
	"context"
	"errors"
	"fmt"
	"io"

	"samuelks.com/switchyard/internal/vfs"
)

// Open implements vfs.FS. Only regular files can be opened.
func (f *FS) Open(ctx context.Context, p string, opts vfs.OpenOptions) (vfs.Reader, error) {
	c, err := f.begin(ctx, "open", p)
	if err != nil {
		return nil, err
	}
	if opts.Offset < 0 {
		return nil, vfs.PathError("open", p, vfs.ErrInvalid)
	}
	h, err := c.open(ctx, p, fxfRead, attrs{})
	if err != nil {
		if isFailure(err) && ctx.Err() == nil {
			if a, serr := c.stat(ctx, p); serr == nil && isDir(a) {
				return nil, vfs.PathError("open", p, vfs.ErrIsDir)
			}
		}
		return nil, explain(ctx, c, "open", p, err, false)
	}
	a, err := c.fstat(ctx, h)
	switch {
	case err != nil:
		err = fail(ctx, "open", p, err)
	case isDir(a):
		err = vfs.PathError("open", p, vfs.ErrIsDir)
	case !isRegular(a):
		err = vfs.PathError("open", p, vfs.ErrNotSupported)
	}
	if err != nil {
		c.closeLater(h)
		return nil, err
	}
	r := &reader{c: c, h: h, ctx: ctx, p: p, next: opts.Offset, end: -1, size: -1}
	if opts.Length > 0 {
		r.end = opts.Offset + opts.Length
	}
	if a.flags&attrSize != 0 {
		r.size = int64(min(a.size, 1<<63-1)) //nolint:gosec // clamped
	}
	r.chunk = c.maxRead
	r.window = max(2, inFlight/r.chunk)
	return r, nil
}

// reader reads ahead with several READ requests in flight.
type reader struct {
	c      *client
	h      string
	ctx    context.Context
	p      string
	chunk  int
	window int
	next   int64 // offset of the next request
	end    int64 // offset to stop at; -1 for the end of the file
	size   int64 // size when opened; -1 if unknown
	queue  []readReq
	buf    []byte
	eof    bool
	err    error
	closed bool
}

type readReq struct {
	off int64
	n   int
	cl  *call
}

func (r *reader) Read(b []byte) (int, error) {
	if r.closed {
		return 0, vfs.PathError("read", r.p, vfs.ErrClosed)
	}
	if err := r.ctx.Err(); err != nil {
		return 0, vfs.PathError("read", r.p, err)
	}
	for len(r.buf) == 0 {
		switch {
		case r.err != nil:
			return 0, r.err
		case r.eof:
			return 0, io.EOF
		}
		r.fill()
		if len(r.queue) == 0 {
			if r.err == nil {
				r.eof = true // reached Length
			}
			continue
		}
		r.take()
	}
	n := copy(b, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// fill sends READ requests up to the window. Past the size the file had when opened,
// one request at a time checks for the end.
func (r *reader) fill() {
	for len(r.queue) < r.window && (r.end < 0 || r.next < r.end) {
		if r.size >= 0 && r.next >= r.size && len(r.queue) > 0 && r.queue[len(r.queue)-1].off >= r.size {
			return
		}
		n := int64(r.chunk)
		if r.end >= 0 {
			n = min(n, r.end-r.next)
		}
		cl, err := r.c.sendRead(r.ctx, r.h, r.next, int(n))
		if err != nil {
			r.err = fail(r.ctx, "read", r.p, err)
			r.drop()
			return
		}
		r.queue = append(r.queue, readReq{off: r.next, n: int(n), cl: cl})
		r.next += n
	}
}

// take waits for the oldest request. A short read restarts the requests after it.
func (r *reader) take() {
	head := r.queue[0]
	r.queue = r.queue[1:]
	resp, err := r.c.wait(r.ctx, head.cl)
	var data []byte
	if err == nil {
		data, err = resp.data()
	}
	switch {
	case errors.Is(err, io.EOF), err == nil && len(data) == 0:
		r.eof = true
		r.drop()
	case err != nil:
		r.err = fail(r.ctx, "read", r.p, err)
		r.drop()
	case len(data) > head.n:
		r.err = vfs.PathError("read", r.p, errShortPacket)
		r.drop()
	default:
		r.buf = data
		if len(data) < head.n {
			r.drop()
			r.next = head.off + int64(len(data))
		}
	}
}

// drop forgets the requests in flight.
func (r *reader) drop() {
	for _, q := range r.queue {
		r.c.forget(q.cl)
	}
	r.queue = nil
}

func (r *reader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.drop()
	r.c.closeLater(r.h)
	return nil
}

// Create implements vfs.FS. New data goes to a hidden temporary file that is renamed into
// place on Close; with Offset, the existing file is continued in place.
func (f *FS) Create(ctx context.Context, p string, opts vfs.CreateOptions) (vfs.Writer, error) {
	c, err := f.begin(ctx, "create", p)
	if err != nil {
		return nil, err
	}
	if opts.Offset < 0 {
		return nil, vfs.PathError("create", p, vfs.ErrInvalid)
	}
	ex, err := c.lstat(ctx, p)
	exists := err == nil
	switch {
	case err != nil && !errors.Is(err, vfs.ErrNotExist) && !isFailure(err):
		return nil, fail(ctx, "create", p, err)
	case exists && isDir(ex):
		return nil, vfs.PathError("create", p, vfs.ErrIsDir)
	case exists && opts.Exclusive:
		return nil, vfs.PathError("create", p, vfs.ErrExist)
	}
	if opts.Offset > 0 {
		switch {
		case !exists:
			return nil, explain(ctx, c, "create", p, err, false)
		case !isRegular(ex) || ex.flags&attrSize != 0 && int64(min(ex.size, 1<<63-1)) < opts.Offset: //nolint:gosec // clamped
			return nil, vfs.PathError("create", p, vfs.ErrInvalid)
		}
		h, err := c.open(ctx, p, fxfWrite, attrs{})
		if err != nil {
			return nil, fail(ctx, "create", p, err)
		}
		var a attrs
		a.setSize(opts.Offset)
		if err := c.fsetstat(ctx, h, a); err != nil {
			c.closeLater(h)
			return nil, fail(ctx, "create", p, err)
		}
		return f.newWriter(ctx, c, h, p, "", opts), nil
	}

	mode := opts.Mode.Perm()
	if mode == 0 && exists && isRegular(ex) && ex.flags&attrPermissions != 0 {
		mode = ex.mode().Perm() // keep the replaced file's mode
	}
	var a attrs
	if mode != 0 {
		a.setPerm(mode)
	}
	tmp := tempName(p)
	h, err := c.open(ctx, tmp, fxfWrite|fxfCreat|fxfExcl|fxfTrunc, a)
	if err != nil {
		return nil, explain(ctx, c, "create", p, err, false)
	}
	if mode != 0 {
		// The server's umask applies at open.
		if err := c.fsetstat(ctx, h, a); err != nil {
			cleanup(ctx, func(ctx context.Context) {
				c.closeLater(h)
				c.remove(ctx, tmp) //nolint:errcheck // the chmod error is the one to report
			})
			return nil, fail(ctx, "create", p, err)
		}
	}
	return f.newWriter(ctx, c, h, p, tmp, opts), nil
}

// writer sends WRITE requests without waiting for each answer, keeping up to a window of
// them in flight.
type writer struct {
	f      *FS
	c      *client
	h      string
	ctx    context.Context
	p      string // final path
	tmp    string // temporary path; "" when writing in place
	opts   vfs.CreateOptions
	window int
	buf    []byte // data not yet sent, starting at off
	off    int64
	queue  []writeReq
	err    error // the first failed write
	errOff int64 // its offset: everything before it was written
	done   bool
}

type writeReq struct {
	off int64
	cl  *call
}

func (f *FS) newWriter(ctx context.Context, c *client, h, p, tmp string, opts vfs.CreateOptions) *writer {
	return &writer{
		f: f, c: c, h: h, ctx: ctx, p: p, tmp: tmp, opts: opts,
		window: max(2, inFlight/c.maxWrite),
		buf:    make([]byte, 0, c.maxWrite),
		off:    opts.Offset,
	}
}

func (w *writer) Write(b []byte) (int, error) {
	if w.done {
		return 0, vfs.PathError("write", w.p, vfs.ErrClosed)
	}
	if err := w.ctx.Err(); err != nil {
		return 0, vfs.PathError("write", w.p, err)
	}
	if w.err != nil {
		return 0, w.err
	}
	var n int
	for len(b) > 0 {
		k := copy(w.buf[len(w.buf):cap(w.buf)], b)
		w.buf = w.buf[:len(w.buf)+k]
		b = b[k:]
		n += k
		if len(w.buf) == cap(w.buf) {
			if err := w.flush(); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}

// flush sends the buffered data and waits for the oldest requests beyond the window.
func (w *writer) flush() error {
	if len(w.buf) > 0 && w.err == nil {
		cl, err := w.c.sendWrite(w.ctx, w.h, w.off, w.buf)
		if err != nil {
			w.failed(w.off, err)
			return w.err
		}
		w.queue = append(w.queue, writeReq{off: w.off, cl: cl})
		w.off += int64(len(w.buf))
		w.buf = w.buf[:0]
	}
	for len(w.queue) > w.window && w.err == nil {
		w.waitHead()
	}
	return w.err
}

func (w *writer) waitHead() {
	head := w.queue[0]
	w.queue = w.queue[1:]
	resp, err := w.c.wait(w.ctx, head.cl)
	if err == nil {
		err = resp.status()
	}
	if err != nil {
		w.failed(head.off, err)
	}
}

// failed records the first failed write and forgets the rest.
func (w *writer) failed(off int64, err error) {
	if w.err == nil {
		w.err = fail(w.ctx, "write", w.p, err)
		w.errOff = off
	}
	for _, q := range w.queue {
		w.c.forget(q.cl)
	}
	w.queue = nil
	w.buf = w.buf[:0]
}

// finish sends the rest of the data and waits for every request.
func (w *writer) finish() error {
	if err := w.flush(); err != nil {
		return err
	}
	for len(w.queue) > 0 && w.err == nil {
		w.waitHead()
	}
	return w.err
}

func (w *writer) Abort() error {
	if w.done {
		return nil
	}
	w.done = true
	w.discard()
	return nil
}

// discard closes the handle and removes the temporary file.
func (w *writer) discard() {
	for _, q := range w.queue {
		w.c.forget(q.cl)
	}
	w.queue = nil
	if w.h != "" {
		w.c.closeLater(w.h)
	}
	if w.tmp != "" {
		cleanup(w.ctx, func(ctx context.Context) {
			w.c.remove(ctx, w.tmp) //nolint:errcheck // nothing more to do if it fails
		})
	}
}

func (w *writer) Close() error {
	if w.done {
		return nil
	}
	w.done = true
	if err := w.ctx.Err(); err != nil {
		w.discard()
		return vfs.PathError("close", w.p, err)
	}
	if err := w.finish(); err != nil {
		// Keep what was written before the failure, as a local file would, unless the
		// connection is gone.
		if errors.Is(err, vfs.ErrConnection) || w.ctx.Err() != nil {
			w.discard()
			return err
		}
		var a attrs
		a.setSize(w.errOff)
		if terr := w.c.fsetstat(w.ctx, w.h, a); terr != nil {
			w.discard()
			return err
		}
	}
	if err := w.commit(); err != nil {
		w.discard()
		if cerr := w.ctx.Err(); cerr != nil {
			return vfs.PathError("close", w.p, cerr)
		}
		return err
	}
	return nil
}

// commit makes the data durable, sets the mtime, closes the handle, and moves the
// temporary file into place.
func (w *writer) commit() error {
	ctx, c := w.ctx, w.c
	if w.f.has("fsync@openssh.com") {
		if err := c.fsync(ctx, w.h); err != nil {
			return fail(ctx, "close", w.p, err)
		}
	}
	if !w.opts.ModTime.IsZero() {
		var a attrs
		a.setTimes(w.opts.ModTime, w.opts.ModTime)
		if err := c.fsetstat(ctx, w.h, a); err != nil {
			return fail(ctx, "close", w.p, err)
		}
	}
	h := w.h
	w.h = ""
	if err := c.closeHandle(ctx, h); err != nil {
		return fail(ctx, "close", w.p, err)
	}
	if w.tmp == "" {
		return nil
	}
	if err := w.f.replace(ctx, c, w.tmp, w.p, w.opts.Exclusive); err != nil {
		return err
	}
	w.tmp = ""
	return nil
}

// replace moves tmp to final. With exclusive, an existing final fails with ErrExist;
// otherwise it is replaced, atomically when the server has posix-rename.
func (f *FS) replace(ctx context.Context, c *client, tmp, final string, exclusive bool) error {
	if a, err := c.lstat(ctx, final); err == nil {
		switch {
		case isDir(a):
			return vfs.PathError("close", final, vfs.ErrIsDir)
		case exclusive:
			return vfs.PathError("close", final, vfs.ErrExist)
		}
	}
	if exclusive {
		if f.has("hardlink@openssh.com") {
			// A link never replaces an existing file, whatever the server does on rename.
			if err := c.hardlink(ctx, tmp, final); err != nil {
				return explain(ctx, c, "close", final, err, true)
			}
			c.remove(ctx, tmp) //nolint:errcheck // the data is in place; a leftover temporary is harmless
			return nil
		}
		if err := c.rename(ctx, tmp, final); err != nil {
			return explain(ctx, c, "close", final, err, true)
		}
		return nil
	}
	if f.has("posix-rename@openssh.com") {
		if err := c.posixRename(ctx, tmp, final); err != nil {
			return fail(ctx, "close", final, err)
		}
		return nil
	}
	if err := vfs.RenameReplace(ctx, f, tmp, final); err != nil {
		return fmt.Errorf("close %s: %w", final, err)
	}
	return nil
}
