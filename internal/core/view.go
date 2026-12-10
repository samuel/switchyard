package core

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"samuelks.com/switchyard/internal/vfs"
)

// ViewFile is a file opened for viewing. Backends that read from an offset are read in
// place; others are copied to a temporary file first.
type ViewFile struct {
	Location vfs.Location
	Name     string
	Size     int64

	ctx    context.Context
	cancel context.CancelFunc
	fsys   vfs.FS
	temp   *os.File // the copy, for backends that can't read from an offset

	mu  sync.Mutex
	rd  io.ReadCloser // open stream positioned at pos
	pos int64
}

// OpenForView opens the file at loc for viewing.
func (s *Session) OpenForView(ctx context.Context, loc vfs.Location) (*ViewFile, error) {
	fsys, err := s.eng.FS(ctx, loc.Site)
	if err != nil {
		return nil, err
	}
	e, err := vfs.StatFollow(ctx, fsys, loc.Path)
	if err != nil {
		return nil, err
	}
	if e.IsDir() {
		return nil, vfs.PathError("view", loc.Path, vfs.ErrIsDir)
	}
	vctx, cancel := context.WithCancel(s.ctx)
	v := &ViewFile{Location: loc, Name: vfs.Base(loc.Path), Size: e.Size, ctx: vctx, cancel: cancel, fsys: fsys}
	if fsys.Info().Caps.OpenOffset && e.Size >= 0 {
		return v, nil
	}
	if err := v.copyToTemp(ctx, s.cacheDir()); err != nil {
		cancel()
		return nil, err
	}
	return v, nil
}

func (s *Session) cacheDir() string {
	if s.opts.CacheDir != "" {
		return s.opts.CacheDir
	}
	return os.TempDir()
}

func (v *ViewFile) copyToTemp(ctx context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "view-*")
	if err != nil {
		return err
	}
	// The file is only needed while open: unlink it now where the OS allows.
	if runtime.GOOS != "windows" {
		os.Remove(f.Name())
	}
	r, err := v.fsys.Open(ctx, v.Location.Path, vfs.OpenOptions{})
	if err != nil {
		f.Close()
		return err
	}
	defer r.Close()
	n, err := io.Copy(f, r)
	if err != nil {
		f.Close()
		return err
	}
	v.temp, v.Size = f, n
	return nil
}

// ReadAt implements io.ReaderAt.
func (v *ViewFile) ReadAt(p []byte, off int64) (int, error) {
	if v.temp != nil {
		return v.temp.ReadAt(p, off)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if off >= v.Size {
		return 0, io.EOF
	}
	if v.rd == nil || v.pos != off {
		if v.rd != nil {
			v.rd.Close()
			v.rd = nil
		}
		rd, err := v.fsys.Open(v.ctx, v.Location.Path, vfs.OpenOptions{Offset: off})
		if err != nil {
			return 0, err
		}
		v.rd, v.pos = rd, off
	}
	n, err := io.ReadFull(v.rd, p)
	v.pos += int64(n)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		err = io.EOF
	}
	return n, err
}

// Close releases the file.
func (v *ViewFile) Close() error {
	v.cancel()
	v.mu.Lock()
	defer v.mu.Unlock()
	var err error
	if v.rd != nil {
		err = v.rd.Close()
		v.rd = nil
	}
	if v.temp != nil {
		name := v.temp.Name()
		err = errors.Join(err, v.temp.Close())
		if runtime.GOOS == "windows" {
			err = errors.Join(err, os.Remove(name))
		}
		v.temp = nil
	}
	return err
}

// Edit is a file being changed in an external editor: a local file in place, or a
// temporary copy of a remote one that Finish uploads when it changed.
type Edit struct {
	// Path is the local file to give the editor.
	Path string
	loc  vfs.Location
	s    *Session
	dir  string   // temporary directory holding the copy; "" when editing in place
	sum  [32]byte // the copy's checksum before editing
}

// BeginEdit prepares the file at loc for an external editor.
func (s *Session) BeginEdit(ctx context.Context, loc vfs.Location) (*Edit, error) {
	if loc.Site == vfs.LocalSite {
		return &Edit{Path: OSPath(loc.Path), loc: loc, s: s}, nil
	}
	fsys, err := s.eng.FS(ctx, loc.Site)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.cacheDir(), 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(s.cacheDir(), "edit-*")
	if err != nil {
		return nil, err
	}
	ed := &Edit{Path: filepath.Join(dir, safeName(vfs.Base(loc.Path))), loc: loc, s: s, dir: dir}
	r, err := fsys.Open(ctx, loc.Path, vfs.OpenOptions{})
	if err != nil {
		ed.Discard()
		return nil, err
	}
	defer r.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		ed.Discard()
		return nil, err
	}
	if err := os.WriteFile(ed.Path, buf.Bytes(), 0o600); err != nil {
		ed.Discard()
		return nil, err
	}
	ed.sum = sha256.Sum256(buf.Bytes())
	return ed, nil
}

// safeName makes a remote name usable as a local file name.
func safeName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r == 0 || r == '/' || r == '\\' || r == ':' {
			return '_'
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." {
		return "file"
	}
	return name
}

// Finish uploads the copy if the editor changed it, then removes it. It reports whether
// the file changed. On failure the copy is kept at Path.
func (ed *Edit) Finish(ctx context.Context) (bool, error) {
	id := ed.panelShowing()
	if ed.dir == "" {
		if id >= 0 {
			if err := ed.s.Refresh(ctx, id); err != nil {
				ed.s.log.Debug("refresh after edit", "err", err)
			}
		}
		return false, nil
	}
	data, err := os.ReadFile(ed.Path)
	if err != nil {
		return false, err
	}
	if sha256.Sum256(data) == ed.sum {
		ed.Discard()
		return false, nil
	}
	fsys, err := ed.s.eng.FS(ctx, ed.loc.Site)
	if err != nil {
		return true, fmt.Errorf("%w (your changes are in %s)", err, ed.Path)
	}
	var opts vfs.CreateOptions
	if e, err := fsys.Stat(ctx, ed.loc.Path); err == nil {
		opts.Mode = e.Mode.Perm()
	}
	w, err := fsys.Create(ctx, ed.loc.Path, opts)
	if err != nil {
		return true, fmt.Errorf("%w (your changes are in %s)", err, ed.Path)
	}
	if _, err := w.Write(data); err != nil {
		_ = w.Abort() // the write error says what went wrong
		return true, fmt.Errorf("%w (your changes are in %s)", err, ed.Path)
	}
	if err := w.Close(); err != nil {
		return true, fmt.Errorf("%w (your changes are in %s)", err, ed.Path)
	}
	ed.Discard()
	return true, nil
}

// panelShowing returns a panel showing the file's directory, or -1.
func (ed *Edit) panelShowing() int {
	dir := vfs.Location{Site: ed.loc.Site, Path: vfs.Dir(ed.loc.Path)}
	for i := range ed.s.panels {
		if ed.s.Panel(i).Location == dir {
			return i
		}
	}
	return -1
}

// Discard removes the temporary copy without uploading it.
func (ed *Edit) Discard() {
	if ed.dir != "" {
		os.RemoveAll(ed.dir)
	}
}

// OSPath converts a local backend path to an OS path.
func OSPath(p string) string {
	if runtime.GOOS == "windows" {
		return filepath.FromSlash(strings.TrimPrefix(p, "/"))
	}
	return p
}
