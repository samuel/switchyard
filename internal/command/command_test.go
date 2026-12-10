package command

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseKey(t *testing.T) {
	for in, want := range map[string]string{
		"F5":           "f5",
		"Shift-F8":     "shift+f8",
		"shift+ctrl+R": "ctrl+shift+r",
		"A":            "A",
		"alt+c":        "alt+c",
		"Esc":          "esc",
		"escape":       "esc",
		" ":            "space",
		"*":            "*",
		"+":            "+",
		"alt++":        "alt++",
		"ctrl+-":       "ctrl+-",
		"PageDown":     "pgdown",
		"ctrl+\\":      "ctrl+\\",
		"é":            "é",
	} {
		got, err := ParseKey(in)
		if err != nil || got != want {
			t.Errorf("ParseKey(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "ctrl+", "f0", "f25", "hyperspace", "ctrl+foo"} {
		if got, err := ParseKey(in); err == nil {
			t.Errorf("ParseKey(%q) = %q, want an error", in, got)
		}
	}
	if got, err := ParseSeq(" Esc  5 "); err != nil || got != "esc 5" {
		t.Errorf("ParseSeq = %q, %v", got, err)
	}
}

func TestDisplay(t *testing.T) {
	for in, want := range map[string]string{
		"shift+f8": "Shift-F8",
		"esc 5":    "Esc 5",
		"ctrl+r":   "Ctrl-R",
		"alt++":    "Alt-+",
		"+":        "+",
		"pgdown":   "PgDn",
		"space":    "Space",
	} {
		if got := Display(in); got != want {
			t.Errorf("Display(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRegistry(t *testing.T) {
	reg := Builtin()
	if _, ok := reg.Get(PanelCopy); !ok {
		t.Fatal("panel.copy missing")
	}
	if err := reg.Add(Command{ID: PanelCopy, Contexts: []Context{Panel}}); err == nil {
		t.Error("duplicate accepted")
	}
	for _, bad := range []Command{
		{ID: "", Contexts: []Context{Panel}},
		{ID: "action:x", Contexts: []Context{Panel}},
		{ID: "x", Contexts: nil},
		{ID: "x", Contexts: []Context{"nowhere"}},
	} {
		if err := reg.Add(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if id, ok := IsAction(ActionID("mem.fill")); !ok || id != "mem.fill" {
		t.Errorf("IsAction = %q, %v", id, ok)
	}
}

func TestPresetHasNoConflicts(t *testing.T) {
	k, err := Preset("mc", Builtin())
	if err != nil {
		t.Fatal(err)
	}
	if c := k.Conflicts(); len(c) > 0 {
		t.Errorf("conflicts: %+v", c)
	}
	// Every F-key command has another binding.
	for _, ctx := range Contexts {
		for _, b := range k.Bindings(ctx) {
			if !strings.HasPrefix(b.Keys, "f") && !strings.HasPrefix(b.Keys, "shift+f") {
				continue
			}
			if len(k.KeysFor(ctx, b.Command)) < 2 {
				t.Errorf("%s: %s (%s) has only an F-key", ctx, b.Command, b.Keys)
			}
		}
	}
	if got := k.KeysFor(Panel, PanelDeletePermanent); !slices.Equal(got, []string{"alt+d", "shift+f8"}) {
		t.Errorf("permanent delete keys = %v", got)
	}
	if _, err := Preset("emacs", Builtin()); err == nil {
		t.Error("unknown preset accepted")
	}
}

func TestApply(t *testing.T) {
	k, err := Preset("mc", Builtin())
	if err != nil {
		t.Fatal(err)
	}
	err = k.Apply("keymap.toml", []byte(`
[panel]
"Ctrl-R" = "panel.hidden"
"f8" = ""
"g g" = "nav.home"
"g" = "nav.end"
"ctrl+u" = "action:mem.fill"

[global]
"ctrl+q" = "app.quit"
`))
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := k.Lookup(Panel, "ctrl+r"); id != PanelHidden {
		t.Errorf("ctrl+r = %q", id)
	}
	if id, ok := k.Lookup(Panel, "f8"); ok {
		t.Errorf("f8 still bound to %q", id)
	}
	if id, _ := k.Lookup(Viewer, "ctrl+q"); id != AppQuit {
		t.Errorf("global binding in viewer = %q", id)
	}
	if _, ok := k.Lookup(Dialog, "ctrl+q"); ok {
		t.Error("global binding reached a dialog")
	}
	c := k.Conflicts()
	if len(c) != 1 || c[0].Keys != "g" {
		t.Errorf("conflicts = %+v", c)
	}

	for _, bad := range []string{
		"[panel]\n\"f5\" = \"no.such\"\n",
		"[panel]\n\"f5\" = \"viewer.hex\"\n",
		"[nowhere]\n\"f5\" = \"app.quit\"\n",
		"[panel]\n\"hyperspace\" = \"app.quit\"\n",
		"[panel]\n\"F5\" = \"panel.copy\"\n\"f5\" = \"panel.move\"\n",
		"[viewer]\n\"x\" = \"action:mem.fill\"\n",
		"[panel\n",
	} {
		k, _ := Preset("mc", Builtin())
		if err := k.Apply("keymap.toml", []byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), KeymapFileName)
	k, err := Load("mc", path, Builtin())
	if err != nil {
		t.Fatal(err)
	}
	if id, _ := k.Lookup(Panel, "f5"); id != PanelCopy {
		t.Fatalf("f5 = %q", id)
	}
	if err := os.WriteFile(path, []byte("[panel]\nf5 = \"panel.move\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if k, err = Load("mc", path, Builtin()); err != nil {
		t.Fatal(err)
	}
	if id, _ := k.Lookup(Panel, "f5"); id != PanelMove {
		t.Errorf("f5 = %q after override", id)
	}
	if err := os.WriteFile(path, []byte("[panel]\nf5 = 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load("mc", path, Builtin()); err == nil || !strings.Contains(err.Error(), "keymap.toml") {
		t.Errorf("bad file: %v", err)
	}
}

func TestResolver(t *testing.T) {
	k, err := Preset("mc", Builtin())
	if err != nil {
		t.Fatal(err)
	}
	if err := k.Apply("k", []byte("[panel]\n\"g g\" = \"nav.home\"\n")); err != nil {
		t.Fatal(err)
	}
	r := NewResolver(k)
	check := func(ctx Context, key string, want Result) {
		t.Helper()
		got := r.Key(ctx, key)
		if !slices.Equal(got.Commands, want.Commands) || got.Pending != want.Pending || got.Unbound != want.Unbound {
			t.Errorf("%s %q = %+v, want %+v", ctx, key, got, want)
		}
	}
	check(Panel, "f5", Result{Commands: []string{PanelCopy}})
	check(Panel, "esc", Result{Pending: true})
	if r.Pending() != "esc" {
		t.Errorf("pending = %q", r.Pending())
	}
	check(Panel, "5", Result{Commands: []string{PanelCopy}})
	check(Panel, "esc", Result{Pending: true})
	check(Panel, "0", Result{Commands: []string{AppQuit}})
	check(Panel, "g", Result{Pending: true})
	check(Panel, "g", Result{Commands: []string{NavHome}})
	// A key that doesn't continue the chord is resolved on its own.
	check(Panel, "g", Result{Pending: true})
	check(Panel, "f7", Result{Commands: []string{PanelMkdir}})
	check(Panel, "z", Result{Unbound: true})

	// In the viewer, Esc both closes and starts global chords, so it waits.
	check(Viewer, "esc", Result{Pending: true})
	if got := r.Timeout(); !slices.Equal(got.Commands, []string{ViewerClose}) {
		t.Errorf("timeout = %+v", got)
	}
	check(Viewer, "esc", Result{Pending: true})
	check(Viewer, "down", Result{Commands: []string{ViewerClose, NavDown}})
	check(Viewer, "esc", Result{Pending: true})
	check(Viewer, "0", Result{Commands: []string{ViewerClose}})

	// Dialogs don't see global bindings, so Esc acts at once.
	check(Dialog, "esc", Result{Commands: []string{DialogCancel}})
	check(Dialog, "f10", Result{Unbound: true})

	// Changing context drops a pending chord.
	check(Panel, "esc", Result{Pending: true})
	check(Dialog, "enter", Result{Commands: []string{DialogOK}})
	if got := r.Timeout(); len(got.Commands) != 0 {
		t.Errorf("timeout after reset = %+v", got)
	}
}
