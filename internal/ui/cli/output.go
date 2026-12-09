package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"samuelks.com/switchyard/internal/vfs"
)

// statusLine is a progress line on a terminal, redrawn in place.
type statusLine struct {
	w       io.Writer
	enabled bool

	mu     sync.Mutex
	shown  bool
	paused bool
	last   time.Time
}

// set redraws the line, at most ten times a second unless force is set.
func (s *statusLine) set(line string, force bool) {
	if !s.enabled {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paused || !force && time.Since(s.last) < 100*time.Millisecond {
		return
	}
	s.last = time.Now()
	fmt.Fprint(s.w, "\r\x1b[K"+line)
	s.shown = true
}

// clear erases the line.
func (s *statusLine) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearLocked()
}

func (s *statusLine) clearLocked() {
	if s.shown {
		fmt.Fprint(s.w, "\r\x1b[K")
		s.shown = false
	}
}

// pause erases the line and keeps it hidden until resume, while a prompt is shown.
func (s *statusLine) pause() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearLocked()
	s.paused = true
}

func (s *statusLine) resume() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paused = false
}

// display escapes a name for a terminal: invalid UTF-8 and control characters become
// \xNN, so names can't corrupt the output or inject terminal sequences.
func display(s string) string {
	ok := true
	for _, r := range s {
		if r == utf8.RuneError || unicode.IsControl(r) {
			ok = false
			break
		}
	}
	if ok {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && n <= 1 || unicode.IsControl(r) {
			for _, c := range []byte(s[i : i+n]) {
				fmt.Fprintf(&b, `\x%02x`, c)
			}
		} else {
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	return b.String()
}

// show formats a location for messages: local paths as OS paths, others as URIs.
func show(l vfs.Location) string {
	if l.Site == vfs.LocalSite {
		p := l.Path
		if runtime.GOOS == "windows" {
			p = strings.TrimPrefix(p, "/")
		}
		return display(filepath.FromSlash(p))
	}
	return display(l.String())
}

// modeString formats a mode like ls: a type character and the permission bits.
func modeString(e vfs.Entry) string {
	t := "-"
	switch e.Type {
	case vfs.TypeDir:
		t = "d"
	case vfs.TypeSymlink:
		t = "l"
	case vfs.TypeDevice:
		t = "c"
		if e.Mode&fs.ModeCharDevice == 0 {
			t = "b"
		}
	case vfs.TypeOther:
		t = "?"
		switch {
		case e.Mode&fs.ModeNamedPipe != 0:
			t = "p"
		case e.Mode&fs.ModeSocket != 0:
			t = "s"
		}
	}
	perm := []byte(e.Mode.Perm().String()[1:])
	special := []struct {
		bit  fs.FileMode
		pos  int
		x, n byte
	}{{fs.ModeSetuid, 2, 's', 'S'}, {fs.ModeSetgid, 5, 's', 'S'}, {fs.ModeSticky, 8, 't', 'T'}}
	for _, s := range special {
		if e.Mode&s.bit != 0 {
			if perm[s.pos] == 'x' {
				perm[s.pos] = s.x
			} else {
				perm[s.pos] = s.n
			}
		}
	}
	return t + string(perm)
}

func (a *app) formatTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.In(a.tz).Format("2006-01-02 15:04")
}

func sizeString(e vfs.Entry) string {
	if e.Size < 0 || e.Type == vfs.TypeDir {
		return "-"
	}
	return strconv.FormatInt(e.Size, 10)
}

// humanBytes formats n with binary units.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 5; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return display(s)
}

// table writes rows with space-padded columns; the last column is not padded.
func table(w io.Writer, rows [][]string, rightAlign map[int]bool) {
	if len(rows) == 0 {
		return
	}
	widths := make([]int, len(rows[0]))
	for _, r := range rows {
		for i, c := range r {
			widths[i] = max(widths[i], utf8.RuneCountInString(c))
		}
	}
	var b strings.Builder
	for _, r := range rows {
		b.Reset()
		for i, c := range r {
			if i > 0 {
				b.WriteString("  ")
			}
			pad := strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c))
			switch {
			case i == len(r)-1:
				b.WriteString(c)
			case rightAlign[i]:
				b.WriteString(pad + c)
			default:
				b.WriteString(c + pad)
			}
		}
		fmt.Fprintln(w, b.String())
	}
}

// entryJSON is the JSON form of an entry.
type entryJSON struct {
	Name    string            `json:"name"`
	Path    string            `json:"path"`
	Type    string            `json:"type"`
	Size    *int64            `json:"size,omitempty"`
	Mode    string            `json:"mode"`
	ModTime *time.Time        `json:"mod_time,omitempty"`
	Target  string            `json:"target,omitempty"`
	Owner   string            `json:"owner,omitempty"`
	Group   string            `json:"group,omitempty"`
	ID      string            `json:"id,omitempty"`
	Meta    map[string]string `json:"meta,omitempty"`
}

func toEntryJSON(e vfs.Entry) entryJSON {
	j := entryJSON{
		Name: e.Name, Path: e.Path, Type: e.Type.String(), Mode: octalMode(e.Mode),
		Target: e.Target, Owner: e.Owner, Group: e.Group, ID: e.ID, Meta: e.Meta,
	}
	if e.Size >= 0 && e.Type != vfs.TypeDir {
		j.Size = &e.Size
	}
	if !e.ModTime.IsZero() {
		t := e.ModTime.UTC()
		j.ModTime = &t
	}
	return j
}

// octalMode returns the permission and special bits in chmod's octal form.
func octalMode(m fs.FileMode) string {
	v := uint32(m.Perm())
	if m&fs.ModeSetuid != 0 {
		v |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		v |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		v |= 0o1000
	}
	return fmt.Sprintf("%04o", v)
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
