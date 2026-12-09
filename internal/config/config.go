// Package config loads the TOML config: settings and site definitions.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// FileName is the config file's name in the config directory.
const FileName = "config.toml"

// Config is the parsed config file.
type Config struct {
	UI       UI              `toml:"ui"`
	Daemon   Daemon          `toml:"daemon"`
	Delete   Delete          `toml:"delete"`
	Cache    Cache           `toml:"cache"`
	Transfer Transfer        `toml:"transfer"`
	Sites    map[string]Site `toml:"sites"`
}

// UI holds frontend settings.
type UI struct {
	ShowHidden bool   `toml:"show_hidden"`
	Keymap     string `toml:"keymap"`
}

// Daemon holds background daemon settings.
type Daemon struct {
	Mode        string   `toml:"mode"` // auto, off, or required
	Socket      string   `toml:"socket"`
	IdleTimeout Duration `toml:"idle_timeout"`
	WaitTimeout Duration `toml:"wait_timeout"`
}

// Delete holds delete defaults.
type Delete struct {
	Default       string `toml:"default"`        // trash or permanent
	TrashFallback string `toml:"trash_fallback"` // ask, permanent, or fail
}

// Cache holds listing cache settings.
type Cache struct {
	MaxEntries             int      `toml:"max_entries"`
	PollInterval           Duration `toml:"poll_interval"`
	PollIntervalAggressive Duration `toml:"poll_interval_aggressive"`
}

// Transfer holds transfer engine settings.
type Transfer struct {
	Concurrency        int    `toml:"concurrency"`
	PerSiteConcurrency int    `toml:"per_site_concurrency"`
	PreserveMtime      bool   `toml:"preserve_mtime"`
	PartialSuffix      string `toml:"partial_suffix"`
}

// Site is a configured site.
type Site struct {
	Type    string            `toml:"type"` // the backend scheme: "file", "sftp", ...
	Host    string            `toml:"host"`
	Port    int               `toml:"port"`
	User    string            `toml:"user"`
	Path    string            `toml:"path"` // base path for relative locations
	Options map[string]string `toml:"options"`
}

// Duration is a time.Duration written as a string such as "5m".
type Duration time.Duration

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return fmt.Errorf("invalid duration %q", b)
	}
	*d = Duration(v)
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) {
	return []byte(time.Duration(d).String()), nil
}

// Default returns the settings used when the file or a key is missing.
func Default() Config {
	return Config{
		UI:       UI{Keymap: "mc"},
		Daemon:   Daemon{Mode: "auto", IdleTimeout: Duration(5 * time.Minute), WaitTimeout: Duration(30 * time.Second)},
		Delete:   Delete{Default: "trash", TrashFallback: "ask"},
		Cache:    Cache{MaxEntries: 500000, PollInterval: Duration(30 * time.Second)},
		Transfer: Transfer{Concurrency: 4, PerSiteConcurrency: 2, PreserveMtime: true, PartialSuffix: ".switchyard-partial"},
	}
}

// Load reads the config file at path. A missing file gives the defaults.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		c := Default()
		return &c, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return Parse(path, data)
}

// Parse parses and validates config data; name appears in errors.
func Parse(name string, data []byte) (*Config, error) {
	c := Default()
	dec := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, decodeError(name, err)
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return &c, nil
}

func decodeError(name string, err error) error {
	if strict, ok := errors.AsType[*toml.StrictMissingError](err); ok {
		var msgs []string
		for _, e := range strict.Errors {
			row, _ := e.Position()
			msgs = append(msgs, fmt.Sprintf("%s:%d: unknown key %s", name, row, strings.Join(e.Key(), ".")))
		}
		return errors.New(strings.Join(msgs, "\n"))
	}
	if de, ok := errors.AsType[*toml.DecodeError](err); ok {
		row, col := de.Position()
		return fmt.Errorf("%s:%d:%d: %s", name, row, col, de.Error())
	}
	return fmt.Errorf("%s: %w", name, err)
}

// Validate checks values that decoding alone does not.
func (c *Config) Validate() error {
	var errs []error
	oneOf := func(key, v string, allowed ...string) {
		if !slices.Contains(allowed, v) {
			errs = append(errs, fmt.Errorf("%s: %q is not one of %s", key, v, strings.Join(allowed, ", ")))
		}
	}
	positive := func(key string, v int) {
		if v <= 0 {
			errs = append(errs, fmt.Errorf("%s: must be positive", key))
		}
	}
	oneOf("daemon.mode", c.Daemon.Mode, "auto", "off", "required")
	oneOf("delete.default", c.Delete.Default, "trash", "permanent")
	oneOf("delete.trash_fallback", c.Delete.TrashFallback, "ask", "permanent", "fail")
	positive("transfer.concurrency", c.Transfer.Concurrency)
	positive("transfer.per_site_concurrency", c.Transfer.PerSiteConcurrency)
	positive("cache.max_entries", c.Cache.MaxEntries)
	if c.Transfer.PartialSuffix == "" || strings.Contains(c.Transfer.PartialSuffix, "/") {
		errs = append(errs, errors.New("transfer.partial_suffix: must be non-empty and contain no '/'"))
	}
	for _, name := range slices.Sorted(maps.Keys(c.Sites)) {
		if err := CheckSiteName(name); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := c.Sites[name].check(); err != nil {
			errs = append(errs, fmt.Errorf("sites.%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// CheckSiteName reports whether name can name a site: it must not be empty, contain ':' or
// '/', or start with '.', so it never reads as a URI or a local path.
func CheckSiteName(name string) error {
	if name == "" || strings.ContainsAny(name, ":/\\") || strings.HasPrefix(name, ".") || strings.TrimSpace(name) != name {
		return fmt.Errorf("invalid site name %q: must be non-empty, not start with '.', and contain no ':', '/', '\\', or surrounding spaces", name)
	}
	return nil
}

func (s Site) check() error {
	if s.Type == "" {
		return errors.New("type is required")
	}
	if s.Port < 0 || s.Port > 65535 {
		return fmt.Errorf("port %d out of range", s.Port)
	}
	if s.Path != "" && !strings.HasPrefix(s.Path, "/") {
		return fmt.Errorf("path %q must be absolute", s.Path)
	}
	return nil
}

// SiteConfig returns the connection settings for site name.
func (c *Config) SiteConfig(name string) (registry.SiteConfig, bool) {
	s, ok := c.Sites[name]
	if !ok {
		return registry.SiteConfig{}, false
	}
	return registry.SiteConfig{
		Name: name, Scheme: s.Type, Host: s.Host, Port: s.Port, User: s.User,
		Path: s.Path, Options: s.Options,
	}, true
}

// SiteConfigs returns every site's connection settings by name.
func (c *Config) SiteConfigs() map[string]registry.SiteConfig {
	out := make(map[string]registry.SiteConfig, len(c.Sites))
	for name := range c.Sites {
		out[name], _ = c.SiteConfig(name)
	}
	return out
}

// SiteBase reports whether name is a configured site and returns its base path, for
// vfs.ParseOptions.Site.
func (c *Config) SiteBase(name string) (string, bool) {
	s, ok := c.Sites[name]
	if !ok {
		return "", false
	}
	if s.Path == "" {
		return "/", true
	}
	return vfs.Clean(s.Path), true
}
