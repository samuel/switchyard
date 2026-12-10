// Package vfstest is the conformance test suite every vfs backend must pass.
//
// A backend's test calls Run with a constructor. Each subtest gets a fresh FS and an empty
// directory on it, runs the core checks, and runs the checks for every optional capability
// the FS implements. Every subtest also fails if goroutines leak.
package vfstest

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strconv"
	"testing"

	"go.uber.org/goleak"

	"samuelks.com/switchyard/internal/vfs"
)

// Options configures Run.
type Options struct {
	// New returns an FS and an empty, writable directory on it. It is called once per
	// subtest and registers cleanup (closing the FS, removing the directory) with
	// t.Cleanup.
	New func(t *testing.T) (fsys vfs.FS, dir string)
	// NoInvalidUTF8 skips file names that are not valid UTF-8, for file systems that
	// reject them (APFS).
	NoInvalidUTF8 bool
}

type test struct {
	name string
	fn   func(t *testing.T, h *harness)
	// skip, if set, reports why the test doesn't apply to fsys, or "".
	skip func(fsys vfs.FS) string
}

// Run runs the conformance suite.
func Run(t *testing.T, opts Options) {
	t.Helper()
	var tests []test
	tests = append(tests, coreTests...)
	tests = append(tests, streamTests...)
	tests = append(tests, capTests...)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Registered first so it runs after the cleanups New registers.
			ignore := goleak.IgnoreCurrent()
			t.Cleanup(func() { goleak.VerifyNone(t, ignore) })
			fsys, dir := opts.New(t)
			if tt.skip != nil {
				if reason := tt.skip(fsys); reason != "" {
					t.Skip(reason)
				}
			}
			tt.fn(t, &harness{t: t, fs: fsys, dir: dir, opts: opts})
		})
	}
}

// implements returns a skip function for tests of capability T.
func implements[T any](name string) func(vfs.FS) string {
	return func(fsys vfs.FS) string {
		if _, ok := vfs.As[T](fsys); !ok {
			return "backend does not implement " + name
		}
		return ""
	}
}

// harness carries one subtest's FS and helpers. Helpers fail the test on unexpected
// errors.
type harness struct {
	t    *testing.T
	fs   vfs.FS
	dir  string
	opts Options
}

func (h *harness) path(names ...string) string {
	return vfs.Join(append([]string{h.dir}, names...)...)
}

func (h *harness) caps() vfs.Caps {
	return h.fs.Info().Caps
}

func (h *harness) write(p string, data []byte, opts ...vfs.CreateOptions) {
	h.t.Helper()
	var o vfs.CreateOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	if err := h.tryWrite(p, data, o); err != nil {
		h.t.Fatalf("write %s: %v", p, err)
	}
}

// tryWrite creates p, writes data in a few chunks, and commits.
func (h *harness) tryWrite(p string, data []byte, opts vfs.CreateOptions) error {
	w, err := h.fs.Create(h.t.Context(), p, opts)
	if err != nil {
		return err
	}
	for chunk := range slices.Chunk(data, 64<<10) {
		if _, err := w.Write(chunk); err != nil {
			w.Abort() //nolint:errcheck // the write error is the one worth reporting
			return err
		}
	}
	return w.Close()
}

func (h *harness) read(p string, opts ...vfs.OpenOptions) []byte {
	h.t.Helper()
	var o vfs.OpenOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	b, err := h.tryRead(p, o)
	if err != nil {
		h.t.Fatalf("read %s: %v", p, err)
	}
	return b
}

func (h *harness) tryRead(p string, opts vfs.OpenOptions) ([]byte, error) {
	r, err := h.fs.Open(h.t.Context(), p, opts)
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(r)
	if cerr := r.Close(); err == nil {
		err = cerr
	}
	return b, err
}

func (h *harness) mkdir(p string) {
	h.t.Helper()
	if err := h.fs.Mkdir(h.t.Context(), p); err != nil {
		h.t.Fatalf("mkdir %s: %v", p, err)
	}
}

func (h *harness) stat(p string) vfs.Entry {
	h.t.Helper()
	e, err := h.fs.Stat(h.t.Context(), p)
	if err != nil {
		h.t.Fatalf("stat %s: %v", p, err)
	}
	h.checkEntry(e)
	return e
}

func (h *harness) list(p string) map[string]vfs.Entry {
	h.t.Helper()
	entries := make(map[string]vfs.Entry)
	for e, err := range h.fs.List(h.t.Context(), p) {
		if err != nil {
			h.t.Fatalf("list %s: %v", p, err)
		}
		if _, dup := entries[e.Name]; dup {
			h.t.Errorf("list %s: %q listed twice", p, e.Name)
		}
		h.checkEntry(e)
		if want := vfs.Join(p, e.Name); e.Path != want {
			h.t.Errorf("list %s: entry %q has path %q, want %q", p, e.Name, e.Path, want)
		}
		entries[e.Name] = e
	}
	return entries
}

// checkEntry verifies invariants every entry must satisfy.
func (h *harness) checkEntry(e vfs.Entry) {
	h.t.Helper()
	if err := vfs.CheckPath("entry", e.Path); err != nil {
		h.t.Errorf("entry %+v: %v", e, err)
	}
	if e.Name != vfs.Base(e.Path) {
		h.t.Errorf("entry name %q does not match path %q", e.Name, e.Path)
	}
	if e.Type == vfs.TypeSymlink && e.Target == "" {
		h.t.Errorf("symlink %s has no target", e.Path)
	}
	scheme := h.fs.Info().Scheme
	for k := range e.Meta {
		if !vfs.ValidMetaKey(scheme, k) {
			h.t.Errorf("entry %s: meta key %q is neither registered nor prefixed %q", e.Path, k, scheme+".")
		}
	}
}

// wantOnly fails unless directory p holds exactly the named entries, so aborted writes
// leave no temporary files behind.
func (h *harness) wantOnly(p string, names ...string) {
	h.t.Helper()
	got := keys(h.list(p))
	slices.Sort(got)
	slices.Sort(names)
	if !slices.Equal(got, names) {
		h.t.Errorf("%s holds %q, want %q", p, got, names)
	}
}

func (h *harness) wantNotExist(p string) {
	h.t.Helper()
	if _, err := h.fs.Stat(h.t.Context(), p); !errors.Is(err, vfs.ErrNotExist) {
		h.t.Errorf("stat %s: got %v, want ErrNotExist", p, err)
	}
}

func (h *harness) wantContent(p string, want []byte) {
	h.t.Helper()
	if got := h.read(p); !bytes.Equal(got, want) {
		h.t.Errorf("%s contains %s, want %s", p, summarize(got), summarize(want))
	}
}

// wantErr fails unless err matches target.
func wantErr(t *testing.T, what string, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Errorf("%s: got %v, want %v", what, err, target)
	}
}

// wantErrAny fails unless err matches one of targets.
func wantErrAny(t *testing.T, what string, err error, targets ...error) {
	t.Helper()
	for _, target := range targets {
		if errors.Is(err, target) {
			return
		}
	}
	t.Errorf("%s: got %v, want one of %v", what, err, targets)
}

func summarize(b []byte) string {
	if len(b) <= 40 {
		return strconv.Quote(string(b))
	}
	return strconv.Quote(string(b[:40])) + "... (" + strconv.Itoa(len(b)) + " bytes)"
}

// pattern returns n bytes of deterministic, non-repeating-looking data.
func pattern(n int) []byte {
	b := make([]byte, n)
	x := uint32(2463534242)
	for i := range b {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		b[i] = byte(x)
	}
	return b
}
