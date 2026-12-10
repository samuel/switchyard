package tui

import (
	"errors"
	"os/exec"
	"slices"

	tea "charm.land/bubbletea/v2"

	"samuelks.com/switchyard/internal/core"
	"samuelks.com/switchyard/internal/vfs"
)

type (
	editMsg struct {
		ed  *core.Edit
		loc vfs.Location
	}
	editorDoneMsg struct {
		ed  *core.Edit
		loc vfs.Location
		err error
	}
	shellDoneMsg struct{ err error }
)

// edit opens the file at the cursor in the external editor: remote files through a
// local copy that is uploaded if it changes.
func (m *model) edit(p int) tea.Cmd {
	it, ok := m.states[p].Current()
	if !ok || it.Parent || it.IsDir() {
		return nil
	}
	loc := vfs.Location{Site: m.states[p].Location.Site, Path: it.Path}
	return func() tea.Msg {
		ed, err := m.sess.BeginEdit(m.ctx, loc)
		if err != nil {
			return errMsg{err}
		}
		return editMsg{ed: ed, loc: loc}
	}
}

func (m *model) edited(msg editMsg) tea.Cmd {
	args := append(slices.Clone(m.opts.Editor[1:]), msg.ed.Path)
	c := exec.CommandContext(m.ctx, m.opts.Editor[0], args...) //nolint:gosec // the user's configured editor
	return tea.ExecProcess(c, func(err error) tea.Msg { return editorDoneMsg{ed: msg.ed, loc: msg.loc, err: err} })
}

func (m *model) editorDone(msg editorDoneMsg) tea.Cmd {
	if msg.err != nil {
		msg.ed.Discard()
		m.setStatus("editor: "+msg.err.Error(), true)
		return nil
	}
	return func() tea.Msg {
		changed, err := msg.ed.Finish(m.ctx)
		switch {
		case err != nil:
			return errMsg{err}
		case !changed:
			return statusMsg{"No changes to " + showLoc(msg.loc)}
		}
		m.refreshAll()
		return statusMsg{"Saved " + showLoc(msg.loc)}
	}
}

// shell runs the shell in the active panel's directory, which must be local.
func (m *model) shell() tea.Cmd {
	loc := m.states[m.active].Location
	if loc.Site != vfs.LocalSite {
		m.setStatus("The shell runs only in local directories", true)
		return nil
	}
	c := exec.CommandContext(m.ctx, m.opts.Shell) //nolint:gosec // the user's shell
	c.Dir = core.OSPath(loc.Path)
	return tea.ExecProcess(c, func(err error) tea.Msg { return shellDoneMsg{err} })
}

func (m *model) shellDone(msg shellDoneMsg) tea.Cmd {
	if _, isExit := errors.AsType[*exec.ExitError](msg.err); msg.err != nil && !isExit {
		m.setStatus("shell: "+msg.err.Error(), true)
	}
	return func() tea.Msg {
		m.refreshAll()
		return nil
	}
}

// refreshAll lists every panel again; called off the update loop.
func (m *model) refreshAll() {
	for i := range m.sess.Panels() {
		_ = m.sess.Refresh(m.ctx, i) // failures show in the panel
	}
}
