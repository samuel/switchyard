package vfs

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// LocalSite is the Site of local disk locations.
const LocalSite = "file://"

// Location is a path on a site. Site is either a configured site name ("web") or an ad-hoc
// connection URI without a path ("sftp://deploy@example.com:22", LocalSite). It is plain
// data, so it serializes over RPC and into job records.
type Location struct {
	Site string
	Path string // clean absolute backend path
}

// Scheme returns the scheme of an ad-hoc Site ("sftp", "file"), or "" for a configured site
// name.
func (l Location) Scheme() string {
	scheme, _, ok := strings.Cut(l.Site, "://")
	if !ok {
		return ""
	}
	return scheme
}

// String returns the user-facing form: "name:/path" for configured sites (path literal) and
// a URI with a percent-encoded path otherwise ("file:///Users/me", "sftp://host/a%20b").
func (l Location) String() string {
	if l.Scheme() == "" {
		return l.Site + ":" + l.Path
	}
	return l.Site + (&url.URL{Path: l.Path}).EscapedPath()
}

// ParseOptions supplies what ParseLocation needs to interpret user input.
type ParseOptions struct {
	// Site reports whether name is a configured site and returns its base path, against
	// which relative paths resolve. Nil means no sites are configured.
	Site func(name string) (base string, ok bool)
	// Cwd is the working directory (an OS path) for relative local paths.
	Cwd string
}

// ParseLocation parses user input:
//
//   - "scheme://[user@]host[:port]/path" is an ad-hoc connection; the path is
//     percent-decoded per RFC 3986, so '#' and '?' must be written %23 and %3F.
//     "file:///path" is a local path.
//   - "name:/path" or "name:path" is a configured site when opts.Site knows name; the path
//     is literal, and a relative one resolves against the site's base path.
//   - Anything else is a literal local path, relative to opts.Cwd. As with scp, "./a:b"
//     forces a local path when "a" is also a site name.
func ParseLocation(s string, opts ParseOptions) (Location, error) {
	if s == "" {
		return Location{}, errors.New("empty location")
	}
	if scheme, _, ok := strings.Cut(s, "://"); ok && validScheme(scheme) {
		return parseURI(s)
	}
	if name, p, ok := strings.Cut(s, ":"); ok && name != "" && !strings.Contains(name, "/") && opts.Site != nil {
		if base, ok := opts.Site(name); ok {
			if p == "" || p[0] != '/' {
				p = Join(Clean(base), p)
			}
			return Location{Site: name, Path: Clean(p)}, nil
		}
	}
	return parseLocal(s, opts.Cwd)
}

func parseURI(s string) (Location, error) {
	u, err := url.Parse(s)
	if err != nil {
		return Location{}, fmt.Errorf("invalid location %q: %w", s, err)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.HasSuffix(s, "#") {
		return Location{}, fmt.Errorf("invalid location %q: write '?' as %%3F and '#' as %%23 in paths", s)
	}
	if _, hasPass := u.User.Password(); hasPass {
		return Location{}, fmt.Errorf("invalid location %s: passwords in locations are not allowed", u.Redacted())
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "file" {
		if u.Host != "" && u.Host != "localhost" {
			return Location{}, fmt.Errorf("invalid location %q: file URIs must not name a host", s)
		}
		return Location{Site: LocalSite, Path: Clean(u.Path)}, nil
	}
	if u.Host == "" {
		return Location{}, fmt.Errorf("invalid location %q: missing host", s)
	}
	site := scheme + "://"
	if u.User != nil {
		site += u.User.String() + "@"
	}
	site += u.Host
	return Location{Site: site, Path: Clean(u.Path)}, nil
}

func parseLocal(s, cwd string) (Location, error) {
	p := s
	if !filepath.IsAbs(p) {
		if cwd == "" {
			return Location{}, fmt.Errorf("relative local path %q without a working directory", s)
		}
		p = filepath.Join(cwd, p)
	}
	return Location{Site: LocalSite, Path: LocalPath(p)}, nil
}

// LocalPath converts an absolute OS path to a backend path. On Windows the volume becomes
// the first element ("C:\a" is "/C:/a").
func LocalPath(osPath string) string {
	return Clean(filepath.ToSlash(osPath))
}

func validScheme(s string) bool {
	if s == "" || !isAlpha(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !isAlpha(c) && (c < '0' || c > '9') && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func isAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
