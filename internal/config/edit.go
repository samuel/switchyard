package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// AddSite appends a [sites.<name>] table to the config file at path, creating the file
// if needed. The rest of the file, comments included, is kept as written.
func AddSite(path, name string, site Site) error {
	if err := CheckSiteName(name); err != nil {
		return err
	}
	if err := site.check(); err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read config: %w", err)
	}
	before, err := Parse(path, data)
	if err != nil {
		return err
	}
	if _, ok := before.Sites[name]; ok {
		return fmt.Errorf("site %q already exists", name)
	}
	var b bytes.Buffer
	b.Write(data)
	if len(data) > 0 {
		if !bytes.HasSuffix(data, []byte("\n")) {
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}
	writeSite(&b, name, site)
	want := cloneConfig(before)
	if want.Sites == nil {
		want.Sites = make(map[string]Site)
	}
	want.Sites[name] = site
	return replace(path, b.Bytes(), want)
}

// RemoveSite deletes the [sites.<name>] table and its subtables from the config file at
// path, keeping the rest of the file as written.
func RemoveSite(path, name string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("site %q does not exist", name)
	}
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	before, err := Parse(path, data)
	if err != nil {
		return err
	}
	if _, ok := before.Sites[name]; !ok {
		return fmt.Errorf("site %q does not exist", name)
	}
	lines := strings.SplitAfter(string(data), "\n")
	var out strings.Builder
	removed := false
	for i := 0; i < len(lines); {
		key, ok := headerKey(lines[i])
		if !ok || len(key) < 2 || key[0] != "sites" || key[1] != name {
			out.WriteString(lines[i])
			i++
			continue
		}
		removed = true
		// Drop the comments just above the header, which belong to it, and the blank
		// lines separating it from what comes before; one is put back if anything
		// follows.
		kept := out.String()
		comments := true
		for kept != "" {
			i := strings.LastIndex(strings.TrimSuffix(kept, "\n"), "\n") + 1
			last := kept[i:]
			if comments && isComment(last) {
				kept = kept[:i]
				continue
			}
			comments = false
			if strings.TrimSpace(last) != "" {
				break
			}
			kept = kept[:i]
		}
		out.Reset()
		out.WriteString(kept)
		// Drop the section up to the next header, keeping the comments just above it.
		end := i + 1
		for end < len(lines) {
			if _, ok := headerKey(lines[end]); ok {
				break
			}
			end++
		}
		keep := end
		for keep > i+1 && isComment(lines[keep-1]) {
			keep--
		}
		if end < len(lines) && out.Len() > 0 {
			out.WriteString("\n")
		}
		for _, l := range lines[keep:end] {
			out.WriteString(l)
		}
		i = end
	}
	want := cloneConfig(before)
	delete(want.Sites, name)
	if !removed {
		return fmt.Errorf("site %q is not defined in a [sites.%s] table; remove it from %s by hand", name, quoteKey(name), path)
	}
	return replace(path, []byte(out.String()), want)
}

// replace writes data to path atomically after checking that it parses to want.
func replace(path string, data []byte, want *Config) error {
	got, err := Parse(path, data)
	if err != nil || !reflect.DeepEqual(normalize(got), normalize(want)) {
		return fmt.Errorf("could not update %s safely; edit it by hand", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	tmp := f.Name()
	mode := fs.FileMode(0o600)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Chmod(mode)
	}
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		os.Remove(tmp) // best-effort cleanup; the write error matters
		return fmt.Errorf("write config: %w", werr)
	}
	return nil
}

func cloneConfig(c *Config) *Config {
	out := *c
	out.Sites = maps.Clone(c.Sites)
	return &out
}

// normalize makes empty and nil maps compare equal.
func normalize(c *Config) Config {
	out := *c
	if len(out.Sites) == 0 {
		out.Sites = nil
		return out
	}
	out.Sites = make(map[string]Site, len(c.Sites))
	for k, s := range c.Sites {
		if len(s.Options) == 0 {
			s.Options = nil
		}
		out.Sites[k] = s
	}
	return out
}

func writeSite(b *bytes.Buffer, name string, s Site) {
	fmt.Fprintf(b, "[sites.%s]\n", quoteKey(name))
	fmt.Fprintf(b, "type = %s\n", quoteString(s.Type))
	if s.Host != "" {
		fmt.Fprintf(b, "host = %s\n", quoteString(s.Host))
	}
	if s.Port != 0 {
		fmt.Fprintf(b, "port = %d\n", s.Port)
	}
	if s.User != "" {
		fmt.Fprintf(b, "user = %s\n", quoteString(s.User))
	}
	if s.Path != "" {
		fmt.Fprintf(b, "path = %s\n", quoteString(s.Path))
	}
	if len(s.Options) > 0 {
		b.WriteString("options = {")
		for i, k := range slices.Sorted(maps.Keys(s.Options)) {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(b, " %s = %s", quoteKey(k), quoteString(s.Options[k]))
		}
		b.WriteString(" }\n")
	}
}

func isBareKey(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

func quoteKey(s string) string {
	if isBareKey(s) {
		return s
	}
	return quoteString(s)
}

// quoteString returns s as a TOML basic string.
func quoteString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f || r == utf8.RuneError:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func isComment(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "#")
}

// headerKey parses a table header line ("[a.b]" or "[[a.b]]") into its key parts.
func headerKey(line string) ([]string, bool) {
	t := strings.TrimSpace(line)
	if !strings.HasPrefix(t, "[") {
		return nil, false
	}
	t = strings.TrimPrefix(t, "[")
	array := strings.HasPrefix(t, "[")
	if array {
		t = t[1:]
	}
	var parts []string
	for {
		t = strings.TrimLeft(t, " \t")
		var part string
		switch {
		case strings.HasPrefix(t, `"`):
			end := 1
			for end < len(t) && t[end] != '"' {
				if t[end] == '\\' {
					end++
				}
				end++
			}
			if end >= len(t) {
				return nil, false
			}
			v, err := strconv.Unquote(t[:end+1])
			if err != nil {
				return nil, false
			}
			part, t = v, t[end+1:]
		case strings.HasPrefix(t, "'"):
			end := strings.IndexByte(t[1:], '\'')
			if end < 0 {
				return nil, false
			}
			part, t = t[1:end+1], t[end+2:]
		default:
			end := 0
			for end < len(t) && isBareKey(t[end:end+1]) {
				end++
			}
			if end == 0 {
				return nil, false
			}
			part, t = t[:end], t[end:]
		}
		parts = append(parts, part)
		t = strings.TrimLeft(t, " \t")
		if strings.HasPrefix(t, ".") {
			t = t[1:]
			continue
		}
		closing := "]"
		if array {
			closing = "]]"
		}
		if !strings.HasPrefix(t, closing) {
			return nil, false
		}
		rest := strings.TrimSpace(t[len(closing):])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return nil, false
		}
		return parts, true
	}
}
