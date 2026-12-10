package vfstest

import (
	"bytes"
	"fmt"
	"testing"
	"time"
	"unicode/utf8"

	"samuelks.com/switchyard/internal/vfs"
)

var coreTests = []test{
	{name: "Info", fn: testInfo},
	{name: "StatDir", fn: testStatDir},
	{name: "StatMissing", fn: testStatMissing},
	{name: "InvalidPaths", fn: testInvalidPaths},
	{name: "CreateRead", fn: testCreateRead},
	{name: "CreateLarge", fn: testCreateLarge},
	{name: "CreateReplace", fn: testCreateReplace},
	{name: "CreateExclusive", fn: testCreateExclusive},
	{name: "CreateErrors", fn: testCreateErrors},
	{name: "CreateModTime", fn: testCreateModTime},
	{name: "CreateMode", fn: testCreateMode},
	{name: "CreateOffset", fn: testCreateOffset},
	{name: "OpenRange", fn: testOpenRange},
	{name: "OpenErrors", fn: testOpenErrors},
	{name: "Mkdir", fn: testMkdir},
	{name: "List", fn: testList},
	{name: "ListMany", fn: testListMany},
	{name: "ListErrors", fn: testListErrors},
	{name: "Remove", fn: testRemove},
	{name: "Names", fn: testNames},
	{name: "Closed", fn: testClosed},
}

func testInfo(t *testing.T, h *harness) {
	info := h.fs.Info()
	if info.Scheme == "" {
		t.Error("empty scheme")
	}
	if err := vfs.CheckPath("home", info.Home); err != nil {
		t.Errorf("home: %v", err)
	}
	if info.Caps.MaxConns < 0 {
		t.Errorf("MaxConns = %d", info.Caps.MaxConns)
	}
}

func testStatDir(t *testing.T, h *harness) {
	e := h.stat(h.dir)
	if !e.IsDir() || e.Path != h.dir || !e.Mode.IsDir() {
		t.Errorf("stat %s = %+v", h.dir, e)
	}
	root := h.stat("/")
	if !root.IsDir() || root.Name != "/" {
		t.Errorf("stat / = %+v", root)
	}
}

func testStatMissing(_ *testing.T, h *harness) {
	h.wantNotExist(h.path("missing"))
	h.wantNotExist(h.path("missing", "child"))
}

func testInvalidPaths(t *testing.T, h *harness) {
	ctx := t.Context()
	for _, p := range []string{"", "relative", h.dir + "/", h.dir + "/./x", h.dir + "/../x"} {
		_, err := h.fs.Stat(ctx, p)
		wantErr(t, fmt.Sprintf("stat %q", p), err, vfs.ErrInvalid)
		for _, err := range h.fs.List(ctx, p) {
			wantErr(t, fmt.Sprintf("list %q", p), err, vfs.ErrInvalid)
		}
		_, err = h.fs.Open(ctx, p, vfs.OpenOptions{})
		wantErr(t, fmt.Sprintf("open %q", p), err, vfs.ErrInvalid)
		_, err = h.fs.Create(ctx, p, vfs.CreateOptions{})
		wantErr(t, fmt.Sprintf("create %q", p), err, vfs.ErrInvalid)
		wantErr(t, fmt.Sprintf("mkdir %q", p), h.fs.Mkdir(ctx, p), vfs.ErrInvalid)
		wantErr(t, fmt.Sprintf("remove %q", p), h.fs.Remove(ctx, p), vfs.ErrInvalid)
	}
}

func testCreateRead(t *testing.T, h *harness) {
	p := h.path("hello.txt")
	h.write(p, []byte("hello"))
	e := h.stat(p)
	if e.Type != vfs.TypeFile || e.Size != 5 || e.Name != "hello.txt" || !e.Mode.IsRegular() {
		t.Errorf("stat = %+v", e)
	}
	h.wantContent(p, []byte("hello"))

	empty := h.path("empty")
	h.write(empty, nil)
	if e := h.stat(empty); e.Size != 0 {
		t.Errorf("empty file size = %d", e.Size)
	}
	h.wantContent(empty, nil)
}

func testCreateLarge(t *testing.T, h *harness) {
	p := h.path("large")
	data := pattern(3<<20 + 123)
	h.write(p, data, vfs.CreateOptions{Size: int64(len(data))})
	if e := h.stat(p); e.Size != int64(len(data)) {
		t.Errorf("size = %d, want %d", e.Size, len(data))
	}
	h.wantContent(p, data)
}

func testCreateReplace(_ *testing.T, h *harness) {
	p := h.path("f")
	h.write(p, []byte("first, longer"))
	h.write(p, []byte("second"))
	h.wantContent(p, []byte("second"))
}

func testCreateExclusive(t *testing.T, h *harness) {
	p := h.path("f")
	h.write(p, []byte("x"), vfs.CreateOptions{Exclusive: true})
	err := h.tryWrite(p, []byte("y"), vfs.CreateOptions{Exclusive: true})
	wantErr(t, "exclusive create of existing file", err, vfs.ErrExist)
	h.wantContent(p, []byte("x"))
}

func testCreateErrors(t *testing.T, h *harness) {
	err := h.tryWrite(h.path("missing", "f"), []byte("x"), vfs.CreateOptions{})
	wantErr(t, "create in missing directory", err, vfs.ErrNotExist)

	sub := h.path("sub")
	h.mkdir(sub)
	err = h.tryWrite(sub, []byte("x"), vfs.CreateOptions{})
	wantErr(t, "create over directory", err, vfs.ErrIsDir)

	file := h.path("file")
	h.write(file, nil)
	err = h.tryWrite(vfs.Join(file, "child"), []byte("x"), vfs.CreateOptions{})
	wantErrAny(t, "create under a file", err, vfs.ErrNotDir, vfs.ErrNotExist)

	// Abort discards a new file and leaves a replaced one unchanged.
	ctx := t.Context()
	p := h.path("aborted")
	w, err := h.fs.Create(ctx, p, vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}
	if err := w.Abort(); err != nil {
		t.Fatal(err)
	}
	h.wantNotExist(p)

	h.write(p, []byte("original"))
	w, err = h.fs.Create(ctx, p, vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("replacement")); err != nil {
		t.Fatal(err)
	}
	if err := w.Abort(); err != nil {
		t.Fatal(err)
	}
	h.wantContent(p, []byte("original"))
	h.wantOnly(h.dir, "sub", "file", "aborted")
}

func testCreateModTime(t *testing.T, h *harness) {
	if !h.caps().PreservesModTime {
		t.Skip("backend does not preserve mtime")
	}
	p := h.path("f")
	mtime := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	h.write(p, []byte("x"), vfs.CreateOptions{ModTime: mtime})
	if got := h.stat(p).ModTime; !got.Equal(mtime) {
		t.Errorf("mtime = %v, want %v", got, mtime)
	}
}

func testCreateMode(t *testing.T, h *harness) {
	if _, ok := vfs.As[vfs.Chmoder](h.fs); !ok {
		t.Skip("backend has no permission bits")
	}
	p := h.path("f")
	h.write(p, []byte("x"), vfs.CreateOptions{Mode: 0o600})
	if got := h.stat(p).Mode.Perm(); got != 0o600 {
		t.Errorf("mode = %v, want 0600", got)
	}
}

func testCreateOffset(t *testing.T, h *harness) {
	p := h.path("f")
	h.write(p, []byte("0123456789"))
	if !h.caps().CreateOffset {
		err := h.tryWrite(p, []byte("ab"), vfs.CreateOptions{Offset: 4})
		wantErr(t, "create with offset", err, vfs.ErrNotSupported)
		return
	}
	h.write(p, []byte("ab"), vfs.CreateOptions{Offset: 4})
	h.wantContent(p, []byte("0123ab"))

	err := h.tryWrite(p, []byte("x"), vfs.CreateOptions{Offset: 7})
	wantErr(t, "offset past end", err, vfs.ErrInvalid)
	err = h.tryWrite(h.path("missing"), []byte("x"), vfs.CreateOptions{Offset: 1})
	wantErr(t, "offset on missing file", err, vfs.ErrNotExist)

	// Abort keeps at least the first Offset bytes.
	w, err := h.fs.Create(t.Context(), p, vfs.CreateOptions{Offset: 2})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("zz")); err != nil {
		t.Fatal(err)
	}
	if err := w.Abort(); err != nil {
		t.Fatal(err)
	}
	if got := h.read(p); !bytes.HasPrefix(got, []byte("01")) {
		t.Errorf("after abort: %q, want prefix \"01\"", got)
	}
}

func testOpenRange(t *testing.T, h *harness) {
	p := h.path("f")
	h.write(p, []byte("0123456789"))
	if got := h.read(p, vfs.OpenOptions{Length: 4}); string(got) != "0123" {
		t.Errorf("length 4: %q", got)
	}
	if !h.caps().OpenOffset {
		_, err := h.tryRead(p, vfs.OpenOptions{Offset: 3})
		wantErr(t, "open with offset", err, vfs.ErrNotSupported)
		return
	}
	tests := []struct {
		opts vfs.OpenOptions
		want string
	}{
		{vfs.OpenOptions{Offset: 3}, "3456789"},
		{vfs.OpenOptions{Offset: 3, Length: 4}, "3456"},
		{vfs.OpenOptions{Offset: 8, Length: 10}, "89"},
		{vfs.OpenOptions{Offset: 10}, ""},
		{vfs.OpenOptions{Offset: 20}, ""},
	}
	for _, tt := range tests {
		if got := h.read(p, tt.opts); string(got) != tt.want {
			t.Errorf("%+v: %q, want %q", tt.opts, got, tt.want)
		}
	}
}

func testOpenErrors(t *testing.T, h *harness) {
	_, err := h.tryRead(h.path("missing"), vfs.OpenOptions{})
	wantErr(t, "open missing file", err, vfs.ErrNotExist)
	_, err = h.tryRead(h.dir, vfs.OpenOptions{})
	wantErr(t, "open directory", err, vfs.ErrIsDir)
}

func testMkdir(t *testing.T, h *harness) {
	ctx := t.Context()
	p := h.path("sub")
	h.mkdir(p)
	if e := h.stat(p); !e.IsDir() {
		t.Errorf("stat = %+v", e)
	}
	wantErr(t, "mkdir existing directory", h.fs.Mkdir(ctx, p), vfs.ErrExist)
	h.mkdir(h.path("sub", "nested"))

	file := h.path("file")
	h.write(file, nil)
	wantErr(t, "mkdir over file", h.fs.Mkdir(ctx, file), vfs.ErrExist)
	wantErr(t, "mkdir missing parent", h.fs.Mkdir(ctx, h.path("a", "b")), vfs.ErrNotExist)
	wantErrAny(t, "mkdir under file", h.fs.Mkdir(ctx, vfs.Join(file, "x")), vfs.ErrNotDir, vfs.ErrNotExist)
}

func testList(t *testing.T, h *harness) {
	if got := h.list(h.dir); len(got) != 0 {
		t.Errorf("empty directory lists %d entries", len(got))
	}
	h.write(h.path("a"), []byte("aa"))
	h.write(h.path("b"), []byte("bbbb"))
	h.mkdir(h.path("c"))
	h.write(h.path("c", "inner"), nil)

	got := h.list(h.dir)
	if len(got) != 3 {
		t.Fatalf("listed %v, want a, b, c", keys(got))
	}
	if e := got["a"]; e.Type != vfs.TypeFile || e.Size != 2 {
		t.Errorf("a = %+v", e)
	}
	if e := got["b"]; e.Type != vfs.TypeFile || e.Size != 4 {
		t.Errorf("b = %+v", e)
	}
	if e := got["c"]; e.Type != vfs.TypeDir {
		t.Errorf("c = %+v", e)
	}
	// List agrees with Stat.
	for name, e := range got {
		s := h.stat(e.Path)
		if s.Type != e.Type || (e.Type == vfs.TypeFile && s.Size != e.Size) || s.ID != e.ID {
			t.Errorf("%s: list %+v, stat %+v", name, e, s)
		}
	}
}

func testListMany(t *testing.T, h *harness) {
	const n = 300
	for i := range n {
		h.write(h.path(fmt.Sprintf("file-%03d", i)), nil)
	}
	if got := h.list(h.dir); len(got) != n {
		t.Errorf("listed %d entries, want %d", len(got), n)
	}
}

func testListErrors(t *testing.T, h *harness) {
	ctx := t.Context()
	for name, tc := range map[string]struct {
		p    string
		want error
	}{
		"missing": {h.path("missing"), vfs.ErrNotExist},
		"file":    {h.path("file"), vfs.ErrNotDir},
	} {
		if name == "file" {
			h.write(tc.p, nil)
		}
		var n int
		for e, err := range h.fs.List(ctx, tc.p) {
			n++
			if n > 1 {
				t.Errorf("list %s: yielded after an error: %+v, %v", name, e, err)
				break
			}
			wantErr(t, "list "+name, err, tc.want)
		}
		if n == 0 {
			t.Errorf("list %s yielded nothing, want an error", name)
		}
	}
}

func testRemove(t *testing.T, h *harness) {
	ctx := t.Context()
	file := h.path("file")
	h.write(file, []byte("x"))
	if err := h.fs.Remove(ctx, file); err != nil {
		t.Fatal(err)
	}
	h.wantNotExist(file)
	wantErr(t, "remove missing", h.fs.Remove(ctx, file), vfs.ErrNotExist)

	dir := h.path("dir")
	h.mkdir(dir)
	h.write(vfs.Join(dir, "child"), nil)
	wantErr(t, "remove non-empty directory", h.fs.Remove(ctx, dir), vfs.ErrNotEmpty)
	if err := h.fs.Remove(ctx, vfs.Join(dir, "child")); err != nil {
		t.Fatal(err)
	}
	if err := h.fs.Remove(ctx, dir); err != nil {
		t.Fatal(err)
	}
	h.wantNotExist(dir)
}

func testNames(t *testing.T, h *harness) {
	names := []string{
		"with space", " leading space", "trailing.", "-dash", "ünïcödé", "日本語", "emoji 🙂",
		"#hash?query%25&amp*", "a:b", "'quote\"",
	}
	if !h.opts.NoInvalidUTF8 {
		names = append(names, "bad\xff\xfe")
	}
	for _, name := range names {
		p := h.path(name)
		if err := h.tryWrite(p, []byte(name), vfs.CreateOptions{}); err != nil {
			t.Errorf("create %q: %v", name, err)
			continue
		}
		h.wantContent(p, []byte(name))
	}
	got := h.list(h.dir)
	for _, name := range names {
		if _, ok := got[name]; !ok {
			t.Errorf("%q (valid UTF-8: %v) missing from listing %q", name, utf8.ValidString(name), keys(got))
		}
	}
}

func testClosed(t *testing.T, h *harness) {
	if err := h.fs.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := h.fs.Stat(t.Context(), h.dir)
	wantErr(t, "stat after close", err, vfs.ErrClosed)
}

func keys(m map[string]vfs.Entry) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
