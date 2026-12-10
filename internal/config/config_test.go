package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/vfs/registry"
)

func TestLoadMissing(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), FileName))
	if err != nil {
		t.Fatal(err)
	}
	if want := Default(); !reflect.DeepEqual(*c, want) {
		t.Errorf("got %+v, want defaults", c)
	}
}

func TestParse(t *testing.T) {
	c, err := Parse("config.toml", []byte(`
[daemon]
mode = "off"
idle_timeout = "90s"

[delete]
trash_fallback = "fail"

[transfer]
concurrency = 8

[sites.web]
type = "sftp"
host = "example.com"
port = 2222
user = "deploy"
path = "/var/www"
[sites.web.options]
compress = "yes"

[sites."my docs"]
type = "file"
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Daemon.Mode != "off" || time.Duration(c.Daemon.IdleTimeout) != 90*time.Second {
		t.Errorf("daemon %+v", c.Daemon)
	}
	if c.Delete.Default != "trash" || c.Delete.TrashFallback != "fail" {
		t.Errorf("delete %+v", c.Delete)
	}
	if c.Transfer.Concurrency != 8 || c.Transfer.PerSiteConcurrency != 2 || !c.Transfer.PreserveMtime {
		t.Errorf("transfer %+v", c.Transfer)
	}
	got, ok := c.SiteConfig("web")
	want := registry.SiteConfig{Name: "web", Scheme: "sftp", Host: "example.com", Port: 2222, User: "deploy", Path: "/var/www", Options: map[string]string{"compress": "yes"}}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("site web = %+v", got)
	}
	if base, ok := c.SiteBase("my docs"); !ok || base != "/" {
		t.Errorf("SiteBase = %q, %v", base, ok)
	}
	if base, ok := c.SiteBase("web"); !ok || base != "/var/www" {
		t.Errorf("SiteBase = %q, %v", base, ok)
	}
	if _, ok := c.SiteBase("nope"); ok {
		t.Error("unknown site found")
	}
	if n := len(c.SiteConfigs()); n != 2 {
		t.Errorf("%d sites", n)
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct{ in, want string }{
		{"[daemon]\nmood = 1\n", "config.toml:2: unknown key daemon.mood"},
		{"[daemon\n", "config.toml:1:"},
		{"[daemon]\nidle_timeout = \"soon\"\n", `invalid duration "soon"`},
		{"[delete]\ndefault = \"shred\"\n", `delete.default: "shred" is not one of trash, permanent`},
		{"[transfer]\nconcurrency = 0\n", "transfer.concurrency: must be positive"},
		{"[sites.x]\nhost = \"h\"\n", "sites.x: type is required"},
		{"[sites.x]\ntype = \"file\"\npath = \"rel\"\n", `sites.x: path "rel" must be absolute`},
		{"[sites.\"a:b\"]\ntype = \"file\"\n", `invalid site name "a:b"`},
	}
	for _, tt := range tests {
		_, err := Parse("config.toml", []byte(tt.in))
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%q: error %v, want %q", tt.in, err, tt.want)
		}
	}
}

func TestAddRemoveSite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", FileName)
	if err := AddSite(path, "docs", Site{Type: "file", Path: "/Users/me/Documents"}); err != nil {
		t.Fatal(err)
	}
	if err := AddSite(path, "web site", Site{Type: "sftp", Host: "example.com", Port: 22, User: "d\"q", Options: map[string]string{"b": "2", "a key": "1"}}); err != nil {
		t.Fatal(err)
	}
	if err := AddSite(path, "docs", Site{Type: "file"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("duplicate add: %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if s := c.Sites["web site"]; s.User != `d"q` || s.Options["a key"] != "1" {
		t.Errorf("site %+v", s)
	}

	if err := RemoveSite(path, "docs"); err != nil {
		t.Fatal(err)
	}
	if err := RemoveSite(path, "docs"); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("second remove: %v", err)
	}
	c, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := c.Sites["docs"]; ok || len(c.Sites) != 1 {
		t.Errorf("sites %v", c.Sites)
	}
}

func TestRemoveSiteKeepsComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	const in = `# Settings
[delete]
default = "trash"

[sites.web]
type = "sftp" # trailing
host = "a"
[sites.web.options]
x = "1"

# Documents on disk.
[sites.'docs']
type = "file"
`
	if err := os.WriteFile(path, []byte(in), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RemoveSite(path, "web"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const want = `# Settings
[delete]
default = "trash"

# Documents on disk.
[sites.'docs']
type = "file"
`
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("mode not kept: %v %v", fi.Mode(), err)
	}
	// Removing the last section leaves no blank lines behind.
	if err := RemoveSite(path, "docs"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "# Settings\n[delete]\ndefault = \"trash\"\n" {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestRemoveSiteInline(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(path, []byte("[sites]\nweb = { type = \"file\" }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveSite(path, "web"); err == nil || !strings.Contains(err.Error(), "by hand") {
		t.Errorf("inline remove: %v", err)
	}
}

func TestHeaderKey(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"[a]", []string{"a"}},
		{"  [ a . \"b.c\" . 'd' ]  # x", []string{"a", "b.c", "d"}},
		{"[[a.b]]", []string{"a", "b"}},
		{"a = 1", nil},
		{"[a", nil},
		{"[a] b", nil},
	}
	for _, tt := range tests {
		got, ok := headerKey(tt.in)
		if ok != (tt.want != nil) || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("headerKey(%q) = %q, %v", tt.in, got, ok)
		}
	}
}
