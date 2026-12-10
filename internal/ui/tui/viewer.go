package tui

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"samuelks.com/switchyard/internal/command"
	"samuelks.com/switchyard/internal/core"
	"samuelks.com/switchyard/internal/vfs"
)

// textLimit is how much of a file the text view reads; the hex view reads any part.
const textLimit = 8 << 20

// hexWindow is how much the hex view reads at a time.
const hexWindow = 64 << 10

// viewer shows a file as text or hex. Reads happen off the update loop; the view shows
// what has arrived.
type viewer struct {
	file *core.ViewFile
	loc  vfs.Location

	mu      sync.Mutex
	text    []byte // the first textLimit bytes, once read
	textErr error
	loaded  bool
	win     []byte // hex window
	winOff  int64
	winBusy bool
	winErr  error

	hex   bool
	wrap  bool
	line  int   // first line shown in text mode
	col   int   // first column shown without wrapping
	off   int64 // first byte shown in hex mode, a multiple of 16
	lines []string
	rows  int
}

type viewerLoadedMsg struct{ v *viewer }

// openViewer opens loc and returns the message that shows it.
func (m *model) openViewer(loc vfs.Location) tea.Msg {
	f, err := m.sess.OpenForView(m.ctx, loc)
	if err != nil {
		return errMsg{err}
	}
	v := &viewer{file: f, loc: loc, wrap: true}
	go v.load(m)
	return viewerMsg{v}
}

func (v *viewer) load(m *model) {
	n := min(v.file.Size, textLimit)
	if n < 0 {
		n = textLimit
	}
	buf := make([]byte, n)
	k, err := v.file.ReadAt(buf, 0)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	v.mu.Lock()
	v.text, v.textErr, v.loaded = buf[:k], err, true
	v.lines = splitLines(v.text)
	if looksBinary(v.text) {
		v.hex = true
	}
	v.mu.Unlock()
	m.send(viewerLoadedMsg{v})
}

func (v *viewer) close() {
	_ = v.file.Close() // a read-only view has nothing to lose
}

// looksBinary reports whether b starts with a NUL byte or invalid UTF-8 in its first
// 8 KiB, allowing for a rune cut at the end.
func looksBinary(b []byte) bool {
	head := b[:min(len(b), 8192)]
	if bytes.IndexByte(head, 0) >= 0 {
		return true
	}
	for range 3 {
		if utf8.Valid(head) || len(head) == 0 {
			return false
		}
		head = head[:len(head)-1]
	}
	return !utf8.Valid(head)
}

// splitLines splits text into display lines with tabs expanded.
func splitLines(b []byte) []string {
	s := string(b)
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		l = strings.TrimSuffix(l, "\r")
		if strings.ContainsRune(l, '\t') {
			l = expandTabs(l)
		}
		lines[i] = clean(l)
	}
	return lines
}

func expandTabs(s string) string {
	var b strings.Builder
	col := 0
	for _, r := range s {
		if r == '\t' {
			n := 8 - col%8
			b.WriteString(strings.Repeat(" ", n))
			col += n
			continue
		}
		b.WriteRune(r)
		col++
	}
	return b.String()
}

func (v *viewer) context() command.Context { return command.Viewer }
func (v *viewer) fullscreen() bool         { return true }

func (v *viewer) command(m *model, id string) tea.Cmd {
	if id == command.ViewerClose {
		m.pop(v)
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	page := max(v.rows-1, 1)
	switch id {
	case command.ViewerHex:
		v.hex = !v.hex
	case command.ViewerWrap:
		v.wrap = !v.wrap
		v.col = 0
	case command.NavUp:
		v.scroll(-1)
	case command.NavDown:
		v.scroll(1)
	case command.NavPgUp:
		v.scroll(-page)
	case command.NavPgDown:
		v.scroll(page)
	case command.NavHome:
		v.line, v.off = 0, 0
	case command.NavEnd:
		v.line = max(len(v.lines)-v.rows, 0)
		v.off = max((v.file.Size-1)/16-int64(v.rows)+1, 0) * 16
	}
	return v.fetch()
}

func (v *viewer) scroll(n int) {
	if v.hex {
		last := max((v.file.Size-1)/16-int64(v.rows)+1, 0) * 16
		v.off = max(min(v.off+int64(n)*16, last), 0)
		return
	}
	v.line = max(min(v.line+n, len(v.lines)-v.rows), 0)
}

func (v *viewer) key(_ *model, k tea.KeyPressMsg) tea.Cmd {
	v.mu.Lock()
	defer v.mu.Unlock()
	switch k.String() {
	case "left":
		v.col = max(v.col-8, 0)
	case "right":
		if !v.wrap {
			v.col += 8
		}
	case "g":
		v.line, v.off = 0, 0
	case "G":
		v.line = max(len(v.lines)-v.rows, 0)
	}
	return v.fetch()
}

func (v *viewer) other(*model, tea.Msg) tea.Cmd { return nil }

// fetch reads the hex window holding the view's offset when it's not at hand. The
// caller holds v.mu.
func (v *viewer) fetch() tea.Cmd {
	if !v.hex || v.winBusy || !v.loaded {
		return nil
	}
	need := int64(v.rows) * 16
	if v.off+need <= int64(len(v.text)) {
		return nil
	}
	if v.win != nil && v.off >= v.winOff && v.off+need <= v.winOff+int64(len(v.win)) {
		return nil
	}
	off := max(v.off-hexWindow/4, 0) &^ 15
	v.winBusy = true
	return func() tea.Msg {
		buf := make([]byte, hexWindow)
		n, err := v.file.ReadAt(buf, off)
		if errors.Is(err, io.EOF) {
			err = nil
		}
		v.mu.Lock()
		v.win, v.winOff, v.winErr, v.winBusy = buf[:n], off, err, false
		v.mu.Unlock()
		return viewerLoadedMsg{v}
	}
}

// bytesAt returns the loaded bytes from off, up to n.
func (v *viewer) bytesAt(off int64, n int) []byte {
	if off < int64(len(v.text)) {
		return v.text[off:min(off+int64(n), int64(len(v.text)))]
	}
	if v.win != nil && off >= v.winOff && off < v.winOff+int64(len(v.win)) {
		i := off - v.winOff
		return v.win[i:min(i+int64(n), int64(len(v.win)))]
	}
	return nil
}

func (v *viewer) view(m *model) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	w, h := m.width, max(m.height-2, 3)
	v.rows = max(h-1, 1)
	mode := "text"
	if v.hex {
		mode = "hex"
	} else if v.wrap {
		mode = "text, wrapped"
	}
	head := fmt.Sprintf("%s  %s  %s", showLoc(v.loc), humanBytes(v.file.Size), mode)
	lines := []string{stHeader.Render(fit(head, w))}
	switch {
	case !v.loaded:
		lines = append(lines, "Reading…")
	case v.textErr != nil:
		lines = append(lines, stError.Render(clean(v.textErr.Error())))
	case v.hex:
		lines = append(lines, v.hexLines(w)...)
	default:
		lines = append(lines, v.textLines(w)...)
	}
	return padLines(strings.Join(lines, "\n"), h)
}

func (v *viewer) textLines(w int) []string {
	var out []string
	for i := v.line; i < len(v.lines) && len(out) < v.rows; i++ {
		l := v.lines[i]
		if !v.wrap {
			out = append(out, fit(cutLeft(l, v.col), w))
			continue
		}
		for width(l) > w && len(out) < v.rows {
			head := fit(l, w)
			out = append(out, head)
			l = cutLeft(l, w)
		}
		if len(out) < v.rows {
			out = append(out, l)
		}
	}
	if len(out) < v.rows && int64(len(v.text)) < v.file.Size && v.line+v.rows >= len(v.lines) {
		out = append(out, stDim.Render(fmt.Sprintf("— showing the first %s; F4 shows the rest in hex —", humanBytes(int64(len(v.text))))))
	}
	return out
}

// cutLeft drops the first n cells of s.
func cutLeft(s string, n int) string {
	if n <= 0 {
		return s
	}
	cells := 0
	for i, r := range s {
		if cells >= n {
			return s[i:]
		}
		cells += width(string(r))
	}
	return ""
}

func (v *viewer) hexLines(w int) []string {
	var out []string
	for r := range v.rows {
		off := v.off + int64(r)*16
		if off >= v.file.Size {
			break
		}
		b := v.bytesAt(off, 16)
		if b == nil {
			if v.winErr != nil {
				out = append(out, stError.Render(clean(v.winErr.Error())))
			} else {
				out = append(out, fmt.Sprintf("%08x  …", off))
			}
			break
		}
		var hx, asc strings.Builder
		for i := range 16 {
			if i == 8 {
				hx.WriteByte(' ')
			}
			if i < len(b) {
				fmt.Fprintf(&hx, "%02x ", b[i])
				c := b[i]
				if c < 0x20 || c > 0x7e {
					c = '.'
				}
				asc.WriteByte(c)
			} else {
				hx.WriteString("   ")
			}
		}
		out = append(out, fit(fmt.Sprintf("%08x  %s %s", off, hx.String(), asc.String()), w))
	}
	return out
}
