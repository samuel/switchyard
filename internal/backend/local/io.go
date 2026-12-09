package local

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"samuelks.com/switchyard/internal/vfs"
)

// Open implements vfs.FS. Only regular files can be opened.
func (f *FS) Open(ctx context.Context, p string, opts vfs.OpenOptions) (vfs.Reader, error) {
	if err := f.begin(ctx, "open", p); err != nil {
		return nil, err
	}
	if opts.Offset < 0 {
		return nil, vfs.PathError("open", p, vfs.ErrInvalid)
	}
	file, err := openNoBlock(osPath(p))
	if err != nil {
		return nil, mapErr(err)
	}
	fi, err := file.Stat()
	if err == nil {
		switch {
		case fi.IsDir():
			err = vfs.PathError("open", p, vfs.ErrIsDir)
		case !fi.Mode().IsRegular():
			err = vfs.PathError("open", p, vfs.ErrNotSupported)
		case opts.Offset > 0:
			_, err = file.Seek(opts.Offset, io.SeekStart)
		}
	}
	if err != nil {
		file.Close()
		return nil, mapErr(err)
	}
	r := &reader{file: file, src: file, ctx: ctx, p: p}
	if opts.Length > 0 {
		r.src = io.LimitReader(file, opts.Length)
	}
	// Closing the file unblocks a read in progress when ctx is canceled.
	r.stop = context.AfterFunc(ctx, func() { file.Close() })
	return r, nil
}

type reader struct {
	file   *os.File
	src    io.Reader
	ctx    context.Context
	p      string
	stop   func() bool
	closed bool
}

func (r *reader) Read(b []byte) (int, error) {
	if r.closed {
		return 0, vfs.PathError("read", r.p, vfs.ErrClosed)
	}
	if err := r.ctx.Err(); err != nil {
		return 0, vfs.PathError("read", r.p, err)
	}
	n, err := r.src.Read(b)
	if err != nil && !errors.Is(err, io.EOF) {
		if cerr := r.ctx.Err(); cerr != nil {
			return n, vfs.PathError("read", r.p, cerr)
		}
		return n, mapErr(err)
	}
	return n, err
}

func (r *reader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.stop()
	err := r.file.Close()
	if errors.Is(err, os.ErrClosed) {
		return nil // closed by cancellation
	}
	return mapErr(err)
}

// Create implements vfs.FS.
func (f *FS) Create(ctx context.Context, p string, opts vfs.CreateOptions) (vfs.Writer, error) {
	if err := f.begin(ctx, "create", p); err != nil {
		return nil, err
	}
	if opts.Offset < 0 {
		return nil, vfs.PathError("create", p, vfs.ErrInvalid)
	}
	final := osPath(p)
	existing, err := os.Lstat(final)
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return nil, mapErr(err)
	case err == nil && existing.IsDir():
		return nil, vfs.PathError("create", p, vfs.ErrIsDir)
	case err == nil && opts.Exclusive:
		return nil, vfs.PathError("create", p, vfs.ErrExist)
	}
	if opts.Offset > 0 {
		return f.createAt(ctx, p, final, existing, opts)
	}

	mode := opts.Mode.Perm()
	if mode == 0 {
		mode = 0o666 // reduced by the umask
		if existing != nil && existing.Mode().IsRegular() {
			mode = existing.Mode().Perm()
		}
	}
	tmp, err := tempName(final)
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return nil, vfs.PathError("create", p, underlying(err))
	}
	if existing != nil && opts.Mode == 0 && existing.Mode().IsRegular() {
		// Keep the replaced file's exact mode, which the umask may have reduced.
		if err := file.Chmod(mode); err != nil {
			file.Close()
			os.Remove(tmp)
			return nil, mapErr(err)
		}
	}
	return newWriter(ctx, file, p, final, tmp, opts), nil
}

// createAt continues an existing file in place for resume.
func (f *FS) createAt(ctx context.Context, p, final string, existing fs.FileInfo, opts vfs.CreateOptions) (vfs.Writer, error) {
	switch {
	case existing == nil:
		return nil, vfs.PathError("create", p, vfs.ErrNotExist)
	case !existing.Mode().IsRegular() || existing.Size() < opts.Offset:
		return nil, vfs.PathError("create", p, vfs.ErrInvalid)
	}
	file, err := os.OpenFile(final, os.O_WRONLY, 0)
	if err != nil {
		return nil, mapErr(err)
	}
	err = file.Truncate(opts.Offset)
	if err == nil {
		_, err = file.Seek(opts.Offset, io.SeekStart)
	}
	if err != nil {
		file.Close()
		return nil, mapErr(err)
	}
	return newWriter(ctx, file, p, final, "", opts), nil
}

// tempName returns a hidden temporary name next to final.
func tempName(final string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(final), ".switchyard-"+hex.EncodeToString(b[:])+".tmp"), nil
}

// underlying returns the errno inside an *fs.PathError, so errors about the temporary file
// can be reported against the backend path.
func underlying(err error) error {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return mapErr(pe.Err)
	}
	return mapErr(err)
}

type writer struct {
	file  *os.File
	ctx   context.Context
	p     string // backend path
	final string // OS path
	tmp   string // OS path of the temporary file; "" when writing in place
	opts  vfs.CreateOptions
	stop  func() bool
	done  bool
}

func newWriter(ctx context.Context, file *os.File, p, final, tmp string, opts vfs.CreateOptions) *writer {
	w := &writer{file: file, ctx: ctx, p: p, final: final, tmp: tmp, opts: opts}
	// Closing the file unblocks a write in progress when ctx is canceled.
	w.stop = context.AfterFunc(ctx, func() { file.Close() })
	return w
}

func (w *writer) Write(b []byte) (int, error) {
	if w.done {
		return 0, vfs.PathError("write", w.p, vfs.ErrClosed)
	}
	if err := w.ctx.Err(); err != nil {
		return 0, vfs.PathError("write", w.p, err)
	}
	n, err := w.file.Write(b)
	if err != nil {
		if cerr := w.ctx.Err(); cerr != nil {
			return n, vfs.PathError("write", w.p, cerr)
		}
		return n, vfs.PathError("write", w.p, underlying(err))
	}
	return n, nil
}

func (w *writer) Abort() error {
	if w.done {
		return nil
	}
	w.done = true
	w.discard()
	return nil
}

// discard closes the file and removes the temporary file.
func (w *writer) discard() {
	w.stop()
	w.file.Close()
	if w.tmp != "" {
		os.Remove(w.tmp)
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
	if err := w.commit(); err != nil {
		w.discard()
		if cerr := w.ctx.Err(); cerr != nil {
			return vfs.PathError("close", w.p, cerr)
		}
		return err
	}
	return nil
}

// commit syncs the data and moves it into place.
func (w *writer) commit() error {
	w.stop()
	if err := w.file.Sync(); err != nil {
		return vfs.PathError("close", w.p, underlying(err))
	}
	if err := w.file.Close(); err != nil {
		return vfs.PathError("close", w.p, underlying(err))
	}
	target := w.tmp
	if target == "" {
		target = w.final
	}
	if !w.opts.ModTime.IsZero() {
		if err := os.Chtimes(target, time.Time{}, w.opts.ModTime); err != nil {
			return vfs.PathError("close", w.p, underlying(err))
		}
	}
	if w.tmp == "" {
		return nil
	}
	if fi, err := os.Lstat(w.final); err == nil && fi.IsDir() {
		return vfs.PathError("close", w.p, vfs.ErrIsDir)
	}
	var err error
	if w.opts.Exclusive {
		err = renameNoReplace(w.tmp, w.final)
	} else {
		err = os.Rename(w.tmp, w.final)
	}
	if err != nil {
		return vfs.PathError("close", w.p, underlying(err))
	}
	return nil
}
