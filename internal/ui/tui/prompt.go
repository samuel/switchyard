package tui

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/core"
	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// showPrompt shows the oldest waiting prompt unless one is already showing.
func (m *model) showPrompt() tea.Cmd {
	if len(m.prompts) == 0 {
		return nil
	}
	for _, o := range m.overlays {
		if f, ok := o.(*form); ok && f.prompt != "" {
			return nil
		}
	}
	return m.push(m.promptForm(m.prompts[0]))
}

// promptForm asks an engine prompt. Esc answers with the prompt's default, as a
// terminal prompt does at end of input.
func (m *model) promptForm(req transfer.PromptRequest) *form {
	q := req.Prompt
	title := q.Title
	if title == "" {
		title = "Question"
	}
	f := &form{title: title, prompt: req.ID}
	if q.Message != "" {
		for l := range strings.SplitSeq(q.Message, "\n") {
			f.lines = append(f.lines, clean(l))
		}
	}
	if req.Job != "" {
		f.lines = append(f.lines, stDim.Render("Job "+string(req.Job)))
	}
	switch q.Kind {
	case registry.PromptConfirm:
		f.buttons = []string{"Yes", "No"}
		if !isYes(q.Default) {
			f.initial = 1
		}
	case registry.PromptChoice:
		fl := choiceField("choice", "Choose", q.Choices, q.Default)
		fl.list = true
		f.fields = append(f.fields, fl)
	case registry.PromptText:
		f.fields = append(f.fields, textField("text", "Answer", q.Default))
	case registry.PromptSecret:
		f.fields = append(f.fields, secretField("secret", "Secret"))
	}
	if q.AllowApplyToAll {
		f.fields = append(f.fields, checkField("all", "Do the same for the rest of this job", false))
	}
	if q.Kind != registry.PromptConfirm {
		f.buttons = []string{"OK"}
	}
	f.done = func(m *model, f *form, b int) (tea.Cmd, bool) {
		var ans engine.PromptAnswer
		switch q.Kind {
		case registry.PromptConfirm:
			ans.Yes = b == 0
			if b < 0 {
				ans.Yes = isYes(q.Default)
			}
		case registry.PromptChoice:
			ans.Choice = f.value("choice")
			if b < 0 {
				ans.Choice = q.Default
			}
		case registry.PromptText:
			ans.Text = f.value("text")
			if b < 0 {
				ans.Text = q.Default
			}
		case registry.PromptSecret:
			if b >= 0 {
				ans.Secret = secret.New(f.value("secret"))
			}
		}
		ans.ApplyToAll = b >= 0 && f.checked("all")
		id := req.ID
		m.prompts = deletePrompt(m.prompts, id)
		m.pop(f)
		return tea.Batch(func() tea.Msg {
			if err := m.sess.AnswerPrompt(m.ctx, id, ans); err != nil && !errors.Is(err, vfs.ErrNotExist) {
				return errMsg{err}
			}
			return nil
		}, m.showPrompt()), true
	}
	return f
}

func deletePrompt(ps []transfer.PromptRequest, id engine.PromptID) []transfer.PromptRequest {
	out := ps[:0]
	for _, p := range ps {
		if p.ID != id {
			out = append(out, p)
		}
	}
	return out
}

func isYes(s string) bool {
	b, err := strconv.ParseBool(s)
	return err == nil && b || strings.EqualFold(s, "yes") || strings.EqualFold(s, "y")
}

// actionsMenu lists the backend actions that apply to the active panel.
func (m *model) actionsMenu() tea.Cmd {
	p := m.active
	return func() tea.Msg {
		specs, err := m.sess.Actions(m.ctx, p)
		if err != nil {
			return errMsg{err}
		}
		l := &list{title: "Actions", hint: "Enter runs · Esc closes", empty: "No actions apply here"}
		for _, s := range specs {
			l.items = append(l.items, listItem{cols: []string{clean(s.Label), clean(s.Description)}, data: s})
		}
		l.onSelect = func(m *model, l *list, it listItem) tea.Cmd {
			m.pop(l)
			return m.startAction(p, it.data.(action.Spec))
		}
		return pushMsg{l}
	}
}

// actionByID runs the action id from the palette or a key binding.
func (m *model) actionByID(id string) tea.Cmd {
	p := m.active
	return func() tea.Msg {
		specs, err := m.sess.Actions(m.ctx, p)
		if err != nil {
			return errMsg{err}
		}
		for _, s := range specs {
			if s.ID == id {
				return startActionMsg{panel: p, spec: s}
			}
		}
		return errMsg{fmt.Errorf("action %s doesn't apply here", id)}
	}
}

type startActionMsg struct {
	panel int
	spec  action.Spec
}

// startAction asks for an action's parameters, or confirms a destructive one, then
// runs it.
func (m *model) startAction(p int, spec action.Spec) tea.Cmd {
	if len(spec.Params) == 0 && !spec.Destructive {
		return m.runAction(p, spec, core.ActionRequest{ID: spec.ID})
	}
	return m.push(m.actionForm(p, spec))
}

// actionForm is a form for an action's parameters.
func (m *model) actionForm(p int, spec action.Spec) *form {
	f := &form{title: clean(spec.Label), danger: spec.Destructive, buttons: []string{"Run", "Cancel"}}
	if spec.Description != "" {
		f.lines = append(f.lines, clean(spec.Description))
	}
	for _, ps := range spec.Params {
		label := ps.Label
		if label == "" {
			label = ps.Key
		}
		if ps.Required {
			label += "*"
		}
		switch ps.Kind {
		case vfs.ParamBool:
			f.fields = append(f.fields, checkField(ps.Key, label, isYes(ps.Default)))
		case vfs.ParamEnum:
			choices := ps.Choices
			if !ps.Required {
				choices = append([]string{""}, choices...)
			}
			f.fields = append(f.fields, choiceField(ps.Key, label, choices, ps.Default))
		case vfs.ParamSecret:
			f.fields = append(f.fields, secretField(ps.Key, label))
		default:
			f.fields = append(f.fields, textField(ps.Key, label, ps.Default))
		}
		if ps.Help != "" {
			f.lines = append(f.lines, stDim.Render(clean(label+": "+ps.Help)))
		}
	}
	if spec.Destructive {
		f.initial = len(f.fields) + 1
	}
	f.done = func(m *model, f *form, b int) (tea.Cmd, bool) {
		if b != 0 {
			return nil, false
		}
		req := core.ActionRequest{ID: spec.ID, Params: map[string]string{}, Secrets: map[string]secret.Value{}}
		for _, ps := range spec.Params {
			v := f.value(ps.Key)
			if ps.Kind == vfs.ParamBool && v == "false" && ps.Default == "" {
				v = ""
			}
			if v == "" {
				if ps.Required {
					f.err = ps.Label + " is required"
					return nil, keep
				}
				continue
			}
			if err := ps.Validate(v); err != nil {
				f.err = err.Error()
				return nil, keep
			}
			if ps.Kind == vfs.ParamSecret {
				req.Secrets[ps.Key] = secret.New(v)
			} else {
				req.Params[ps.Key] = v
			}
		}
		return m.runAction(p, spec, req), false
	}
	return f
}

func (m *model) runAction(p int, spec action.Spec, req core.ActionRequest) tea.Cmd {
	label := ansiStrip(clean(spec.Label))
	m.setStatus(label+"…", false)
	return func() tea.Msg {
		res, err := m.sess.RunAction(m.ctx, p, req, func(pr action.Progress) {
			msg := label + ": " + pr.Message
			if pr.Total > 0 && pr.Done >= 0 {
				msg += fmt.Sprintf(" %d%%", pr.Done*100/pr.Total)
			}
			m.send(statusMsg{msg})
		})
		if err != nil {
			return errMsg{fmt.Errorf("%s: %w", label, err)}
		}
		if res.Download != "" {
			return jobMsg{id: res.Download, what: label + " download"}
		}
		msg := res.Message
		if msg == "" {
			msg = label + " done"
		}
		return statusMsg{msg}
	}
}
