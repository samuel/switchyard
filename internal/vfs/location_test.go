package vfs

import (
	"runtime"
	"strings"
	"testing"
)

func TestParseLocation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local path cases use Unix paths")
	}
	sites := map[string]string{"web": "/var/www", "a": "/home/a"}
	opts := ParseOptions{
		Site: func(name string) (string, bool) {
			base, ok := sites[name]
			return base, ok
		},
		Cwd: "/work",
	}
	tests := []struct {
		in   string
		want Location
	}{
		{"file:///Users/me", Location{LocalSite, "/Users/me"}},
		{"file://localhost/tmp/x/", Location{LocalSite, "/tmp/x"}},
		{"FILE:///a%20b", Location{LocalSite, "/a b"}},
		{"sftp://host", Location{"sftp://host", "/"}},
		{"sftp://deploy@example.com:22/var/log", Location{"sftp://deploy@example.com:22", "/var/log"}},
		{"sftp://h/a%23b%3Fc%20d", Location{"sftp://h", "/a#b?c d"}},
		{"sftp://h/bad%FF", Location{"sftp://h", "/bad\xff"}},
		{"sftp://[::1]:2222/x", Location{"sftp://[::1]:2222", "/x"}},
		{"web:/etc", Location{"web", "/etc"}},
		{"web:logs/today", Location{"web", "/var/www/logs/today"}},
		{"web:", Location{"web", "/var/www"}},
		{"web:a%20b", Location{"web", "/var/www/a%20b"}},
		{"nosite:/x", Location{LocalSite, "/work/nosite:/x"}},
		{"./a:b", Location{LocalSite, "/work/a:b"}},
		{"a:b", Location{"a", "/home/a/b"}},
		{"/abs/path", Location{LocalSite, "/abs/path"}},
		{"rel/../x", Location{LocalSite, "/work/x"}},
		{"name with spaces", Location{LocalSite, "/work/name with spaces"}},
	}
	for _, tt := range tests {
		got, err := ParseLocation(tt.in, opts)
		if err != nil {
			t.Errorf("ParseLocation(%q): %v", tt.in, err)
			continue
		}
		if got != tt.want {
			t.Errorf("ParseLocation(%q) = %+v, want %+v", tt.in, got, tt.want)
		}
	}
}

func TestParseLocationErrors(t *testing.T) {
	tests := map[string]string{
		"":                     "empty",
		"sftp://h/a?b":         "%3F",
		"sftp://h/a#b":         "%23",
		"sftp://h/a#":          "%23",
		"sftp:///path":         "missing host",
		"file://otherhost/x":   "host",
		"sftp://u:hunter2@h/x": "passwords",
		"relative/without/cwd": "working directory",
		"sftp://h/%zz":         "invalid",
	}
	for in, want := range tests {
		_, err := ParseLocation(in, ParseOptions{})
		if err == nil {
			t.Errorf("ParseLocation(%q): expected an error", in)
			continue
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("ParseLocation(%q) = %v, want mention of %q", in, err, want)
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("ParseLocation(%q) error leaks the password: %v", in, err)
		}
	}
}

func TestLocationString(t *testing.T) {
	tests := []struct {
		loc  Location
		want string
	}{
		{Location{LocalSite, "/Users/me"}, "file:///Users/me"},
		{Location{"sftp://deploy@h:22", "/a b/c#d?e"}, "sftp://deploy@h:22/a%20b/c%23d%3Fe"},
		{Location{"web", "/a b"}, "web:/a b"},
	}
	for _, tt := range tests {
		if got := tt.loc.String(); got != tt.want {
			t.Errorf("%+v.String() = %q, want %q", tt.loc, got, tt.want)
		}
		if strings.Contains(tt.loc.Site, "://") {
			back, err := ParseLocation(tt.want, ParseOptions{})
			if err != nil || back != tt.loc {
				t.Errorf("round trip of %q = %+v, %v", tt.want, back, err)
			}
		}
	}
	if got := (Location{"web", "/"}).Scheme(); got != "" {
		t.Errorf("Scheme of a named site = %q", got)
	}
	if got := (Location{"sftp://h", "/"}).Scheme(); got != "sftp" {
		t.Errorf("Scheme = %q", got)
	}
}
