package tui

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"

	"samuelks.com/switchyard/internal/vfs"
)

// clean makes a name safe for the terminal: control characters, bidirectional
// overrides, and invalid UTF-8 are shown as \xNN escapes, so names never move the
// cursor or reorder the screen.
func clean(s string) string {
	ok := true
	for _, r := range s {
		if unsafeRune(r) {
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
		if (r == utf8.RuneError && n <= 1) || unsafeRune(r) {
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

func unsafeRune(r rune) bool {
	switch {
	case r == utf8.RuneError, unicode.IsControl(r):
		return true
	case r == 0x061c, r == 0x200e, r == 0x200f, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
		return true // bidirectional formatting
	}
	return false
}

// width returns the cells s takes on the terminal, ignoring escape sequences and
// counting wide characters as two and combining ones as none.
func width(s string) int { return ansi.StringWidth(s) }

// fit truncates s to w cells, marking a cut with "…", and pads it with spaces to w.
func fit(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if width(s) > w {
		s = ansi.Truncate(s, w, "…")
	}
	return pad(s, w)
}

// pad adds spaces to s up to w cells.
func pad(s string, w int) string {
	if n := w - width(s); n > 0 {
		return s + strings.Repeat(" ", n)
	}
	return s
}

// padLeft adds spaces before s up to w cells.
func padLeft(s string, w int) string {
	if n := w - width(s); n > 0 {
		return strings.Repeat(" ", n) + s
	}
	return s
}

// humanSize formats a size compactly for a column: "999", "1.5K", "12M".
func humanSize(n int64) string {
	if n < 0 {
		return "?"
	}
	if n < 1000 {
		return strconv.FormatInt(n, 10)
	}
	f := float64(n)
	for _, unit := range "KMGTPE" {
		f /= 1024
		if f < 9.95 {
			return fmt.Sprintf("%.1f%c", f, unit)
		}
		if f < 1000 {
			return fmt.Sprintf("%.0f%c", f, unit)
		}
	}
	return fmt.Sprintf("%.0fZ", f/1024)
}

// shortTime formats a modification time like ls: the time of day this year, the year
// otherwise.
func shortTime(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	t = t.Local()
	if t.Year() == now.Year() && t.Before(now.Add(24*time.Hour)) {
		return t.Format("Jan _2 15:04")
	}
	return t.Format("Jan _2  2006")
}

// showLoc formats a location for people: local paths as paths, configured sites as
// "name:/path", and ad-hoc sites as URIs.
func showLoc(l vfs.Location) string {
	switch {
	case l.Site == vfs.LocalSite:
		return clean(l.Path)
	case l.Scheme() != "":
		return clean(l.Site + l.Path)
	}
	return clean(l.Site + ":" + l.Path)
}

// locText is a location as the user would type it in a location field.
func locText(l vfs.Location) string {
	switch {
	case l.Site == vfs.LocalSite:
		return l.Path
	case l.Scheme() != "":
		return l.Site + uriEscaper.Replace(l.Path)
	}
	return l.Site + ":" + l.Path
}

// uriEscaper escapes what would end or change a URI's path.
var uriEscaper = strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23")

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// ansiStrip removes styling from s, for labels stored in plain text.
func ansiStrip(s string) string { return ansi.Strip(s) }
