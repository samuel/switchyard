package tui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"samuelks.com/switchyard/internal/command"
	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/transfer"
)

// queueView lists jobs, newest first.
type queueView struct {
	cursor engine.JobID
	top    int
	rows   int
}

func newQueueView() *queueView { return &queueView{} }

func (q *queueView) context() command.Context { return command.Queue }
func (q *queueView) fullscreen() bool         { return true }

// sorted returns the jobs newest first.
func (q *queueView) sorted(m *model) []engine.JobState {
	jobs := make([]engine.JobState, 0, len(m.jobs))
	for _, j := range m.jobs {
		jobs = append(jobs, j)
	}
	slices.SortFunc(jobs, func(a, b engine.JobState) int {
		if c := b.Created.Compare(a.Created); c != 0 {
			return c
		}
		ai, _ := strconv.Atoi(string(a.ID))
		bi, _ := strconv.Atoi(string(b.ID))
		return cmp.Or(cmp.Compare(bi, ai), strings.Compare(string(b.ID), string(a.ID)))
	})
	return jobs
}

// index finds the cursor's row, defaulting to the first.
func (q *queueView) index(jobs []engine.JobState) int {
	for i, j := range jobs {
		if j.ID == q.cursor {
			return i
		}
	}
	return 0
}

func (q *queueView) command(m *model, id string) tea.Cmd {
	jobs := q.sorted(m)
	if len(jobs) == 0 {
		if id == command.QueueClose {
			m.pop(q)
		}
		return nil
	}
	i := q.index(jobs)
	moveTo := func(n int) { q.cursor = jobs[max(min(n, len(jobs)-1), 0)].ID }
	page := max(q.rows-1, 1)
	cur := jobs[i]
	control := func(kind transfer.OpKind, what string) tea.Cmd {
		id := cur.ID
		return m.do(func(ctx context.Context) error {
			if err := m.sess.ControlJob(ctx, id, engine.JobOp{Kind: kind}); err != nil {
				return fmt.Errorf("%s job %s: %w", what, id, err)
			}
			return nil
		})
	}
	switch id {
	case command.NavUp:
		moveTo(i - 1)
	case command.NavDown:
		moveTo(i + 1)
	case command.NavPgUp:
		moveTo(i - page)
	case command.NavPgDown:
		moveTo(i + page)
	case command.NavHome:
		moveTo(0)
	case command.NavEnd:
		moveTo(len(jobs) - 1)
	case command.QueueClose:
		m.pop(q)
	case command.QueuePause:
		return control(transfer.OpPause, "pause")
	case command.QueueResume:
		return control(transfer.OpResume, "resume")
	case command.QueueCancel:
		if cur.State.Done() {
			return nil
		}
		return m.push(&form{
			title:   "Cancel job",
			lines:   []string{fmt.Sprintf("Cancel job %s (%s)? Finished files stay; partial files are removed.", cur.ID, jobSummary(cur))},
			buttons: []string{"Cancel job", "Keep running"},
			initial: 1,
			done: func(_ *model, _ *form, b int) (tea.Cmd, bool) {
				if b == 0 {
					return control(transfer.OpCancel, "cancel"), false
				}
				return nil, false
			},
		})
	case command.QueueDetails:
		return m.push(jobDetails(cur))
	}
	return nil
}

func (q *queueView) key(*model, tea.KeyPressMsg) tea.Cmd { return nil }
func (q *queueView) other(*model, tea.Msg) tea.Cmd       { return nil }

func (q *queueView) view(m *model) string {
	w, h := m.width, max(m.height-2, 3)
	jobs := q.sorted(m)
	q.rows = max(h-2, 1)
	i := q.index(jobs)
	if len(jobs) > 0 {
		q.cursor = jobs[i].ID
	}
	if i < q.top {
		q.top = i
	}
	if i >= q.top+q.rows {
		q.top = i - q.rows + 1
	}
	hint := fmt.Sprintf("%s pause · %s resume · %s cancel · %s details · %s closes",
		m.keyHint(command.QueuePause), m.keyHint(command.QueueResume), m.keyHint(command.QueueCancel),
		m.keyHint(command.QueueDetails), m.keyHint(command.QueueClose))
	lines := []string{stHeader.Render(fit("Jobs", w)), stDim.Render(fit(hint, w))}
	if len(jobs) == 0 {
		lines = append(lines, "No jobs")
	}
	for r := q.top; r < len(jobs) && r < q.top+q.rows; r++ {
		j := jobs[r]
		row := fmt.Sprintf("%5s  %-8s %-11s %s  %s", j.ID, j.Spec.Kind, stateText(j), progressText(j), jobSummary(j))
		row = fit(row, w)
		switch {
		case r == i:
			row = stCursor.Render(row)
		case j.State == transfer.StateFailed || j.Progress.Failed > 0:
			row = stError.Render(row)
		case j.Active():
			row = stWarn.Render(row)
		}
		lines = append(lines, row)
	}
	return padLines(strings.Join(lines, "\n"), h)
}

func stateText(j engine.JobState) string {
	if j.Progress.Planning && j.Active() {
		return "planning"
	}
	return j.State.String()
}

// progressText is a job's progress as "45% 12/30 3.1 MiB/s".
func progressText(j engine.JobState) string {
	p := j.Progress
	pct := "    "
	if p.BytesTotal > 0 {
		pct = fmt.Sprintf("%3d%%", p.Bytes*100/p.BytesTotal)
	} else if j.State == transfer.StateCompleted {
		pct = "100%"
	}
	s := fmt.Sprintf("%s %d/%d", pct, p.Files, p.FilesTotal)
	if j.Active() && p.Rate > 0 {
		s += " " + humanBytes(int64(p.Rate)) + "/s"
		if p.ETA > 0 {
			s += " " + p.ETA.Round(time.Second).String()
		}
	}
	return pad(s, 26)
}

// jobSummary names a job's sources and destination.
func jobSummary(j engine.JobState) string {
	src := ""
	switch len(j.Spec.Sources) {
	case 0:
	case 1:
		src = showLoc(j.Spec.Sources[0])
	default:
		src = fmt.Sprintf("%s and %d more", showLoc(j.Spec.Sources[0]), len(j.Spec.Sources)-1)
	}
	if j.Spec.Dest.Site == "" && j.Spec.Dest.Path == "" {
		return src
	}
	if src == "" {
		return "→ " + showLoc(j.Spec.Dest)
	}
	return src + " → " + showLoc(j.Spec.Dest)
}

func jobDetails(j engine.JobState) *form {
	lines := []string{
		fmt.Sprintf("%s, %s", j.Spec.Kind, stateText(j)),
		jobSummary(j),
		strings.TrimSpace(progressText(j)),
	}
	if p := j.Progress; p.Skipped > 0 || p.Failed > 0 {
		lines = append(lines, fmt.Sprintf("%d skipped, %d failed", p.Skipped, p.Failed))
	}
	if j.Err != "" {
		lines = append(lines, "", stError.Render(clean(j.Err)))
	}
	if j.Input != "" {
		lines = append(lines, "Waiting for: "+clean(j.Input))
	}
	for _, c := range j.Progress.Current {
		s := c.Op + " " + clean(c.Path)
		if c.Size > 0 {
			s += fmt.Sprintf(" %d%%", c.Bytes*100/c.Size)
		}
		lines = append(lines, "  "+s)
	}
	if len(j.Errors) > 0 {
		lines = append(lines, "", fmt.Sprintf("Errors (%d):", j.ErrorCount))
		for _, e := range j.Errors {
			lines = append(lines, "  "+clean(e.Op+" "+e.Path+": "+e.Err))
		}
	}
	return &form{title: "Job " + string(j.ID), lines: lines, buttons: []string{"Close"}}
}
