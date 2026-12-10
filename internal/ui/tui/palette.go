package tui

import (
	"slices"
	"strings"
	"unicode"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/command"
)

// palette finds a command by typing part of its name.
type palette struct {
	input   textinput.Model
	entries []paletteEntry
	matches []paletteEntry
	cursor  int
	top     int
	rows    int
}

type paletteEntry struct {
	id    string
	label string
	keys  string
}

type actionsLoadedMsg struct {
	p     *palette
	specs []action.Spec
}

func (m *model) openPalette() tea.Cmd {
	for _, o := range m.overlays {
		if _, ok := o.(*palette); ok {
			return nil
		}
	}
	p := &palette{input: newInput("", false)}
	p.input.Placeholder = "Type a command"
	for _, c := range m.opts.Commands.All() {
		if c.Hidden || !c.AppliesIn(command.Panel) && !c.AppliesIn(command.Global) {
			continue
		}
		p.entries = append(p.entries, paletteEntry{id: c.ID, label: c.Label, keys: m.keysText(c.ID)})
	}
	p.filter()
	active := m.active
	return tea.Batch(m.push(p), func() tea.Msg {
		specs, err := m.sess.Actions(m.ctx, active)
		if err != nil {
			return nil
		}
		return actionsLoadedMsg{p: p, specs: specs}
	})
}

// keysText lists the keys bound to id in the panel context.
func (m *model) keysText(id string) string {
	var out []string
	for _, k := range m.km.KeysFor(command.Panel, id) {
		out = append(out, command.Display(k))
		if len(out) == 2 {
			break
		}
	}
	return strings.Join(out, ", ")
}

func (p *palette) context() command.Context { return command.Palette }
func (p *palette) fullscreen() bool         { return false }

// filter keeps the entries whose label or ID holds the typed letters in order, best
// matches first.
func (p *palette) filter() {
	q := strings.ToLower(strings.TrimSpace(p.input.Value()))
	type scored struct {
		e     paletteEntry
		score int
	}
	var hits []scored
	for _, e := range p.entries {
		s, ok := fuzzy(q, strings.ToLower(e.label))
		if s2, ok2 := fuzzy(q, e.id); ok2 && (!ok || s2 < s) {
			s, ok = s2+1, true
		}
		if ok {
			hits = append(hits, scored{e, s})
		}
	}
	slices.SortStableFunc(hits, func(a, b scored) int { return a.score - b.score })
	p.matches = p.matches[:0]
	for _, h := range hits {
		p.matches = append(p.matches, h.e)
	}
	p.cursor, p.top = 0, 0
}

// fuzzy reports whether q's letters appear in s in order, scoring lower for matches
// that start words and sit close together.
func fuzzy(q, s string) (int, bool) {
	if q == "" {
		return 0, true
	}
	if i := strings.Index(s, q); i >= 0 {
		if i == 0 || !unicode.IsLetter(rune(s[i-1])) {
			return 0, true
		}
		return 1, true
	}
	score, last := 10, -1
	qi := 0
	qr := []rune(q)
	for i, r := range s {
		if qi < len(qr) && r == qr[qi] {
			if last >= 0 {
				score += i - last - 1
			}
			last = i
			qi++
		}
	}
	return score, qi == len(qr)
}

func (p *palette) command(m *model, id string) tea.Cmd {
	page := max(p.rows-1, 1)
	switch id {
	case command.PaletteClose:
		m.pop(p)
	case command.PaletteRun:
		if p.cursor < len(p.matches) {
			m.pop(p)
			return m.run(p.matches[p.cursor].id)
		}
	case command.NavUp:
		p.cursor = max(p.cursor-1, 0)
	case command.NavDown:
		p.cursor = max(min(p.cursor+1, len(p.matches)-1), 0)
	case command.NavPgUp:
		p.cursor = max(p.cursor-page, 0)
	case command.NavPgDown:
		p.cursor = max(min(p.cursor+page, len(p.matches)-1), 0)
	}
	return nil
}

func (p *palette) key(_ *model, k tea.KeyPressMsg) tea.Cmd {
	before := p.input.Value()
	var cmd tea.Cmd
	p.input, cmd = p.input.Update(k)
	if p.input.Value() != before {
		p.filter()
	}
	return cmd
}

func (p *palette) other(m *model, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.PasteMsg:
		var cmd tea.Cmd
		p.input, cmd = p.input.Update(msg)
		p.filter()
		return cmd
	case actionsLoadedMsg:
		if msg.p != p {
			return nil
		}
		for _, s := range msg.specs {
			id := command.ActionID(s.ID)
			p.entries = append(p.entries, paletteEntry{id: id, label: "Action: " + clean(s.Label), keys: m.keysText(id)})
		}
		p.filter()
	}
	return nil
}

func (p *palette) view(m *model) string {
	w := min(max(m.width-8, 30), 80)
	inner := w - 4
	p.rows = max(min(m.height-10, 15), 3)
	if p.cursor < p.top {
		p.top = p.cursor
	}
	if p.cursor >= p.top+p.rows {
		p.top = p.cursor - p.rows + 1
	}
	p.input.SetWidth(inner - 2)
	lines := []string{"> " + p.input.View(), ""}
	if len(p.matches) == 0 {
		lines = append(lines, stDim.Render("No matching command"))
	}
	for i := p.top; i < len(p.matches) && i < p.top+p.rows; i++ {
		e := p.matches[i]
		keys := stDim.Render(e.keys)
		row := fit(e.label, max(inner-width(e.keys)-1, 1)) + " " + keys
		if i == p.cursor {
			row = stCursor.Render(fit(e.label, max(inner-width(e.keys)-1, 1)) + " " + e.keys)
		}
		lines = append(lines, row)
	}
	return box("Commands", lines, w, stBorderFocus)
}
