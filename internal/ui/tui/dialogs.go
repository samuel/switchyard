package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"samuelks.com/switchyard/internal/core"
	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
)

// cwd is panel p's directory as an OS path when it is local, for relative locations.
func (m *model) cwd(p int) string {
	if loc := m.states[p].Location; loc.Site == vfs.LocalSite {
		return loc.Path
	}
	return ""
}

// locate parses a location typed in panel p.
func (m *model) locate(s string, p int) (vfs.Location, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return vfs.Location{}, errors.New("enter a location")
	}
	if m.opts.Locate == nil {
		return vfs.Location{Site: m.states[p].Location.Site, Path: s}, nil
	}
	return m.opts.Locate(s, m.cwd(p))
}

// targetsText names what an operation on panel p applies to: a quoted name or a count.
func (m *model) targetsText(p int) string {
	t := m.sess.Targets(p)
	if len(t) == 1 {
		return "“" + clean(t[0].Name) + "”"
	}
	return fmt.Sprintf("%d items", len(t))
}

func (m *model) patternForm(on bool) *form {
	p := m.active
	title := "Select"
	if !on {
		title = "Unselect"
	}
	return &form{
		title:   title,
		fields:  []field{textField("pattern", "Pattern", "*")},
		buttons: []string{"OK", "Cancel"},
		done: func(m *model, f *form, b int) (tea.Cmd, bool) {
			if b != 0 {
				return nil, false
			}
			n, err := m.sess.SelectPattern(p, f.value("pattern"), on)
			if err != nil {
				f.err = err.Error()
				return nil, keep
			}
			m.sync(p)
			m.setStatus(fmt.Sprintf("%s %d %s", strings.ToLower(title)+"ed", n, plural(n, "entry", "entries")), false)
			return nil, false
		},
	}
}

func (m *model) filterForm() *form {
	p := m.active
	return &form{
		title:   "Filter",
		lines:   []string{"Show only names containing the text, or matching it when it has * ? or [. Leave empty to show everything."},
		fields:  []field{textField("filter", "Filter", m.states[p].Filter)},
		buttons: []string{"OK", "Cancel"},
		done: func(m *model, f *form, b int) (tea.Cmd, bool) {
			if b == 0 {
				m.sess.SetFilter(p, strings.TrimSpace(f.value("filter")))
				m.sync(p)
			}
			return nil, false
		},
	}
}

func (m *model) gotoForm() *form {
	p := m.active
	return &form{
		title:   "Go to",
		lines:   []string{"A path, site:path, or URI."},
		fields:  []field{textField("loc", "Location", locText(m.states[p].Location))},
		buttons: []string{"Go", "Cancel"},
		done: func(m *model, f *form, b int) (tea.Cmd, bool) {
			if b != 0 {
				return nil, false
			}
			loc, err := m.locate(f.value("loc"), p)
			if err != nil {
				f.err = err.Error()
				return nil, keep
			}
			return m.navigate(p, loc), false
		},
	}
}

// navigate shows loc in panel p.
func (m *model) navigate(p int, loc vfs.Location) tea.Cmd {
	return m.do(func(ctx context.Context) error { return m.sess.Navigate(ctx, p, loc) })
}

func (m *model) mkdirForm() *form {
	p := m.active
	return &form{
		title:   "Make directory",
		fields:  []field{textField("name", "Name", "")},
		buttons: []string{"Create", "Cancel"},
		done: func(m *model, f *form, b int) (tea.Cmd, bool) {
			if b != 0 {
				return nil, false
			}
			name := f.value("name")
			return m.do(func(ctx context.Context) error { return m.sess.Mkdir(ctx, p, name) }), false
		},
	}
}

func (m *model) renameForm() tea.Cmd {
	p := m.active
	it, ok := m.states[p].Current()
	if !ok || it.Parent {
		return nil
	}
	return m.push(&form{
		title:   "Rename",
		lines:   []string{"Rename “" + clean(it.Name) + "” to:"},
		fields:  []field{textField("name", "Name", it.Name)},
		buttons: []string{"Rename", "Cancel"},
		done: func(m *model, f *form, b int) (tea.Cmd, bool) {
			name := f.value("name")
			if b != 0 || name == it.Name {
				return nil, false
			}
			return m.do(func(ctx context.Context) error { return m.sess.Rename(ctx, p, name) }), false
		},
	})
}

var conflictChoices = []string{"ask", "overwrite", "skip", "skip-same", "newer", "rename", "fail"}

// transferDialog asks where to copy or move the active panel's targets.
func (m *model) transferDialog(move bool) tea.Cmd {
	p := m.active
	if len(m.sess.Targets(p)) == 0 {
		return nil
	}
	what := m.targetsText(p)
	verb := "Copy"
	if move {
		verb = "Move"
	}
	return m.push(&form{
		title: verb,
		lines: []string{verb + " " + what + " to:"},
		fields: []field{
			textField("dest", "Into", locText(m.states[m.other()].Location)),
			choiceField("conflict", "If it exists", conflictChoices, "ask"),
			choiceField("symlinks", "Symlinks", []string{"default", "preserve", "follow", "skip"}, "default"),
		},
		buttons: []string{verb, "Cancel"},
		done: func(m *model, f *form, b int) (tea.Cmd, bool) {
			if b != 0 {
				return nil, false
			}
			dest, err := m.locate(f.value("dest"), p)
			if err != nil {
				f.err = err.Error()
				return nil, keep
			}
			var opts core.TransferOptions
			if opts.Conflict, err = transfer.ParseConflictPolicy(f.value("conflict")); err != nil {
				f.err = err.Error()
				return nil, keep
			}
			if opts.Symlinks, err = transfer.ParseSymlinkMode(f.value("symlinks")); err != nil {
				f.err = err.Error()
				return nil, keep
			}
			label := verb + " " + ansiStrip(what)
			return m.submit(label, func(ctx context.Context) (engine.JobID, error) {
				if move {
					return m.sess.Move(ctx, p, dest, opts)
				}
				return m.sess.Copy(ctx, p, dest, opts)
			}), false
		},
	})
}

// submit queues a job off the update loop and remembers it as label.
func (m *model) submit(label string, fn func(ctx context.Context) (engine.JobID, error)) tea.Cmd {
	return func() tea.Msg {
		id, err := fn(m.ctx)
		if err != nil {
			return errMsg{err}
		}
		return jobMsg{id: id, what: label}
	}
}

// deleteDialog confirms deleting the active panel's targets, saying whether they go to
// the trash.
func (m *model) deleteDialog(permanent bool) tea.Cmd {
	p := m.active
	if len(m.sess.Targets(p)) == 0 {
		return nil
	}
	return func() tea.Msg {
		info := m.sess.DeleteInfo(m.ctx, p, permanent)
		return pushMsg{m.deleteForm(p, permanent, info)}
	}
}

func (m *model) deleteForm(p int, permanent bool, info core.DeleteInfo) *form {
	what := m.targetsText(p)
	f := &form{buttons: []string{"Delete", "Cancel"}}
	switch {
	case info.Trash:
		f.title = info.Label
		f.lines = []string{info.Label + ": " + what + "?"}
		f.buttons[0] = "Trash"
	case permanent:
		f.title = "Delete permanently"
		f.lines = []string{"Delete " + what + " permanently? This can't be undone."}
		f.danger = true
	default:
		permanent = true
		f.title = "Delete permanently"
		f.lines = []string{"This location has no trash. Delete " + what + " permanently? This can't be undone."}
		f.danger = true
	}
	if f.danger {
		f.initial = 1
	}
	label := "Delete " + ansiStrip(what)
	f.done = func(m *model, _ *form, b int) (tea.Cmd, bool) {
		if b != 0 {
			return nil, false
		}
		return m.submit(label, func(ctx context.Context) (engine.JobID, error) {
			return m.sess.Delete(ctx, p, permanent)
		}), false
	}
	return f
}

// syncRequest is a sync previewed by a dry run, to run for real once confirmed.
type syncRequest struct {
	panel int
	src   vfs.Location
	dst   vfs.Location
	opts  core.SyncOptions
}

func (m *model) syncDialog() tea.Cmd {
	p := m.active
	src := m.states[p].Location
	return m.push(&form{
		title: "Sync",
		lines: []string{"Make a directory match " + showLoc(src) + ". A preview shows what would change before anything does."},
		fields: []field{
			textField("dest", "Into", locText(m.states[m.other()].Location)),
			choiceField("compare", "Same when", []string{"size-mtime", "size", "hash"}, "size-mtime"),
			checkField("mirror", "Delete files the source doesn't have", false),
			checkField("permanent", "Delete permanently instead of to the trash", false),
		},
		buttons: []string{"Preview", "Cancel"},
		done: func(m *model, f *form, b int) (tea.Cmd, bool) {
			if b != 0 {
				return nil, false
			}
			dst, err := m.locate(f.value("dest"), p)
			if err != nil {
				f.err = err.Error()
				return nil, keep
			}
			req := syncRequest{panel: p, src: src, dst: dst, opts: core.SyncOptions{
				Mirror: f.checked("mirror"), Permanent: f.checked("permanent"), DryRun: true,
			}}
			if req.opts.Compare, err = transfer.ParseCompareMode(f.value("compare")); err != nil {
				f.err = err.Error()
				return nil, keep
			}
			return func() tea.Msg {
				id, err := m.sess.Sync(m.ctx, p, dst, req.opts)
				if err != nil {
					return errMsg{err}
				}
				return dryRunMsg{id: id, req: req}
			}, false
		},
	})
}

type dryRunMsg struct {
	id  engine.JobID
	req syncRequest
}

// dryRunStarted remembers a preview, which may already have finished.
func (m *model) dryRunStarted(msg dryRunMsg) tea.Cmd {
	m.setStatus("Previewing the sync…", false)
	if st, ok := m.jobs[msg.id]; ok && (st.State.Done() || st.Resumable) {
		return m.syncPlan(msg.req, st)
	}
	m.dryRuns[msg.id] = msg.req
	return nil
}

// syncPlan shows what a previewed sync would do and runs it once confirmed; deletions
// make the confirmation a warning.
func (m *model) syncPlan(req syncRequest, st engine.JobState) tea.Cmd {
	if st.State != transfer.StateCompleted {
		msg := "Sync preview " + st.State.String()
		if st.Err != "" {
			msg += ": " + st.Err
		}
		m.setStatus(msg, true)
		return nil
	}
	m.setStatus("", false)
	counts := map[string]int{}
	var bytes int64
	for _, e := range st.Plan {
		counts[e.Op]++
		bytes += e.Size
	}
	if st.PlanTotal == 0 {
		return m.push(&form{title: "Sync", lines: []string{showLoc(req.dst) + " already matches " + showLoc(req.src) + "."}, buttons: []string{"OK"}})
	}
	var parts []string
	ops := make([]string, 0, len(counts))
	for op := range counts {
		ops = append(ops, op)
	}
	slices.Sort(ops)
	for _, op := range ops {
		parts = append(parts, fmt.Sprintf("%s %d", op, counts[op]))
	}
	lines := []string{
		fmt.Sprintf("%s → %s", showLoc(req.src), showLoc(req.dst)),
		fmt.Sprintf("%d %s: %s (%s to write)", st.PlanTotal, plural(st.PlanTotal, "change", "changes"), strings.Join(parts, ", "), humanBytes(bytes)),
		"",
	}
	const shown = 12
	for i, e := range st.Plan {
		if i == shown {
			break
		}
		lines = append(lines, fmt.Sprintf("  %-7s %s", e.Op, clean(e.Path)))
	}
	if st.PlanTotal > min(shown, len(st.Plan)) {
		lines = append(lines, fmt.Sprintf("  … and %d more", st.PlanTotal-min(shown, len(st.Plan))))
	}
	deletes := counts["delete"] + counts["trash"]
	f := &form{title: "Sync preview", lines: lines, buttons: []string{"Sync", "Cancel"}}
	if deletes > 0 {
		f.danger = true
		f.initial = 1
		how := "moved to the trash"
		if counts["delete"] > 0 {
			how = "deleted permanently"
		}
		f.lines = append(f.lines, "", fmt.Sprintf("%d %s will be %s.", deletes, plural(deletes, "entry", "entries"), how))
	}
	f.done = func(m *model, _ *form, b int) (tea.Cmd, bool) {
		if b != 0 {
			return nil, false
		}
		opts := req.opts
		opts.DryRun = false
		return m.submit("Sync to "+ansiStrip(showLoc(req.dst)), func(ctx context.Context) (engine.JobID, error) {
			return m.sess.Sync(ctx, req.panel, req.dst, opts)
		}), false
	}
	return m.push(f)
}

func (m *model) bookmarksList() *list {
	l := &list{title: "Bookmarks", hint: "Enter goes there · d deletes a bookmark · Esc closes", empty: "No bookmarks or recent locations"}
	if bm := m.sess.Bookmarks(); len(bm) > 0 {
		l.items = append(l.items, listItem{heading: true, cols: []string{"Bookmarks"}})
		for _, b := range bm {
			l.items = append(l.items, listItem{cols: []string{clean(b.Name), showLoc(b.Location)}, data: b})
		}
	}
	if rec := m.sess.Recent(); len(rec) > 0 {
		l.items = append(l.items, listItem{heading: true, cols: []string{"Recent"}})
		for _, loc := range rec {
			l.items = append(l.items, listItem{cols: []string{showLoc(loc)}, data: loc})
		}
	}
	l.first()
	p := m.active
	l.onSelect = func(m *model, l *list, it listItem) tea.Cmd {
		m.pop(l)
		switch d := it.data.(type) {
		case core.Bookmark:
			return m.navigate(p, d.Location)
		case vfs.Location:
			return m.navigate(p, d)
		}
		return nil
	}
	l.onKey = func(m *model, l *list, key string) tea.Cmd {
		it, ok := l.current()
		b, isBookmark := it.data.(core.Bookmark)
		if !ok || !isBookmark || (key != "d" && key != "delete") {
			return nil
		}
		if err := m.sess.RemoveBookmark(b.Name); err != nil {
			m.setStatus(err.Error(), true)
			return nil
		}
		m.pop(l)
		return m.push(m.bookmarksList())
	}
	return l
}

func (m *model) bookmarkForm() *form {
	loc := m.states[m.active].Location
	name := vfs.Base(loc.Path)
	if name == "/" || name == "" {
		name = loc.Site
	}
	return &form{
		title:   "Add bookmark",
		lines:   []string{showLoc(loc)},
		fields:  []field{textField("name", "Name", name)},
		buttons: []string{"Add", "Cancel"},
		done: func(m *model, f *form, b int) (tea.Cmd, bool) {
			if b != 0 {
				return nil, false
			}
			if err := m.sess.AddBookmark(strings.TrimSpace(f.value("name")), loc); err != nil {
				f.err = err.Error()
				return nil, keep
			}
			m.setStatus("Bookmarked "+showLoc(loc), false)
			return nil, false
		},
	}
}
