package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"samuelks.com/switchyard/internal/command"
	"samuelks.com/switchyard/internal/core"
	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
)

// Options configures the TUI.
type Options struct {
	Session  *core.Session
	Keymap   *command.Keymap
	Commands *command.Registry
	// Locate parses a location the user typed. cwd is the active panel's directory when
	// it is local, for relative paths, or "".
	Locate func(s, cwd string) (vfs.Location, error)
	// Editor is the command that edits a file, the path appended; default "vi".
	Editor []string
	// Shell is the program Ctrl-O runs in a local panel's directory; default "/bin/sh".
	Shell string
	// Schemes lists the backend schemes sites may use.
	Schemes []string
	// ChordTimeout is how long a key that starts a chord waits for the next; default
	// 800ms.
	ChordTimeout time.Duration
	// Now returns the current time; default time.Now.
	Now func() time.Time
}

// Run runs the TUI until the user quits or ctx ends.
func Run(ctx context.Context, opts Options, popts ...tea.ProgramOption) error {
	m := newModel(ctx, opts)
	defer m.stop()
	_, err := tea.NewProgram(m, append([]tea.ProgramOption{tea.WithContext(ctx)}, popts...)...).Run()
	if errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil {
		return nil
	}
	return err
}

// overlay is a dialog, list, or full-screen view over the panels.
type overlay interface {
	context() command.Context
	fullscreen() bool
	// command runs a command resolved in the overlay's context.
	command(m *model, id string) tea.Cmd
	// key handles a key no binding took.
	key(m *model, k tea.KeyPressMsg) tea.Cmd
	// other handles other messages, such as pastes.
	other(m *model, msg tea.Msg) tea.Cmd
	view(m *model) string
}

type model struct {
	opts   Options
	sess   *core.Session
	km     *command.Keymap
	res    *command.Resolver
	ctx    context.Context
	cancel context.CancelFunc
	inbox  chan tea.Msg

	width, height int
	active        int
	states        []core.PanelState
	tops          []int // first row shown in each panel
	overlays      []overlay
	status        string
	statusErr     bool
	jobs          map[engine.JobID]engine.JobState
	mine          map[engine.JobID]string // jobs started here, with what to call them
	dryRuns       map[engine.JobID]syncRequest
	prompts       []transfer.PromptRequest
	chordSeq      int
	lastClick     click
	geom          geometry
}

type click struct {
	x, y int
	at   time.Time
}

// geometry records where the last view put things, for the mouse.
type geometry struct {
	panelX    []int // left edge of each panel
	panelW    []int
	rowsY     int // screen row of the first entry row
	rows      int // entry rows per panel
	barKeys   []barKey
	overlayAt [2]int // top overlay's position
	overlayWH [2]int
}

type barKey struct {
	x0, x1 int
	id     string
}

type (
	eventMsg  core.Event
	statusMsg struct{ text string }
	errMsg    struct{ err error }
	chordMsg  struct{ seq int }
	inboxMsg  struct{ msg tea.Msg }
	probeMsg  struct{ ch chan string }
	pushMsg   struct{ o overlay }
	viewerMsg struct{ v *viewer }
	jobMsg    struct {
		id   engine.JobID
		what string
	}
)

func newModel(ctx context.Context, opts Options) *model {
	if opts.Commands == nil {
		opts.Commands = command.Builtin()
	}
	if opts.ChordTimeout <= 0 {
		opts.ChordTimeout = 800 * time.Millisecond
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if len(opts.Editor) == 0 {
		opts.Editor = []string{"vi"}
	}
	if opts.Shell == "" {
		opts.Shell = "/bin/sh"
	}
	ctx, cancel := context.WithCancel(ctx)
	n := opts.Session.Panels()
	m := &model{
		opts: opts, sess: opts.Session, km: opts.Keymap, res: command.NewResolver(opts.Keymap),
		ctx: ctx, cancel: cancel, inbox: make(chan tea.Msg, 64),
		width: 80, height: 24, states: make([]core.PanelState, n), tops: make([]int, n),
		jobs: make(map[engine.JobID]engine.JobState), mine: make(map[engine.JobID]string),
		dryRuns: make(map[engine.JobID]syncRequest),
	}
	for i := range n {
		m.states[i] = m.sess.Panel(i)
	}
	go func() {
		for ev, err := range m.sess.Subscribe(ctx) {
			if err != nil {
				return
			}
			select {
			case m.inbox <- eventMsg(ev):
			case <-ctx.Done():
				return
			}
		}
	}()
	return m
}

func (m *model) stop() { m.cancel() }

// send delivers msg to the update loop from any goroutine.
func (m *model) send(msg tea.Msg) {
	select {
	case m.inbox <- msg:
	case <-m.ctx.Done():
	}
}

func (m *model) waitInbox() tea.Cmd {
	return func() tea.Msg {
		select {
		case msg := <-m.inbox:
			return inboxMsg{msg}
		case <-m.ctx.Done():
			return nil
		}
	}
}

// Init implements tea.Model: list the panels and start following events.
func (m *model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.waitInbox()}
	jobs := func() tea.Msg {
		st, err := m.sess.Jobs(m.ctx)
		if err != nil {
			return nil
		}
		for _, j := range st {
			m.send(eventMsg(core.Event{Kind: core.EventJob, Job: &j}))
		}
		return nil
	}
	cmds = append(cmds, jobs)
	for i, st := range m.states {
		loc := st.Location
		cmds = append(cmds, m.do(func(ctx context.Context) error { return m.sess.Navigate(ctx, i, loc) }))
	}
	return tea.Batch(cmds...)
}

// do runs fn off the update loop, reporting a failure on the status line.
func (m *model) do(fn func(ctx context.Context) error) tea.Cmd {
	return func() tea.Msg {
		if err := fn(m.ctx); err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return errMsg{err}
		}
		return nil
	}
}

// revalidate lists panel p's directory again if its cached listing may be out of date;
// the listing on display stays until the new one arrives.
func (m *model) revalidate(p int) tea.Cmd {
	return func() tea.Msg {
		_ = m.sess.Revalidate(m.ctx, p) // failures show in the panel
		return nil
	}
}

// Update implements tea.Model.
func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case inboxMsg:
		_, cmd := m.Update(msg.msg)
		return m, tea.Batch(cmd, m.waitInbox())
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case tea.FocusMsg:
		var cmds []tea.Cmd
		for i := range m.sess.Panels() {
			cmds = append(cmds, m.revalidate(i))
		}
		return m, tea.Batch(cmds...)
	case tea.KeyPressMsg:
		return m, m.keyPress(msg)
	case tea.MouseMsg:
		return m, m.mouse(msg)
	case chordMsg:
		if msg.seq == m.chordSeq && m.res.Pending() != "" {
			return m, m.runAll(m.res.Timeout().Commands)
		}
	case eventMsg:
		return m, m.event(core.Event(msg))
	case statusMsg:
		m.setStatus(msg.text, false)
	case errMsg:
		m.setStatus(msg.err.Error(), true)
	case pushMsg:
		return m, m.push(msg.o)
	case viewerMsg:
		return m, m.push(msg.v)
	case startActionMsg:
		return m, m.startAction(msg.panel, msg.spec)
	case dryRunMsg:
		return m, m.dryRunStarted(msg)
	case jobMsg:
		m.mine[msg.id] = msg.what
		m.setStatus(fmt.Sprintf("%s queued as job %s", msg.what, msg.id), false)
	case probeMsg:
		msg.ch <- ansi.Strip(m.render())
	case tea.PasteMsg:
		if top := m.top(); top != nil {
			return m, top.other(m, msg)
		}
	case editMsg:
		return m, m.edited(msg)
	case editorDoneMsg:
		return m, m.editorDone(msg)
	case shellDoneMsg:
		return m, m.shellDone(msg)
	default:
		if top := m.top(); top != nil {
			return m, top.other(m, msg)
		}
	}
	return m, nil
}

func (m *model) setStatus(s string, isErr bool) {
	m.status, m.statusErr = s, isErr
}

// context is the command context of the topmost view.
func (m *model) context() command.Context {
	if top := m.top(); top != nil {
		return top.context()
	}
	return command.Panel
}

func (m *model) top() overlay {
	if len(m.overlays) == 0 {
		return nil
	}
	return m.overlays[len(m.overlays)-1]
}

func (m *model) push(o overlay) tea.Cmd {
	m.overlays = append(m.overlays, o)
	m.res.Reset()
	if f, ok := o.(*form); ok {
		return f.setFocus(f.initial)
	}
	if p, ok := o.(*palette); ok {
		return p.input.Focus()
	}
	return nil
}

// pop removes o from the stack, wherever it is.
func (m *model) pop(o overlay) {
	m.overlays = slices.DeleteFunc(m.overlays, func(x overlay) bool { return x == o })
	m.res.Reset()
	if v, ok := o.(*viewer); ok {
		v.close()
	}
}

func (m *model) keyPress(k tea.KeyPressMsg) tea.Cmd {
	if !m.statusErr || m.top() == nil {
		m.status, m.statusErr = "", false
	}
	r := m.res.Key(m.context(), k.String())
	cmds := []tea.Cmd{m.runAll(r.Commands)}
	if r.Pending {
		m.chordSeq++
		seq := m.chordSeq
		cmds = append(cmds, tea.Tick(m.opts.ChordTimeout, func(time.Time) tea.Msg { return chordMsg{seq} }))
	}
	if r.Unbound {
		if top := m.top(); top != nil {
			cmds = append(cmds, top.key(m, k))
		}
	}
	return tea.Batch(cmds...)
}

func (m *model) runAll(ids []string) tea.Cmd {
	var cmds []tea.Cmd
	for _, id := range ids {
		cmds = append(cmds, m.run(id))
	}
	return tea.Batch(cmds...)
}

// run runs command id in the topmost view.
func (m *model) run(id string) tea.Cmd {
	if strings.HasPrefix(id, "app.") {
		return m.global(id)
	}
	if a, ok := command.IsAction(id); ok {
		return m.actionByID(a)
	}
	if top := m.top(); top != nil {
		return top.command(m, id)
	}
	return m.panelCommand(id)
}

func (m *model) global(id string) tea.Cmd {
	switch id {
	case command.AppQuit:
		return m.confirmQuit()
	case command.AppPalette:
		return m.openPalette()
	case command.AppHelp:
		return m.push(m.helpList())
	case command.AppQueue:
		for _, o := range m.overlays {
			if q, ok := o.(*queueView); ok {
				m.pop(q)
				return nil
			}
		}
		return m.push(newQueueView())
	case command.AppConnections:
		return m.openSites()
	}
	return nil
}

func (m *model) confirmQuit() tea.Cmd {
	active := 0
	for _, j := range m.jobs {
		if j.Active() {
			active++
		}
	}
	if active == 0 {
		return tea.Quit
	}
	return m.push(&form{
		title:   "Quit",
		lines:   []string{fmt.Sprintf("%d %s still running. Quit anyway? Jobs in the daemon keep running; others are interrupted and can be resumed later.", active, plural(active, "job is", "jobs are"))},
		buttons: []string{"Quit", "Cancel"},
		done: func(_ *model, _ *form, b int) (tea.Cmd, bool) {
			if b == 0 {
				return tea.Quit, false
			}
			return nil, false
		},
	})
}

func (m *model) event(ev core.Event) tea.Cmd {
	switch ev.Kind {
	case core.EventPanel:
		m.states[ev.Panel] = m.sess.Panel(ev.Panel)
	case core.EventJob:
		return m.jobEvent(*ev.Job)
	case core.EventPrompt:
		m.prompts = append(m.prompts, *ev.Prompt)
		return m.showPrompt()
	case core.EventPromptClosed:
		m.prompts = slices.DeleteFunc(m.prompts, func(p transfer.PromptRequest) bool { return p.ID == ev.PromptID })
		for _, o := range m.overlays {
			if f, ok := o.(*form); ok && f.prompt == ev.PromptID {
				m.pop(f)
			}
		}
		return m.showPrompt()
	case core.EventError:
		m.setStatus(ev.Err.Error(), true)
	}
	return nil
}

func (m *model) jobEvent(st engine.JobState) tea.Cmd {
	prev, seen := m.jobs[st.ID]
	m.jobs[st.ID] = st
	stopped := func(j engine.JobState) bool { return j.State.Done() || j.Resumable }
	finished := stopped(st) && (!seen || !stopped(prev))
	if !finished {
		return nil
	}
	if req, ok := m.dryRuns[st.ID]; ok {
		delete(m.dryRuns, st.ID)
		return m.syncPlan(req, st)
	}
	what, ok := m.mine[st.ID]
	if !ok {
		return nil
	}
	delete(m.mine, st.ID)
	p := st.Progress
	switch {
	case st.State == transfer.StateCompleted && p.Failed == 0:
		m.setStatus(fmt.Sprintf("%s finished: %d %s", what, p.Files, plural(int(p.Files), "file", "files")), false)
	case st.State == transfer.StateCompleted:
		m.setStatus(fmt.Sprintf("%s finished with %d failed (see the queue, %s)", what, p.Failed, m.keyHint(command.AppQueue)), true)
	case st.State == transfer.StateNeedsInput:
		m.setStatus(fmt.Sprintf("%s needs input: %s", what, st.Input), true)
	default:
		msg := fmt.Sprintf("%s %s", what, st.State)
		if st.Err != "" {
			msg += ": " + st.Err
		}
		m.setStatus(msg, st.State != transfer.StateCanceled)
	}
	return nil
}

// keyHint names a key for command id in the current context, for messages.
func (m *model) keyHint(id string) string {
	keys := m.km.KeysFor(m.context(), id)
	if len(keys) == 0 {
		keys = m.km.KeysFor(command.Panel, id)
	}
	if len(keys) == 0 {
		return id
	}
	return command.Display(keys[0])
}

// View implements tea.Model.
func (m *model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.ReportFocus = true
	st := m.states[m.active]
	v.WindowTitle = "yard: " + ansi.Strip(showLoc(st.Location))
	return v
}

func (m *model) render() string {
	w, h := max(m.width, 20), max(m.height, 6)
	var base string
	full := -1
	for i, o := range m.overlays {
		if o.fullscreen() {
			full = i
		}
	}
	if full >= 0 {
		base = m.overlays[full].view(m)
	} else {
		base = m.renderPanels(w, h-2)
	}
	base = padLines(base, h-2) + "\n" + m.renderStatus(w) + "\n" + m.renderBar(w)
	layers := []*lipgloss.Layer{lipgloss.NewLayer(base)}
	for i := full + 1; i < len(m.overlays); i++ {
		o := m.overlays[i]
		if o.fullscreen() {
			continue
		}
		s := o.view(m)
		ow, oh := lipgloss.Size(s)
		x, y := max((w-ow)/2, 0), max((h-2-oh)/3, 0)
		if l, ok := o.(*list); ok {
			l.firstRowY = y + 1
		}
		m.geom.overlayAt, m.geom.overlayWH = [2]int{x, y}, [2]int{ow, oh}
		layers = append(layers, lipgloss.NewLayer(s).X(x).Y(y).Z(i+1))
	}
	if len(layers) == 1 {
		return base
	}
	return lipgloss.NewCompositor(layers...).Render()
}

func (m *model) renderStatus(w int) string {
	left := m.status
	switch {
	case m.res.Pending() != "":
		left = command.Display(m.res.Pending()) + " …"
	case left == "" && len(m.prompts) > 0:
		left = fmt.Sprintf("%d %s waiting", len(m.prompts), plural(len(m.prompts), "question", "questions"))
	}
	right := m.jobsSummary()
	left = fit(clean(left), max(w-width(right)-1, 0))
	if m.statusErr {
		left = stError.Render(left)
	}
	return left + " " + right
}

// jobsSummary describes running jobs: "2 jobs 45%".
func (m *model) jobsSummary() string {
	var n int
	var done, total int64
	for _, j := range m.jobs {
		if !j.Active() {
			continue
		}
		n++
		done += j.Progress.Bytes
		total += j.Progress.BytesTotal
	}
	if n == 0 {
		return ""
	}
	s := fmt.Sprintf("%d %s", n, plural(n, "job", "jobs"))
	if total > 0 {
		s += fmt.Sprintf(" %d%%", done*100/total)
	}
	return stWarn.Render(s)
}

// shortLabels name commands on the F-key bar.
var shortLabels = map[string]string{
	command.AppHelp: "Help", command.PanelActions: "Action", command.PanelView: "View",
	command.PanelEdit: "Edit", command.PanelCopy: "Copy", command.PanelMove: "Move",
	command.PanelMkdir: "Mkdir", command.PanelDelete: "Delete", command.AppPalette: "Menu",
	command.AppQuit: "Quit", command.ViewerWrap: "Wrap", command.ViewerClose: "Close",
	command.ViewerHex: "Hex", command.QueueClose: "Close", command.PanelRename: "Rename",
	command.PanelDeletePermanent: "Erase", command.AppQueue: "Queue",
}

func (m *model) renderBar(w int) string {
	ctx := m.context()
	cell := max(w/10, 4)
	var b strings.Builder
	m.geom.barKeys = m.geom.barKeys[:0]
	x := 0
	for n := 1; n <= 10; n++ {
		id, _ := m.km.Lookup(ctx, "f"+strconv.Itoa(n))
		label := shortLabels[id]
		if label == "" && id != "" {
			label = id[strings.LastIndexByte(id, '.')+1:]
		}
		num := strconv.Itoa(n)
		cw := cell
		if n == 10 {
			cw = max(w-x, 0)
		}
		lw := max(cw-width(num), 0)
		b.WriteString(stKeyNum.Render(num) + stKeyLabel.Render(fit(label, lw)))
		if id != "" {
			m.geom.barKeys = append(m.geom.barKeys, barKey{x0: x, x1: x + cw, id: id})
		}
		x += cw
	}
	return b.String()
}

func (m *model) helpList() *list {
	reg := m.opts.Commands
	l := &list{title: "Key bindings", full: true, hint: "Esc closes"}
	for _, ctx := range []command.Context{command.Panel, command.Global, command.Viewer, command.Queue, command.Dialog} {
		l.items = append(l.items, listItem{heading: true, cols: []string{string(ctx)}})
		for _, b := range m.km.Bindings(ctx) {
			label := b.Command
			if c, ok := reg.Get(b.Command); ok {
				label = c.Label
			}
			l.items = append(l.items, listItem{cols: []string{command.Display(b.Keys), label, b.Command}})
		}
	}
	l.first()
	return l
}
