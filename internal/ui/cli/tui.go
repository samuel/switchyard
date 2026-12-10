package cli

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/spf13/cobra"

	"samuelks.com/switchyard/internal/config"
	"samuelks.com/switchyard/internal/core"
	"samuelks.com/switchyard/internal/logging"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/ui/tui"
	"samuelks.com/switchyard/internal/vfs"
)

// runTUI starts the full-screen interface, or prints help when stdin or stdout is not a
// terminal.
func (a *app) runTUI(cmd *cobra.Command) error {
	if !a.stdinTTY || !a.stdoutTTY {
		return cmd.Help()
	}
	ctx := cmd.Context()
	if a.logDir != nil {
		if dir, err := a.logDir(); err == nil {
			closer, err := logging.SetupFile(dir, "tui", a.level)
			if err != nil {
				return err
			}
			defer closer.Close()
		}
	}
	a.tuiMode = true
	a.spawnOK = true
	cfg, err := a.config()
	if err != nil {
		return err
	}
	km, err := a.keymap()
	if err != nil {
		return err
	}
	eng, err := a.engine(ctx)
	if err != nil {
		return err
	}
	opts := core.Options{
		Engine:          eng,
		ShowHidden:      cfg.UI.ShowHidden,
		DeletePermanent: cfg.Delete.Default == "permanent",
		Sites:           siteStore{a},
		Logger:          slog.Default(),
		Start: []vfs.Location{
			{Site: vfs.LocalSite, Path: localPath(a.cwd)},
			{Site: vfs.LocalSite, Path: localPath(a.cwd)},
		},
	}
	if cfg.Delete.TrashFallback != "" {
		if opts.TrashFallback, err = transfer.ParseTrashFallback(cfg.Delete.TrashFallback); err != nil {
			return err
		}
	}
	if a.stateDir != nil {
		if opts.StateDir, err = a.stateDir(); err != nil {
			return err
		}
	}
	if a.cacheDir != nil {
		if opts.CacheDir, err = a.cacheDir(); err != nil {
			return err
		}
	}
	sess, err := core.New(opts)
	if err != nil {
		return err
	}
	defer sess.Close()
	return a.tui(ctx, tui.Options{
		Session: sess,
		Keymap:  km,
		Locate:  a.locate,
		Editor:  a.editor(),
		Shell:   a.shell(),
		Schemes: a.registry().Schemes(),
	})
}

// locate parses a location typed in the TUI, against the current config's sites.
func (a *app) locate(s, cwd string) (vfs.Location, error) {
	path, err := a.configPath()
	if err != nil {
		return vfs.Location{}, err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return vfs.Location{}, err
	}
	if cwd == "" {
		cwd = a.cwd
	}
	return vfs.ParseLocation(s, vfs.ParseOptions{Site: cfg.SiteBase, Cwd: cwd})
}

// editor is $VISUAL or $EDITOR split into words, else vi (notepad on Windows).
func (a *app) editor() []string {
	for _, v := range []string{"VISUAL", "EDITOR"} {
		if f := strings.Fields(a.getenv(v)); len(f) > 0 {
			return f
		}
	}
	if runtime.GOOS == "windows" {
		return []string{"notepad"}
	}
	return []string{"vi"}
}

// shell is $SHELL, else /bin/sh ($COMSPEC or cmd.exe on Windows).
func (a *app) shell() string {
	if runtime.GOOS == "windows" {
		if s := a.getenv("COMSPEC"); s != "" {
			return s
		}
		return "cmd.exe"
	}
	if s := a.getenv("SHELL"); s != "" {
		return s
	}
	return "/bin/sh"
}

// localPath turns an OS directory into a local backend path.
func localPath(dir string) string {
	l, err := vfs.ParseLocation(dir, vfs.ParseOptions{Cwd: dir})
	if err != nil || l.Site != vfs.LocalSite {
		return "/"
	}
	return l.Path
}

// siteStore edits the config file's sites and their stored secrets.
type siteStore struct{ a *app }

func (s siteStore) Sites() (map[string]config.Site, error) {
	path, err := s.a.configPath()
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	return cfg.Sites, nil
}

func (s siteStore) AddSite(name string, site config.Site) error {
	path, err := s.a.configPath()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return fmt.Errorf("create config directory: %w", err)
		}
	}
	return config.AddSite(path, name, site)
}

func (s siteStore) RemoveSite(name string) error {
	path, err := s.a.configPath()
	if err != nil {
		return err
	}
	return config.RemoveSite(path, name)
}

func (s siteStore) SetSecret(name string, v secret.Value) error {
	if v.IsZero() {
		if err := s.a.secrets.Delete(secret.SiteRef(name)); err != nil && !errors.Is(err, secret.ErrNotFound) {
			return err
		}
		return nil
	}
	return s.a.secrets.Set(secret.SiteRef(name), v)
}
