package tui

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/exp/teatest/v2"

	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/command"
	"samuelks.com/switchyard/internal/config"
	"samuelks.com/switchyard/internal/core"
	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

const (
	termW = 100
	termH = 30
)

// harness runs the TUI over mem sites "a" and "b" (and "plain", without a trash).
type harness struct {
	t      *testing.T
	tm     *teatest.TestModel
	m      *model
	stores map[string]*mem.Store
	sites  *fakeSites
}

type plainFS struct{ vfs.FS }

// fakeSites keeps sites in memory.
type fakeSites struct {
	mu      sync.Mutex
	sites   map[string]config.Site
	secrets map[string]string
}

func (f *fakeSites) Sites() (map[string]config.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.sites), nil
}

func (f *fakeSites) AddSite(name string, s config.Site) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.sites[name]; ok {
		return errors.New("site exists")
	}
	f.sites[name] = s
	return nil
}

func (f *fakeSites) RemoveSite(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.sites, name)
	return nil
}

func (f *fakeSites) SetSecret(name string, v secret.Value) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v.IsZero() {
		delete(f.secrets, name)
	} else {
		f.secrets[name] = v.Reveal()
	}
	return nil
}

func newHarness(t *testing.T, files map[string][]string) *harness {
	t.Helper()
	h := &harness{
		t:      t,
		stores: map[string]*mem.Store{"a": mem.NewStore(), "b": mem.NewStore(), "plain": mem.NewStore()},
		sites: &fakeSites{
			sites:   map[string]config.Site{"a": {Type: "mem"}, "b": {Type: "mem"}, "plain": {Type: "mem"}},
			secrets: map[string]string{},
		},
	}
	for site, specs := range files {
		h.files(site, specs...)
	}
	reg := registry.New()
	reg.Register("mem", func(_ context.Context, cfg registry.SiteConfig, _ registry.Prompter) (vfs.FS, error) {
		st, ok := h.stores[cfg.Name]
		if !ok {
			return nil, vfs.ErrNotExist
		}
		if cfg.Name == "plain" {
			return plainFS{st.NewFS()}, nil
		}
		return st.NewFS(), nil
	})
	resolve := func(site string) (registry.SiteConfig, error) {
		sites, _ := h.sites.Sites()
		if _, ok := sites[site]; !ok {
			return registry.SiteConfig{}, vfs.ErrNotExist
		}
		return registry.SiteConfig{Name: site, Scheme: "mem"}, nil
	}
	quiet := slog.New(slog.DiscardHandler)
	eng := engine.New(engine.Options{Registry: reg, Resolve: resolve,
		Transfer: transfer.Options{RetryDelay: time.Millisecond, ProgressInterval: 10 * time.Millisecond, Logger: quiet}})
	sess, err := core.New(core.Options{
		Engine: eng, CacheDir: t.TempDir(), StateDir: t.TempDir(), Sites: h.sites, Logger: quiet,
		TrashFallback: transfer.FallbackFail,
		Start:         []vfs.Location{{Site: "a", Path: "/"}, {Site: "b", Path: "/"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	reg2 := command.Builtin()
	km, err := command.Load("mc", "", reg2)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.m = newModel(ctx, Options{
		Session: sess, Keymap: km, Commands: reg2, Schemes: []string{"mem", "sftp"},
		Locate: func(s, _ string) (vfs.Location, error) {
			site, p, ok := strings.Cut(s, ":")
			if !ok {
				return vfs.Location{}, errors.New("want site:path")
			}
			if p == "" {
				p = "/"
			}
			return vfs.Location{Site: site, Path: p}, nil
		},
		Now: func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) },
	})
	h.tm = teatest.NewTestModel(t, h.m, teatest.WithInitialTermSize(termW, termH))
	t.Cleanup(func() {
		_ = h.tm.Quit() // the program may have quit already
		h.tm.WaitFinished(t, teatest.WithFinalTimeout(5*time.Second))
		cancel()
		sess.Close()
		eng.Close()
	})
	h.waitFor("panels listed", func(s string) bool { return strings.Contains(s, "a:/") && !strings.Contains(s, "…") })
	return h
}

func (h *harness) files(site string, specs ...string) {
	h.t.Helper()
	ctx := h.t.Context()
	fsys := h.stores[site].NewFS()
	for _, spec := range specs {
		name, data, isFile := strings.Cut(spec, "=")
		p := "/" + strings.TrimSuffix(name, "/")
		if err := mkdirAll(ctx, fsys, vfs.Dir(p)); err != nil {
			h.t.Fatal(err)
		}
		if !isFile {
			if err := mkdirAll(ctx, fsys, p); err != nil {
				h.t.Fatal(err)
			}
			continue
		}
		w, err := fsys.Create(ctx, p, vfs.CreateOptions{})
		if err != nil {
			h.t.Fatal(err)
		}
		if _, err := io.WriteString(w, data); err != nil {
			h.t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			h.t.Fatal(err)
		}
	}
}

func mkdirAll(ctx context.Context, fsys vfs.FS, p string) error {
	if p == "/" {
		return nil
	}
	if err := mkdirAll(ctx, fsys, vfs.Dir(p)); err != nil {
		return err
	}
	if err := fsys.Mkdir(ctx, p); err != nil && !errors.Is(err, vfs.ErrExist) {
		return err
	}
	return nil
}

func (h *harness) read(site, p string) (string, error) {
	r, err := h.stores[site].NewFS().Open(h.t.Context(), p, vfs.OpenOptions{})
	if err != nil {
		return "", err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	return string(b), err
}

// screen returns the screen as plain text.
func (h *harness) screen() string {
	h.t.Helper()
	ch := make(chan string, 1)
	h.tm.Send(probeMsg{ch})
	select {
	case s := <-ch:
		return s
	case <-time.After(5 * time.Second):
		h.t.Fatal("the program stopped answering")
		return ""
	}
}

func (h *harness) waitFor(what string, cond func(string) bool) string {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s := h.screen()
		if cond(s) {
			return s
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s; screen:\n%s", what, s)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (h *harness) waitText(texts ...string) string {
	h.t.Helper()
	return h.waitFor(strings.Join(texts, ", "), func(s string) bool {
		for _, t := range texts {
			if !strings.Contains(s, t) {
				return false
			}
		}
		return true
	})
}

func (h *harness) waitGone(text string) {
	h.t.Helper()
	h.waitFor("no "+text, func(s string) bool { return !strings.Contains(s, text) })
}

var keyCodes = map[string]rune{
	"enter": tea.KeyEnter, "esc": tea.KeyEscape, "tab": tea.KeyTab, "space": tea.KeySpace,
	"up": tea.KeyUp, "down": tea.KeyDown, "left": tea.KeyLeft, "right": tea.KeyRight,
	"backspace": tea.KeyBackspace, "delete": tea.KeyDelete, "insert": tea.KeyInsert,
	"home": tea.KeyHome, "end": tea.KeyEnd, "pgup": tea.KeyPgUp, "pgdown": tea.KeyPgDown,
	"f1": tea.KeyF1, "f2": tea.KeyF2, "f3": tea.KeyF3, "f4": tea.KeyF4, "f5": tea.KeyF5,
	"f6": tea.KeyF6, "f7": tea.KeyF7, "f8": tea.KeyF8, "f9": tea.KeyF9, "f10": tea.KeyF10,
}

// press sends keys named like "shift+f8", "ctrl+p", "esc", or "x".
func (h *harness) press(keys ...string) {
	h.t.Helper()
	for _, name := range keys {
		var k tea.Key
		parts := strings.Split(name, "+")
		base := parts[len(parts)-1]
		for _, mod := range parts[:len(parts)-1] {
			switch mod {
			case "shift":
				k.Mod |= tea.ModShift
			case "ctrl":
				k.Mod |= tea.ModCtrl
			case "alt":
				k.Mod |= tea.ModAlt
			default:
				h.t.Fatalf("bad key %q", name)
			}
		}
		if code, ok := keyCodes[base]; ok {
			k.Code = code
			if base == "space" {
				k.Text = " "
			}
		} else {
			k.Code = []rune(base)[0]
			if k.Mod == 0 {
				k.Text = base
			}
		}
		if got := tea.KeyPressMsg(k).String(); got != name {
			h.t.Fatalf("key %q reads as %q", name, got)
		}
		h.tm.Send(tea.KeyPressMsg(k))
	}
}

func (h *harness) typeText(s string) {
	for _, r := range s {
		h.tm.Send(tea.KeyPressMsg(tea.Key{Code: r, Text: string(r)}))
	}
}

// cursorTo moves panel p's cursor to name.
func (h *harness) cursorTo(name string) {
	h.t.Helper()
	h.m.sess.CursorTo(h.m.active, name)
	h.tm.Send(eventMsg(core.Event{Kind: core.EventPanel, Panel: h.m.active}))
}

func TestLayout(t *testing.T) {
	h := newHarness(t, map[string][]string{
		"a": {"docs/", "notes.txt=hello", "日本語の名前.txt=x", "cafe\u0301=y", "bad\x1b[31mname=z", "dir2/"},
		"b": {"other=1"},
	})
	s := h.waitText("a:/", "b:/", "docs/", "notes.txt", "other", "Copy", "Delete", "Quit")
	lines := strings.Split(s, "\n")
	if len(lines) != termH {
		t.Errorf("screen has %d lines, want %d", len(lines), termH)
	}
	for i, l := range lines {
		if w := width(l); w != termW {
			t.Errorf("line %d is %d cells wide, want %d: %q", i, w, termW, l)
		}
	}
	if !strings.Contains(s, `bad\x1b[31mname`) {
		t.Errorf("control characters aren't escaped:\n%s", s)
	}
	// The right borders line up whatever the names hold.
	col := -1
	for _, l := range lines[2:10] {
		i := strings.Index(l, "│")
		j := strings.Index(l[i+1:], "│")
		if j < 0 {
			continue
		}
		c := width(l[:i+1+j])
		if col >= 0 && c != col {
			t.Errorf("border at cell %d, want %d: %q", c, col, l)
		}
		col = c
	}
}

func TestCopyAndRefresh(t *testing.T) {
	h := newHarness(t, map[string][]string{"a": {"f=data", "g=more"}})
	h.cursorTo("f")
	h.press("insert", "insert") // selects f and g
	h.waitText("2 selected")
	h.press("f5")
	h.waitText("Copy 2 items to:", "b:/")
	h.press("enter")
	h.waitText("Copy 2 items finished: 2 files")
	if got, err := h.read("b", "/g"); err != nil || got != "more" {
		t.Errorf("b:/g = %q, %v", got, err)
	}
	h.press("tab")
	h.waitText("││ f ", "││ g ")
}

func TestEscDigitChord(t *testing.T) {
	h := newHarness(t, map[string][]string{"a": {"f=data"}})
	h.cursorTo("f")
	h.press("esc", "5")
	h.waitText("Copy “f” to:")
	h.press("esc")
	h.waitGone("Copy “f” to:")
	h.press("alt+c")
	h.waitText("Copy “f” to:")
}

func TestDelete(t *testing.T) {
	h := newHarness(t, map[string][]string{"a": {"keep=1", "trash=2", "gone=3"}, "b": {"x=1"}})
	h.cursorTo("trash")
	h.press("f8")
	h.waitText("Move to Trash: “trash”?")
	h.press("enter")
	h.waitText("Delete “trash” finished")
	if got := h.stores["a"].Trashed(); !slices.Equal(got, []string{"/trash"}) {
		t.Errorf("trashed %v", got)
	}

	// Permanent deletes focus Cancel first.
	h.cursorTo("gone")
	h.press("shift+f8")
	h.waitText("permanently? This can't be undone.")
	h.press("enter")
	h.waitGone("can't be undone")
	if _, err := h.read("a", "/gone"); err != nil {
		t.Fatal("enter on the default button deleted the file")
	}
	h.press("shift+f8")
	h.waitText("can't be undone")
	h.press("left", "enter")
	h.waitText("Delete “gone” finished")
	if _, err := h.read("a", "/gone"); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("gone still there: %v", err)
	}
}

func TestMkdirRenameAndPalette(t *testing.T) {
	h := newHarness(t, nil)
	h.press("f7")
	h.waitText("Make directory")
	h.typeText("new")
	h.press("enter")
	h.waitText("new/")
	h.press("shift+f6")
	h.waitText("Rename “new” to:")
	h.press("backspace", "backspace", "backspace")
	h.typeText("renamed")
	h.press("enter")
	h.waitText("renamed/")

	h.press("ctrl+p")
	h.waitText("Commands")
	h.typeText("make dir")
	h.press("enter")
	h.waitText("Make directory")
	h.press("esc")
	h.waitGone("Make directory")
}

func TestPrompt(t *testing.T) {
	h := newHarness(t, map[string][]string{"a": {"f=new"}, "b": {"f=old"}})
	h.cursorTo("f")
	h.press("f5")
	h.waitText("If it exists", "‹ ask ›")
	h.press("enter")
	h.waitText("overwrite", "skip")
	s := h.screen()
	if !strings.Contains(s, "Choose:") {
		t.Fatalf("no choice list:\n%s", s)
	}
	// Move up to "overwrite" from the default.
	for i := 0; !strings.Contains(h.screen(), "▸ overwrite"); i++ {
		if i == 20 {
			t.Fatalf("can't choose overwrite:\n%s", h.screen())
		}
		h.press("up")
	}
	h.press("enter")
	h.waitText("finished: 1 file")
	if got, _ := h.read("b", "/f"); got != "new" {
		t.Errorf("b:/f = %q", got)
	}
}

func TestViewer(t *testing.T) {
	h := newHarness(t, map[string][]string{"a": {"text=line one\n\tindented\nline three\n", "bin=\x00\x01\x02ABC"}})
	h.cursorTo("text")
	h.press("f3")
	h.waitText("line one", "        indented", "text, wrapped")
	h.press("f4")
	h.waitText("00000000  6c 69 6e 65")
	h.press("esc")
	h.waitGone("00000000")
	h.cursorTo("bin")
	h.press("enter")
	h.waitText("00000000  00 01 02 41 42 43", "...ABC")
	h.press("f10")
	h.waitText("Copy", "Delete")
}

func TestSyncPreview(t *testing.T) {
	h := newHarness(t, map[string][]string{"a": {"src/same=1", "src/new=2"}, "b": {"dst/same=1", "dst/extra=3"}})
	h.cursorTo("src")
	h.press("enter")
	h.waitText("a:/src")
	h.press("alt+y")
	h.waitText("Sync", "Preview")
	// Destination field: replace b:/ with b:/dst.
	h.press("end")
	h.typeText("dst")
	h.press("tab", "tab", "space", "tab", "space") // mirror, permanent
	h.press("enter")
	h.waitText("Sync preview", "copy    /dst/new", "delete  /dst/extra", "will be deleted permanently")
	h.press("left", "enter")
	h.waitText("finished")
	if _, err := h.read("b", "/dst/extra"); !errors.Is(err, vfs.ErrNotExist) {
		t.Errorf("extra still there: %v", err)
	}
	if got, _ := h.read("b", "/dst/new"); got != "2" {
		t.Errorf("new = %q", got)
	}
}

func TestQueue(t *testing.T) {
	h := newHarness(t, map[string][]string{"a": {"f=data"}})
	h.cursorTo("f")
	h.press("f5", "enter")
	h.waitText("finished")
	h.press("alt+j")
	h.waitText("Jobs", "completed", "a:/f → b:/")
	h.press("enter")
	h.waitText("Job 1")
	h.press("enter")
	h.press("esc")
	h.waitGone("Jobs")
}

func TestSites(t *testing.T) {
	h := newHarness(t, nil)
	h.press("alt+o")
	h.waitText("Sites", "plain")
	h.press("a")
	h.waitText("Add site", "Name")
	h.typeText("box")
	h.press("tab", "tab") // keep type sftp
	h.typeText("example.com")
	h.press("tab", "tab", "tab", "tab") // to the password
	h.typeText("pw")
	h.press("enter")
	h.waitText("box", "sftp", "example.com")
	sites, _ := h.sites.Sites()
	if s := sites["box"]; s.Type != "sftp" || s.Host != "example.com" {
		t.Errorf("saved %+v", s)
	}
	if h.sites.secrets["box"] != "pw" {
		t.Errorf("secrets = %v", h.sites.secrets)
	}
	// Enter on a site opens it in the panel.
	h.press("home", "enter")
	h.waitText("a:/", "Copy")
}

func TestQuitAsksWithActiveJobs(t *testing.T) {
	h := newHarness(t, nil)
	h.tm.Send(eventMsg(core.Event{Kind: core.EventJob, Job: &engine.JobState{ID: "9", State: transfer.StateRunning}}))
	h.press("f10")
	h.waitText("1 job is still running")
	h.press("tab", "enter") // Cancel
	h.waitGone("still running")
	h.press("f10", "enter")
	h.tm.WaitFinished(t, teatest.WithFinalTimeout(5*time.Second))
}

func TestPanelSummaryAge(t *testing.T) {
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		age  time.Duration
		want string
	}{
		{30 * time.Second, "0 entries"},
		{5 * time.Minute, "0 entries · listed 5m ago"},
		{3 * time.Hour, "0 entries · listed 3h ago"},
		{72 * time.Hour, "0 entries · listed 3d ago"},
	} {
		if got := panelSummary(core.PanelState{Listed: now.Add(-tc.age)}, now); got != tc.want {
			t.Errorf("age %v: %q, want %q", tc.age, got, tc.want)
		}
	}
}
