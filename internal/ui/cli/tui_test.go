package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"samuelks.com/switchyard/internal/config"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/ui/tui"
	"samuelks.com/switchyard/internal/vfs"
)

func TestKeys(t *testing.T) {
	h := newHarness(t)
	h.run("keys", "--context", "viewer")
	if err := os.WriteFile(filepath.Join(h.dir, "config", "keymap.toml"), []byte(`
[viewer]
"x" = "viewer.close"
"q" = ""

[panel]
"ctrl+k" = "panel.mkdir"
"f5" = "action:mem.fill"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	h.run("keys", "--context", "viewer")
	h.run("--json", "keys", "--context", "panel")
	if err := os.WriteFile(filepath.Join(h.dir, "config", "keymap.toml"), []byte("[panel]\n\"f5\" = \"no.such\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.run("keys")
	h.check("keys")
}

// A bare run starts the TUI on a terminal, with sites stored in the config file and
// secrets in the secret store.
func TestTUIWiring(t *testing.T) {
	h := newHarness(t)
	var got tui.Options
	h.tweak = func(e *env) {
		e.stdoutTTY = true
		e.cacheDir = func() (string, error) { return filepath.Join(h.dir, "cache"), nil }
		e.tui = func(ctx context.Context, opts tui.Options) error {
			got = opts
			store := opts.Session.SiteStore()
			if err := store.AddSite("box", config.Site{Type: "mem", Path: "/in"}); err != nil {
				t.Error(err)
			}
			if err := store.SetSecret("box", secret.New("pw")); err != nil {
				t.Error(err)
			}
			loc, err := opts.Locate("box:x", "")
			if err != nil || loc != (vfs.Location{Site: "box", Path: "/in/x"}) {
				t.Errorf("locate box:x = %v, %v", loc, err)
			}
			if err := h.store.NewFS().Mkdir(ctx, "/in"); err != nil {
				t.Error(err)
			}
			if n, err := opts.Session.TestSite(ctx, "box"); err != nil || n != 0 {
				t.Errorf("test site: %d, %v", n, err)
			}
			if st := opts.Session.Panel(0); st.Location.Site != vfs.LocalSite {
				t.Errorf("panel 0 at %v", st.Location)
			}
			return store.SetSecret("box", secret.Value{})
		}
	}
	r := h.exec(context.Background(), "", true)
	if r.code != exitOK {
		t.Fatalf("run: %+v", r)
	}
	if got.Session == nil || got.Keymap == nil || len(got.Editor) == 0 {
		t.Errorf("options = %+v", got)
	}
	b, err := os.ReadFile(filepath.Join(h.dir, "config", "config.toml"))
	if err != nil || !strings.Contains(string(b), "[sites.box]") {
		t.Errorf("config.toml = %s, %v", b, err)
	}
	if _, err := h.secrets.Get(secret.SiteRef("box")); err == nil {
		t.Error("secret not removed")
	}
}
