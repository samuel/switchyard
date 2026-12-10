package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"samuelks.com/switchyard/internal/command"
)

// listItem is a row of a list; its columns are already clean for the terminal.
type listItem struct {
	cols []string
	data any
	// heading rows separate groups and can't be chosen.
	heading bool
}

// list is a dialog choosing one row. onKey handles keys no binding takes, such as
// letters for list-specific operations.
type list struct {
	title    string
	items    []listItem
	cursor   int
	top      int
	hint     string
	empty    string
	full     bool
	onSelect func(m *model, l *list, it listItem) tea.Cmd
	onKey    func(m *model, l *list, key string) tea.Cmd
	// rowsShown is how many rows the last view showed, for paging and mouse hits.
	rowsShown int
	// firstRowY is the screen row of the first item in the last view.
	firstRowY int
}

func (l *list) context() command.Context { return command.Dialog }
func (l *list) fullscreen() bool         { return l.full }

func (l *list) current() (listItem, bool) {
	if l.cursor < 0 || l.cursor >= len(l.items) || l.items[l.cursor].heading {
		return listItem{}, false
	}
	return l.items[l.cursor], true
}

// move moves the cursor by delta rows, skipping headings.
func (l *list) move(delta int) {
	if len(l.items) == 0 {
		return
	}
	i := max(min(l.cursor+delta, len(l.items)-1), 0)
	step := 1
	if delta < 0 {
		step = -1
	}
	for i >= 0 && i < len(l.items) && l.items[i].heading {
		i += step
	}
	if i < 0 || i >= len(l.items) {
		return
	}
	l.cursor = i
}

func (l *list) first() {
	l.cursor = 0
	if len(l.items) > 0 && l.items[0].heading {
		l.move(1)
	}
}

func (l *list) command(m *model, id string) tea.Cmd {
	page := max(l.rowsShown-1, 1)
	switch id {
	case command.NavUp:
		l.move(-1)
	case command.NavDown:
		l.move(1)
	case command.NavPgUp:
		l.move(-page)
	case command.NavPgDown:
		l.move(page)
	case command.NavHome:
		l.first()
	case command.NavEnd:
		l.cursor = len(l.items)
		l.move(-1)
	case command.DialogOK:
		if it, ok := l.current(); ok && l.onSelect != nil {
			return l.onSelect(m, l, it)
		}
	case command.DialogCancel, command.QueueClose, command.ViewerClose:
		m.pop(l)
	}
	return nil
}

func (l *list) key(m *model, k tea.KeyPressMsg) tea.Cmd {
	switch k.String() {
	case "home":
		l.first()
		return nil
	case "end":
		l.cursor = len(l.items)
		l.move(-1)
		return nil
	}
	if l.onKey != nil {
		return l.onKey(m, l, k.String())
	}
	return nil
}

func (l *list) other(*model, tea.Msg) tea.Cmd { return nil }

// click handles a click on screen row y: select the row, and run it on a double click.
func (l *list) click(m *model, y int, double bool) tea.Cmd {
	i := l.top + y - l.firstRowY
	if y < l.firstRowY || i < 0 || i >= len(l.items) || i >= l.top+l.rowsShown {
		return nil
	}
	if l.items[i].heading {
		return nil
	}
	l.cursor = i
	if double {
		return l.command(m, command.DialogOK)
	}
	return nil
}

func (l *list) view(m *model) string {
	w := min(max(m.width-8, 30), 90)
	maxRows := max(m.height-8, 3)
	if l.full {
		w = m.width
		maxRows = max(m.height-4, 1)
	}
	inner := w - 4
	rows := min(len(l.items), maxRows)
	if l.cursor < l.top {
		l.top = l.cursor
	}
	if l.cursor >= l.top+rows {
		l.top = l.cursor - rows + 1
	}
	l.top = max(min(l.top, len(l.items)-rows), 0)
	l.rowsShown = rows

	widths := l.columnWidths(inner)
	var lines []string
	if len(l.items) == 0 {
		lines = append(lines, stDim.Render(l.empty))
	}
	for i := l.top; i < l.top+rows; i++ {
		it := l.items[i]
		var row string
		if it.heading {
			row = stHeader.Render(fit(strings.Join(it.cols, " "), inner))
		} else {
			var cells []string
			for j, c := range it.cols {
				cells = append(cells, fit(c, widths[j]))
			}
			row = fit(strings.Join(cells, "  "), inner)
			if i == l.cursor {
				row = stCursor.Render(row)
			}
		}
		lines = append(lines, row)
	}
	if l.hint != "" {
		lines = append(lines, "", stDim.Render(l.hint))
	}
	out := box(l.title, lines, w, stBorderFocus)
	if l.full {
		out = padLines(out, m.height-2)
	}
	return out
}

// columnWidths gives each column its widest cell, the last taking what remains.
func (l *list) columnWidths(inner int) []int {
	var widths []int
	for _, it := range l.items {
		if it.heading {
			continue
		}
		for j, c := range it.cols {
			if j >= len(widths) {
				widths = append(widths, 0)
			}
			widths[j] = max(widths[j], width(c))
		}
	}
	used := 0
	for j := range widths {
		if j == len(widths)-1 {
			widths[j] = max(inner-used, 1)
			break
		}
		widths[j] = min(widths[j], max(inner/2, 8))
		used += widths[j] + 2
	}
	return widths
}

// padLines adds blank lines to s up to n lines.
func padLines(s string, n int) string {
	if k := n - strings.Count(s, "\n") - 1; k > 0 {
		s += strings.Repeat("\n", k)
	}
	return s
}
