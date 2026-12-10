package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"samuelks.com/switchyard/internal/config"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/vfs"
)

func (a *app) sitesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sites",
		Short: "Manage configured sites",
		Long:  "Manage the sites in the config file. Without a subcommand, list them.",
		Args:  exactArgs(0),
		RunE: func(*cobra.Command, []string) error {
			return a.sitesList()
		},
	}
	cmd.AddCommand(
		&cobra.Command{
			Use:   "list",
			Short: "List configured sites",
			Args:  exactArgs(0),
			RunE: func(*cobra.Command, []string) error {
				return a.sitesList()
			},
		},
		a.sitesAddCmd(),
		&cobra.Command{
			Use:   "rm <name>",
			Short: "Remove a site and its stored secret",
			Args:  exactArgs(1),
			RunE: func(_ *cobra.Command, args []string) error {
				return a.sitesRm(args[0])
			},
		},
		&cobra.Command{
			Use:   "test <name>",
			Short: "Connect to a site and list its base path",
			Args:  exactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				name := args[0]
				cfg, err := a.config()
				if err != nil {
					return err
				}
				base, ok := cfg.SiteBase(name)
				if !ok {
					return fmt.Errorf("site %q does not exist", name)
				}
				fsys, err := a.fs(cmd.Context(), vfs.Location{Site: name, Path: base})
				if err != nil {
					return err
				}
				e, err := vfs.StatFollow(cmd.Context(), fsys, base)
				if err != nil {
					return err
				}
				if !e.IsDir() {
					return fmt.Errorf("%s: %w", base, vfs.ErrNotDir)
				}
				var n int
				for _, err := range fsys.List(cmd.Context(), base) {
					if err != nil {
						return fmt.Errorf("listing %s: %w", display(base), err)
					}
					n++
				}
				if a.opts.json {
					return writeJSON(a.stdout, map[string]any{"name": name, "ok": true, "entries": n})
				}
				fmt.Fprintf(a.stdout, "%s: ok, %s holds %d %s\n", display(name), display(base), n, plural(int64(n), "entry", "entries"))
				return nil
			},
		},
	)
	return cmd
}

// siteURI is a site's connection settings as a URI.
func siteURI(s config.Site) string {
	u := url.URL{Scheme: s.Type, Host: s.Host, Path: s.Path}
	if s.Port != 0 {
		u.Host += ":" + strconv.Itoa(s.Port)
	}
	if s.User != "" {
		u.User = url.User(s.User)
	}
	if u.Host == "" {
		// url.URL drops the empty authority; keep "file:///path".
		return s.Type + "://" + u.EscapedPath()
	}
	return u.String()
}

type siteJSON struct {
	Name    string            `json:"name"`
	Type    string            `json:"type"`
	Host    string            `json:"host,omitempty"`
	Port    int               `json:"port,omitempty"`
	User    string            `json:"user,omitempty"`
	Path    string            `json:"path,omitempty"`
	Options map[string]string `json:"options,omitempty"`
}

func (a *app) sitesList() error {
	cfg, err := a.config()
	if err != nil {
		return err
	}
	names := slices.Sorted(maps.Keys(cfg.Sites))
	if a.opts.json {
		out := []siteJSON{}
		for _, n := range names {
			s := cfg.Sites[n]
			out = append(out, siteJSON{Name: n, Type: s.Type, Host: s.Host, Port: s.Port, User: s.User, Path: s.Path, Options: s.Options})
		}
		return writeJSON(a.stdout, out)
	}
	if len(names) == 0 {
		fmt.Fprintf(a.stderr, "No sites configured; add one with '%s sites add'.\n", a.name)
		return nil
	}
	rows := [][]string{{"NAME", "TYPE", "LOCATION"}}
	for _, n := range names {
		s := cfg.Sites[n]
		rows = append(rows, []string{display(n), display(s.Type), display(siteURI(s))})
	}
	table(a.stdout, rows, nil)
	return nil
}

func (a *app) sitesAddCmd() *cobra.Command {
	var opts []string
	var password bool
	cmd := &cobra.Command{
		Use:   "add [flags] <name> <uri>",
		Short: "Add a site",
		Long: `Add a site to the config file. The URI gives the backend and where to connect:
file:///Users/me/Documents, or sftp://deploy@example.com:22/var/www. The URI's path
is the site's base path, against which relative locations ("name:dir") resolve; without
one it is "/".

--password stores a password, or an SFTP key's passphrase, in the system keychain.
It is read from the terminal, or as a line from standard input.`,
		Example: "  yard sites add docs file:///Users/me/Documents",
		Args:    exactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := config.CheckSiteName(name); err != nil {
				return usageError{err}
			}
			site, err := a.parseSiteURI(args[1])
			if err != nil {
				return err
			}
			for _, kv := range opts {
				k, v, ok := strings.Cut(kv, "=")
				if !ok || k == "" {
					return usagef("--opt %q: want key=value", kv)
				}
				if site.Options == nil {
					site.Options = map[string]string{}
				}
				site.Options[k] = v
			}
			path, err := a.configPath()
			if err != nil {
				return err
			}
			var pw secret.Value
			if password {
				if pw, err = a.readPassword(cmd.Context(), name); err != nil {
					return err
				}
			}
			if err := config.AddSite(path, name, site); err != nil {
				return err
			}
			if password {
				if err := a.secrets.Set(secret.SiteRef(name), pw); err != nil {
					return fmt.Errorf("storing the password (the site was added): %w", err)
				}
			}
			if !a.opts.json {
				fmt.Fprintf(a.stderr, "Added site %s to %s\n", display(name), display(path))
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&opts, "opt", nil, "backend option as key=value (repeatable)")
	cmd.Flags().BoolVar(&password, "password", false, "store a password or key passphrase in the keychain")
	return cmd
}

// readPassword reads a site's password from the terminal, or a line from stdin.
func (a *app) readPassword(ctx context.Context, name string) (secret.Value, error) {
	var s string
	var err error
	if a.stdinTTY {
		fmt.Fprintf(a.stderr, "Password for %s: ", display(name))
		s, err = a.readSecret()
		fmt.Fprintln(a.stderr)
	} else {
		s, err = a.readLine(ctx)
	}
	if err != nil {
		return secret.Value{}, fmt.Errorf("reading the password: %w", err)
	}
	if s == "" {
		return secret.Value{}, usagef("empty password")
	}
	return secret.New(s), nil
}

// parseSiteURI turns "scheme://[user@]host[:port][/path]" into a site.
func (a *app) parseSiteURI(s string) (config.Site, error) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Opaque != "" || !strings.Contains(s, "://") {
		return config.Site{}, usagef("invalid site URI %q: want scheme://[user@]host[:port][/path]", s)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return config.Site{}, usagef("invalid site URI %q: write '?' as %%3F and '#' as %%23", s)
	}
	if _, ok := u.User.Password(); ok {
		return config.Site{}, usagef("invalid site URI %s: passwords in URIs are not allowed", u.Redacted())
	}
	site := config.Site{Type: strings.ToLower(u.Scheme), Host: u.Hostname(), User: u.User.Username()}
	if !slices.Contains(a.registry().Schemes(), site.Type) {
		return config.Site{}, usagef("unknown site type %q (known: %s)", site.Type, strings.Join(a.registry().Schemes(), ", "))
	}
	if p := u.Port(); p != "" {
		if site.Port, err = strconv.Atoi(p); err != nil {
			return config.Site{}, usagef("invalid site URI %q: bad port", s)
		}
	}
	if u.Path != "" && u.Path != "/" {
		site.Path = vfs.Clean(u.Path)
	}
	if site.Type == "file" && site.Host != "" && site.Host != "localhost" {
		return config.Site{}, usagef("invalid site URI %q: file URIs name no host", s)
	}
	if site.Type == "file" {
		site.Host = ""
	}
	return site, nil
}

func (a *app) sitesRm(name string) error {
	path, err := a.configPath()
	if err != nil {
		return err
	}
	if err := config.RemoveSite(path, name); err != nil {
		return err
	}
	if err := a.secrets.Delete(secret.SiteRef(name)); err != nil && !errors.Is(err, secret.ErrNotFound) {
		fmt.Fprintf(a.stderr, "%s: warning: removing the stored secret: %v\n", a.name, err)
	}
	if !a.opts.json {
		fmt.Fprintf(a.stderr, "Removed site %s\n", display(name))
	}
	return nil
}
