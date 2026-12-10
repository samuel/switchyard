package tui

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"samuelks.com/switchyard/internal/command"
	"samuelks.com/switchyard/internal/core"
	"samuelks.com/switchyard/internal/vfs"
)

const (
	sizeW = 6
	timeW = 12
)

// renderPanels draws the panels side by side in w×h cells.
func (m *model) renderPanels(w, h int) string {
	n := len(m.states)
	m.geom.panelX = m.geom.panelX[:0]
	m.geom.panelW = m.geom.panelW[:0]
	cols := make([][]string, n)
	x := 0
	for i := range n {
		pw := w / n
		if i == n-1 {
			pw = w - x
		}
		m.geom.panelX = append(m.geom.panelX, x)
		m.geom.panelW = append(m.geom.panelW, pw)
		cols[i] = m.renderPanel(i, pw, h)
		x += pw
	}
	lines := make([]string, h)
	for row := range h {
		var b strings.Builder
		for i := range n {
			b.WriteString(cols[i][row])
		}
		lines[row] = b.String()
	}
	return strings.Join(lines, "\n")
}

// renderPanel draws panel id as h lines of w cells: a border titled with the location,
// a header, the entries, the entry at the cursor, and a summary in the bottom border.
func (m *model) renderPanel(id, w, h int) []string {
	st := m.states[id]
	border := stBorder
	if id == m.active && !m.covered() {
		border = stBorderFocus
	}
	inner := max(w-2, 1)
	rows := max(h-5, 1)
	m.geom.rowsY, m.geom.rows = 2, rows

	// Keep the cursor in view.
	top := min(st.Cursor, m.tops[id])
	if st.Cursor >= top+rows {
		top = st.Cursor - rows + 1
	}
	top = max(min(top, len(st.Items)-rows), 0)
	m.tops[id] = top

	showTime := inner >= 40
	nameW := inner - 1 - sizeW - 1
	if showTime {
		nameW -= timeW + 1
	}
	nameW = max(nameW, 1)

	edge := func(left, right, label string) string {
		label = clean(label)
		if label != "" {
			label = " " + ansiFit(label, max(inner-4, 0)) + " "
		}
		fill := max(inner-width(label)-1, 0)
		return border.Render(left+"─") + label + border.Render(strings.Repeat("─", fill)+right)
	}
	side := border.Render("│")
	lines := make([]string, 0, h)
	title := showLoc(st.Location)
	if st.Loading || st.Revalidating || (st.Listed.IsZero() && st.Err == nil) {
		title += " …"
	}
	lines = append(lines, edge("┌", "┐", title))

	header := " " + pad("Name", nameW) + " " + padLeft("Size", sizeW)
	if showTime {
		header += " " + pad("Modified", timeW)
	}
	lines = append(lines, side+stHeader.Render(fit(header, inner))+side)

	for r := range rows {
		i := top + r
		var row string
		switch {
		case i < len(st.Items):
			row = m.renderItem(st.Items[i], nameW, showTime)
			row = fit(row, inner)
			it := st.Items[i]
			switch {
			case i == st.Cursor && id == m.active:
				row = stCursor.Render(row)
			case it.Selected:
				row = stSelected.Render(row)
			case it.IsDir():
				row = stDir.Render(row)
			case it.Type == vfs.TypeSymlink:
				row = stLink.Render(row)
			}
		case r == 0 && st.Err != nil && len(st.Items) == 0:
			row = stError.Render(fit(" "+clean(st.Err.Error()), inner))
		default:
			row = strings.Repeat(" ", inner)
		}
		lines = append(lines, side+row+side)
	}

	lines = append(lines, border.Render("├"+strings.Repeat("─", inner)+"┤"))
	info := ""
	if it, ok := st.Current(); ok {
		info = m.itemInfo(it)
	}
	if st.Err != nil && len(st.Items) > 0 {
		info = stError.Render(clean(st.Err.Error()))
	}
	lines = append(lines, side+fit(info, inner)+side)
	lines = append(lines, edge("└", "┘", panelSummary(st, m.opts.Now())))
	for len(lines) < h {
		lines = append(lines, strings.Repeat(" ", w))
	}
	return lines[:h]
}

// ansiFit truncates s to w cells without padding.
func ansiFit(s string, w int) string {
	if width(s) <= w {
		return s
	}
	return strings.TrimRight(fit(s, w), " ")
}

func (m *model) renderItem(it core.Item, nameW int, showTime bool) string {
	mark := " "
	if it.Selected {
		mark = "*"
	}
	name := clean(it.Name)
	size := humanSize(it.Size)
	switch {
	case it.Parent:
		name, size = "..", "UP--DIR"
	case it.IsDir():
		name += "/"
		size = "DIR"
	case it.Type == vfs.TypeSymlink:
		name = "@" + name
	}
	if len(size) > sizeW {
		size = size[:sizeW]
	}
	row := mark + fit(name, nameW) + " " + padLeft(size, sizeW)
	if showTime {
		row += " " + fit(shortTime(it.ModTime, m.opts.Now()), timeW)
	}
	return row
}

// itemInfo describes the entry at the cursor.
func (m *model) itemInfo(it core.Item) string {
	if it.Parent {
		return "Up to the parent directory"
	}
	s := clean(it.Name)
	if it.Type == vfs.TypeSymlink && it.Target != "" {
		s += " -> " + clean(it.Target)
	}
	var meta []string
	if !it.IsDir() && it.Size >= 0 {
		meta = append(meta, humanBytes(it.Size))
	}
	if it.Mode != 0 {
		meta = append(meta, it.Mode.String())
	}
	if len(meta) > 0 {
		s += "  " + stDim.Render(strings.Join(meta, "  "))
	}
	return s
}

// panelSummary is the bottom border's text: the selection, the filter, free space, and
// the age of a listing over a minute old.
func panelSummary(st core.PanelState, now time.Time) string {
	var parts []string
	if st.Selected > 0 {
		parts = append(parts, fmt.Sprintf("%d selected, %s", st.Selected, humanBytes(st.SelectedSize)))
	} else {
		n := len(st.Items)
		if n > 0 && st.Items[0].Parent {
			n--
		}
		parts = append(parts, fmt.Sprintf("%d %s", n, plural(n, "entry", "entries")))
	}
	if st.Filter != "" {
		parts = append(parts, "filter "+st.Filter)
	}
	if st.ShowHidden {
		parts = append(parts, "hidden shown")
	}
	if u := st.Usage; u != nil && u.Avail >= 0 {
		s := humanBytes(u.Avail) + " free"
		if u.Total > 0 {
			s += fmt.Sprintf(" (%d%%)", u.Avail*100/u.Total)
		}
		parts = append(parts, s)
	}
	if age := now.Sub(st.Listed); !st.Listed.IsZero() && age >= time.Minute {
		parts = append(parts, "listed "+shortAge(age)+" ago")
	}
	return strings.Join(parts, " · ")
}

// shortAge formats a duration of a minute or more: "5m", "3h", "2d".
func shortAge(d time.Duration) string {
	switch {
	case d < time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + "m"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d/time.Hour)) + "h"
	default:
		return strconv.Itoa(int(d/(24*time.Hour))) + "d"
	}
}

// humanBytes formats a size for messages: "999 B", "1.5 KiB".
func humanBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(1024), 0
	for q := n / 1024; q >= 1024 && exp < 5; q /= 1024 {
		div *= 1024
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// covered reports whether a dialog or view has the focus.
func (m *model) covered() bool { return len(m.overlays) > 0 }

// sync copies panel id's state from the session after an inline change.
func (m *model) sync(id int) { m.states[id] = m.sess.Panel(id) }

func (m *model) other() int { return (m.active + 1) % len(m.states) }

var sortKeys = []core.SortKey{core.SortName, core.SortExt, core.SortSize, core.SortModTime}

func (m *model) panelCommand(id string) tea.Cmd {
	p := m.active
	st := m.states[p]
	page := max(m.geom.rows-1, 1)
	switch id {
	case command.NavUp:
		m.sess.MoveCursor(p, -1)
	case command.NavDown:
		m.sess.MoveCursor(p, 1)
	case command.NavPgUp:
		m.sess.MoveCursor(p, -page)
	case command.NavPgDown:
		m.sess.MoveCursor(p, page)
	case command.NavHome:
		m.sess.SetCursor(p, 0)
	case command.NavEnd:
		m.sess.SetCursor(p, len(st.Items)-1)
	case command.NavOpen:
		return m.open(p)
	case command.NavParent:
		return m.do(func(ctx context.Context) error { return m.sess.Parent(ctx, p) })
	case command.NavBack:
		return m.do(func(ctx context.Context) error { return m.sess.Back(ctx, p) })
	case command.NavForward:
		return m.do(func(ctx context.Context) error { return m.sess.Forward(ctx, p) })
	case command.PanelSwitch:
		m.active = m.other()
		return m.revalidate(m.active)
	case command.PanelSelect:
		m.sess.ToggleSelect(p)
		m.sess.MoveCursor(p, 1)
	case command.PanelSelectPattern:
		return m.push(m.patternForm(true))
	case command.PanelUnselectPattern:
		return m.push(m.patternForm(false))
	case command.PanelInvert:
		m.sess.InvertSelection(p)
	case command.PanelRefresh:
		return m.do(func(ctx context.Context) error { return m.sess.Refresh(ctx, p) })
	case command.PanelHidden:
		m.sess.SetShowHidden(p, !st.ShowHidden)
	case command.PanelSortNext:
		i := 0
		for j, k := range sortKeys {
			if k == st.Sort.Key {
				i = j
			}
		}
		next := core.Sort{Key: sortKeys[(i+1)%len(sortKeys)], Reverse: st.Sort.Reverse}
		m.sess.SetSort(p, next)
		m.setStatus("Sorted by "+next.Key.String(), false)
	case command.PanelSortReverse:
		m.sess.SetSort(p, core.Sort{Key: st.Sort.Key, Reverse: !st.Sort.Reverse})
	case command.PanelFilter:
		return m.push(m.filterForm())
	case command.PanelGoto:
		return m.push(m.gotoForm())
	case command.PanelView:
		return m.view(p)
	case command.PanelEdit:
		return m.edit(p)
	case command.PanelCopy:
		return m.transferDialog(false)
	case command.PanelMove:
		return m.transferDialog(true)
	case command.PanelRename:
		return m.renameForm()
	case command.PanelMkdir:
		return m.push(m.mkdirForm())
	case command.PanelDelete:
		return m.deleteDialog(false)
	case command.PanelDeletePermanent:
		return m.deleteDialog(true)
	case command.PanelActions:
		return m.actionsMenu()
	case command.PanelSync:
		return m.syncDialog()
	case command.PanelBookmarks:
		return m.push(m.bookmarksList())
	case command.PanelBookmarkAdd:
		return m.push(m.bookmarkForm())
	case command.PanelShell:
		return m.shell()
	case command.PanelSame:
		o, loc := m.other(), st.Location
		return m.do(func(ctx context.Context) error { return m.sess.Navigate(ctx, o, loc) })
	}
	m.sync(p)
	return nil
}

// open enters the directory at the cursor or views the file.
func (m *model) open(p int) tea.Cmd {
	return func() tea.Msg {
		res, err := m.sess.Open(m.ctx, p)
		if err != nil {
			return errMsg{err}
		}
		if res.View != nil {
			return m.openViewer(*res.View)
		}
		return nil
	}
}

// view opens the file at the cursor in the viewer.
func (m *model) view(p int) tea.Cmd {
	it, ok := m.states[p].Current()
	if !ok || it.Parent {
		return nil
	}
	if it.IsDir() {
		return m.open(p)
	}
	loc := vfs.Location{Site: m.states[p].Location.Site, Path: it.Path}
	return func() tea.Msg { return m.openViewer(loc) }
}

// mouse handles clicks on panels, the F-key bar, and lists, and the wheel.
func (m *model) mouse(msg tea.MouseMsg) tea.Cmd {
	ms := msg.Mouse()
	switch msg := msg.(type) {
	case tea.MouseWheelMsg:
		delta := 3
		if ms.Button == tea.MouseWheelUp {
			delta = -3
		}
		if top := m.top(); top != nil {
			if delta < 0 {
				return top.command(m, command.NavUp)
			}
			return top.command(m, command.NavDown)
		}
		if p := m.panelAt(ms.X); p >= 0 {
			m.sess.MoveCursor(p, delta)
			m.sync(p)
		}
		return nil
	case tea.MouseClickMsg:
		if msg.Button != tea.MouseLeft {
			return nil
		}
	default:
		return nil
	}
	now := m.opts.Now()
	double := m.lastClick.x == ms.X && m.lastClick.y == ms.Y && now.Sub(m.lastClick.at) < 400*time.Millisecond
	m.lastClick = click{x: ms.X, y: ms.Y, at: now}

	if ms.Y == m.height-1 {
		for _, k := range m.geom.barKeys {
			if ms.X >= k.x0 && ms.X < k.x1 {
				return m.run(k.id)
			}
		}
		return nil
	}
	switch top := m.top().(type) {
	case nil:
	case *list:
		return top.click(m, ms.Y, double)
	default:
		return nil
	}
	p := m.panelAt(ms.X)
	if p < 0 {
		return nil
	}
	var cmd tea.Cmd
	if m.active != p {
		m.active = p
		cmd = m.revalidate(p)
	}
	row := ms.Y - m.geom.rowsY
	if row >= 0 && row < m.geom.rows {
		i := m.tops[p] + row
		if i < len(m.states[p].Items) {
			m.sess.SetCursor(p, i)
			m.sync(p)
			if double {
				return tea.Batch(cmd, m.open(p))
			}
		}
	}
	m.sync(p)
	return cmd
}

func (m *model) panelAt(x int) int {
	for i, v := range slices.Backward(m.geom.panelX) {
		if x >= v {
			return i
		}
	}
	return -1
}
