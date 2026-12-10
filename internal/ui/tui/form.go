package tui

import (
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"samuelks.com/switchyard/internal/command"
	"samuelks.com/switchyard/internal/engine"
)

// box draws lines in a border with title, w cells wide in all.
func box(title string, lines []string, w int, border lipgloss.Style) string {
	inner := max(w-4, 1)
	var b strings.Builder
	top := "─"
	if title != "" {
		top += " " + stTitle.Render(fit(title, min(width(title), inner-2))) + " "
	}
	b.WriteString(border.Render("┌") + border.Render(top) + border.Render(strings.Repeat("─", max(w-2-width(top), 0))+"┐") + "\n")
	for _, l := range lines {
		b.WriteString(border.Render("│") + " " + fit(l, inner) + " " + border.Render("│") + "\n")
	}
	b.WriteString(border.Render("└" + strings.Repeat("─", max(w-2, 0)) + "┘"))
	return b.String()
}

type fieldKind int

const (
	fieldText fieldKind = iota
	fieldSecret
	fieldChoice
	fieldCheck
)

// field is one input of a form.
type field struct {
	key     string
	label   string
	kind    fieldKind
	input   textinput.Model
	choices []string
	choice  int
	checked bool
	// list shows the choices one per line rather than one at a time.
	list bool
}

func newInput(value string, secret bool) textinput.Model {
	in := textinput.New()
	in.Prompt = ""
	in.SetValue(value)
	in.CursorEnd()
	st := textinput.DefaultDarkStyles()
	st.Cursor.Blink = false
	in.SetStyles(st)
	if secret {
		in.EchoMode = textinput.EchoPassword
	}
	return in
}

func textField(key, label, value string) field {
	return field{key: key, label: label, kind: fieldText, input: newInput(value, false)}
}

func secretField(key, label string) field {
	return field{key: key, label: label, kind: fieldSecret, input: newInput("", true)}
}

func choiceField(key, label string, choices []string, value string) field {
	f := field{key: key, label: label, kind: fieldChoice, choices: choices}
	for i, c := range choices {
		if c == value {
			f.choice = i
		}
	}
	return f
}

func checkField(key, label string, on bool) field {
	return field{key: key, label: label, kind: fieldCheck, checked: on}
}

// form is a dialog of message lines, fields, and buttons. done gets the button chosen,
// or -1 when canceled; returning keep leaves the form open, for validation errors.
type form struct {
	title   string
	lines   []string
	fields  []field
	buttons []string
	focus   int // fields, then buttons
	err     string
	danger  bool // draw in the error color
	initial int  // the stop focused first
	// prompt is the engine prompt the form answers, if any.
	prompt engine.PromptID
	done   func(m *model, f *form, button int) (tea.Cmd, bool)
}

const keep = true

func (f *form) context() command.Context { return command.Dialog }
func (f *form) fullscreen() bool         { return false }

func (f *form) value(key string) string {
	for _, fl := range f.fields {
		if fl.key == key {
			switch fl.kind {
			case fieldChoice:
				return fl.choices[fl.choice]
			case fieldCheck:
				if fl.checked {
					return "true"
				}
				return "false"
			}
			return fl.input.Value()
		}
	}
	return ""
}

func (f *form) checked(key string) bool { return f.value(key) == "true" }

func (f *form) stops() int { return len(f.fields) + len(f.buttons) }

// setFocus moves the focus, giving the text cursor to a focused text field.
func (f *form) setFocus(i int) tea.Cmd {
	n := f.stops()
	f.focus = ((i % n) + n) % n
	var cmd tea.Cmd
	for j := range f.fields {
		fl := &f.fields[j]
		if fl.kind != fieldText && fl.kind != fieldSecret {
			continue
		}
		if j == f.focus {
			cmd = fl.input.Focus()
		} else {
			fl.input.Blur()
		}
	}
	return cmd
}

func (f *form) focused() *field {
	if f.focus < len(f.fields) {
		return &f.fields[f.focus]
	}
	return nil
}

func (f *form) finish(m *model, button int) tea.Cmd {
	if f.done == nil {
		m.pop(f)
		return nil
	}
	cmd, stay := f.done(m, f, button)
	if !stay {
		m.pop(f)
	}
	return cmd
}

func (f *form) command(m *model, id string) tea.Cmd {
	fl := f.focused()
	switch id {
	case command.DialogOK:
		button := 0
		if f.focus >= len(f.fields) {
			button = f.focus - len(f.fields)
		}
		if button < len(f.buttons) && f.buttons[button] == "Cancel" {
			return f.finish(m, -1)
		}
		return f.finish(m, button)
	case command.DialogCancel:
		return f.finish(m, -1)
	case command.DialogNext:
		return f.setFocus(f.focus + 1)
	case command.DialogPrev:
		return f.setFocus(f.focus - 1)
	case command.NavUp, command.NavPgUp:
		if fl != nil && fl.kind == fieldChoice {
			fl.choice = max(fl.choice-1, 0)
			return nil
		}
		return f.setFocus(f.focus - 1)
	case command.NavDown, command.NavPgDown:
		if fl != nil && fl.kind == fieldChoice {
			fl.choice = min(fl.choice+1, len(fl.choices)-1)
			return nil
		}
		return f.setFocus(f.focus + 1)
	}
	return nil
}

func (f *form) key(_ *model, k tea.KeyPressMsg) tea.Cmd {
	fl := f.focused()
	if fl == nil {
		switch k.String() {
		case "left":
			return f.setFocus(f.focus - 1)
		case "right":
			return f.setFocus(f.focus + 1)
		}
		return nil
	}
	switch fl.kind {
	case fieldText, fieldSecret:
		var cmd tea.Cmd
		fl.input, cmd = fl.input.Update(k)
		f.err = ""
		return cmd
	case fieldChoice:
		switch k.String() {
		case "left":
			fl.choice = max(fl.choice-1, 0)
		case "right", "space":
			fl.choice = (fl.choice + 1) % len(fl.choices)
		}
	case fieldCheck:
		if k.String() == "space" || k.String() == "x" {
			fl.checked = !fl.checked
		}
	}
	return nil
}

// other passes pastes to the focused text field.
func (f *form) other(_ *model, msg tea.Msg) tea.Cmd {
	if _, ok := msg.(tea.PasteMsg); !ok {
		return nil
	}
	if fl := f.focused(); fl != nil && (fl.kind == fieldText || fl.kind == fieldSecret) {
		var cmd tea.Cmd
		fl.input, cmd = fl.input.Update(msg)
		return cmd
	}
	return nil
}

func (f *form) view(m *model) string {
	w := min(max(m.width-8, 30), 76)
	inner := w - 4
	var lines []string
	for _, l := range f.lines {
		lines = append(lines, wrapLine(l, inner)...)
	}
	if len(f.lines) > 0 && len(f.fields) > 0 {
		lines = append(lines, "")
	}
	labelW := 0
	for _, fl := range f.fields {
		if fl.kind != fieldCheck && !fl.list {
			labelW = max(labelW, width(fl.label))
		}
	}
	for i, fl := range f.fields {
		focus := i == f.focus
		label := pad(fl.label, labelW)
		switch fl.kind {
		case fieldText, fieldSecret:
			fl.input.SetWidth(max(inner-labelW-3, 5))
			lines = append(lines, label+": "+fl.input.View())
		case fieldChoice:
			if fl.list {
				lines = append(lines, fl.label+":")
				for j, c := range fl.choices {
					row := "  " + clean(c)
					if j == fl.choice {
						row = "▸ " + clean(c)
						if focus {
							row = stCursor.Render(fit(row, inner))
						}
					}
					lines = append(lines, row)
				}
				continue
			}
			v := "‹ " + clean(fl.choices[fl.choice]) + " ›"
			if focus {
				v = stCursor.Render(v)
			}
			lines = append(lines, label+": "+v)
		case fieldCheck:
			mark := "[ ] "
			if fl.checked {
				mark = "[x] "
			}
			row := mark + fl.label
			if focus {
				row = stCursor.Render(row)
			}
			lines = append(lines, row)
		}
	}
	if f.err != "" {
		lines = append(lines, "")
		for _, l := range wrapLine(f.err, inner) {
			lines = append(lines, stError.Render(l))
		}
	}
	if len(f.buttons) > 0 {
		var row []string
		for i, b := range f.buttons {
			st := stButton
			if f.focus == len(f.fields)+i || (f.focus < len(f.fields) && i == 0) {
				st = stButtonFocus
			}
			row = append(row, st.Render("[ "+b+" ]"))
		}
		lines = append(lines, "", lipgloss.PlaceHorizontal(inner, lipgloss.Center, strings.Join(row, "  ")))
	}
	border := stBorderFocus
	if f.danger {
		border = stError
	}
	return box(f.title, lines, w, border)
}

// wrapLine breaks s into lines of at most w cells.
func wrapLine(s string, w int) []string {
	if s == "" {
		return []string{""}
	}
	return strings.Split(lipgloss.Wrap(s, w, " /"), "\n")
}
