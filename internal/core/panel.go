package core

import (
	"cmp"
	"context"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/vfs"
)

// SortKey is the column a panel sorts by. Directories always come first.
type SortKey int

// Sort keys.
const (
	SortName SortKey = iota
	SortSize
	SortModTime
	SortExt
)

func (k SortKey) String() string {
	switch k {
	case SortSize:
		return "size"
	case SortModTime:
		return "modified"
	case SortExt:
		return "extension"
	default:
		return "name"
	}
}

// Sort is a panel's order.
type Sort struct {
	Key     SortKey
	Reverse bool
}

// Item is one row of a panel.
type Item struct {
	vfs.Entry
	// Parent marks the ".." row, present when the panel is below the root.
	Parent   bool
	Selected bool
}

// PanelState is a snapshot of a panel.
type PanelState struct {
	ID       int
	Location vfs.Location
	Items    []Item
	Cursor   int
	// Selected counts the selected items; SelectedSize sums the sizes of the selected
	// files.
	Selected     int
	SelectedSize int64
	Sort         Sort
	Filter       string
	ShowHidden   bool
	// Loading means a listing is under way; Items still shows the previous one.
	Loading bool
	// Err is why the last listing of Location failed, if it did.
	Err error
	// Usage is the volume's space, when the backend reports it.
	Usage *vfs.Usage
	// Listed is when Items was listed; a cached listing can be older than this session.
	Listed time.Time
	// Revalidating means a cached listing is on display while the engine lists the
	// directory again; Items update when it ends.
	Revalidating bool
	CanBack      bool
	CanForward   bool
}

// Current returns the item at the cursor.
func (p PanelState) Current() (Item, bool) {
	if p.Cursor < 0 || p.Cursor >= len(p.Items) {
		return Item{}, false
	}
	return p.Items[p.Cursor], true
}

type panel struct {
	id           int
	loc          vfs.Location
	entries      []vfs.Entry // the listing, unfiltered
	items        []Item      // entries filtered and sorted, ".." first
	cursor       int
	selected     map[string]bool
	sort         Sort
	filter       string
	showHidden   bool
	loading      int // listings under way
	err          error
	usage        *vfs.Usage
	listed       time.Time
	version      uint64 // the engine's version of the listing; 0 when uncached
	revalidating bool
	gen          uint64 // counts navigations; a listing commits only if none started since
	// seq counts listings started; shown is the seq of the listing on display, so an
	// older listing finishing late never replaces a newer one.
	seq, shown uint64
	history    []vfs.Location
	histPos    int
}

func newPanel(id int, loc vfs.Location, showHidden bool) *panel {
	p := &panel{id: id, loc: loc, showHidden: showHidden, selected: make(map[string]bool), history: []vfs.Location{loc}}
	p.rebuild("")
	return p
}

func (p *panel) snapshot() PanelState {
	st := PanelState{
		ID: p.id, Location: p.loc, Items: slices.Clone(p.items), Cursor: p.cursor, Sort: p.sort,
		Filter: p.filter, ShowHidden: p.showHidden, Loading: p.loading > 0, Err: p.err,
		Listed: p.listed, Revalidating: p.revalidating, CanBack: p.histPos > 0, CanForward: p.histPos < len(p.history)-1,
	}
	if p.usage != nil {
		u := *p.usage
		st.Usage = &u
	}
	for _, it := range p.items {
		if it.Selected {
			st.Selected++
			if it.Type == vfs.TypeFile && it.Size > 0 {
				st.SelectedSize += it.Size
			}
		}
	}
	return st
}

// rebuild recomputes the visible items from the listing, keeping the cursor on the
// item named keep (or the current one when keep is "").
func (p *panel) rebuild(keep string) {
	if keep == "" {
		if it, ok := p.current(); ok {
			keep = it.Name
			if it.Parent {
				keep = ".."
			}
		}
	}
	var items []Item
	if p.loc.Path != "/" {
		items = append(items, Item{Name: "..", Path: vfs.Dir(p.loc.Path), Type: vfs.TypeDir, Size: -1, Parent: true})
	}
	filter := fold(p.filter)
	glob := strings.ContainsAny(p.filter, "*?[")
	var rows []Item
	for _, e := range p.entries {
		if !p.showHidden && strings.HasPrefix(e.Name, ".") {
			continue
		}
		if filter != "" {
			name := fold(e.Name)
			if glob {
				if ok, _ := path.Match(filter, name); !ok {
					continue
				}
			} else if !strings.Contains(name, filter) {
				continue
			}
		}
		rows = append(rows, Item{Entry: e, Selected: p.selected[e.Name]})
	}
	slices.SortStableFunc(rows, func(a, b Item) int { return compareItems(a.Entry, b.Entry, p.sort) })
	items = append(items, rows...)
	p.items = items
	p.cursor = 0
	for i, it := range p.items {
		if (it.Parent && keep == "..") || (!it.Parent && it.Name == keep) {
			p.cursor = i
			break
		}
	}
	if p.cursor >= len(p.items) {
		p.cursor = max(len(p.items)-1, 0)
	}
}

func (p *panel) current() (Item, bool) {
	if p.cursor < 0 || p.cursor >= len(p.items) {
		return Item{}, false
	}
	return p.items[p.cursor], true
}

func compareItems(a, b vfs.Entry, s Sort) int {
	if ad, bd := a.Type == vfs.TypeDir, b.Type == vfs.TypeDir; ad != bd {
		if ad {
			return -1
		}
		return 1
	}
	var c int
	switch s.Key {
	case SortSize:
		c = cmp.Compare(a.Size, b.Size)
	case SortModTime:
		c = a.ModTime.Compare(b.ModTime)
	case SortExt:
		c = naturalCompare(fold(ext(a.Name)), fold(ext(b.Name)))
	}
	if c == 0 {
		c = naturalCompare(fold(a.Name), fold(b.Name))
	}
	if c == 0 {
		c = strings.Compare(a.Name, b.Name)
	}
	if s.Reverse {
		c = -c
	}
	return c
}

func ext(name string) string {
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		return name[i+1:]
	}
	return ""
}

var folder = cases.Fold()

// fold returns s in NFC, case folded, for comparing names.
func fold(s string) string {
	return folder.String(norm.NFC.String(s))
}

// naturalCompare orders strings with runs of digits compared by value: "f2" < "f10".
func naturalCompare(a, b string) int {
	for a != "" && b != "" {
		da, db := digits(a), digits(b)
		if da > 0 && db > 0 {
			na, nb := strings.TrimLeft(a[:da], "0"), strings.TrimLeft(b[:db], "0")
			if c := cmp.Compare(len(na), len(nb)); c != 0 {
				return c
			}
			if c := strings.Compare(na, nb); c != 0 {
				return c
			}
			a, b = a[da:], b[db:]
			continue
		}
		if a[0] != b[0] {
			return cmp.Compare(a[0], b[0])
		}
		a, b = a[1:], b[1:]
	}
	return cmp.Compare(len(a), len(b))
}

func digits(s string) int {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	return n
}

// Panels returns the number of panels.
func (s *Session) Panels() int { return len(s.panels) }

// Panel returns a snapshot of panel id.
func (s *Session) Panel(id int) PanelState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.panel(id).snapshot()
}

func (s *Session) panel(id int) *panel {
	if id < 0 || id >= len(s.panels) {
		panic(fmt.Sprintf("core: no panel %d", id))
	}
	return s.panels[id]
}

// update changes panel id under the lock and announces the change.
func (s *Session) update(id int, fn func(p *panel)) {
	s.mu.Lock()
	fn(s.panel(id))
	s.mu.Unlock()
	s.emit(Event{Kind: EventPanel, Panel: id})
}

// Navigate lists loc and shows it in panel id. On failure the panel keeps its location.
func (s *Session) Navigate(ctx context.Context, id int, loc vfs.Location) error {
	return s.navigate(ctx, id, loc, "", true)
}

// navigate lists loc and shows it with the cursor on keep, adding it to the history when
// record is set.
func (s *Session) navigate(ctx context.Context, id int, loc vfs.Location, keep string, record bool) error {
	loc.Path = vfs.Clean(loc.Path)
	var gen, seq uint64
	s.update(id, func(p *panel) {
		p.gen++
		p.seq++
		gen, seq = p.gen, p.seq
		p.loading++
	})
	l, err := s.eng.List(ctx, loc, engine.ListOptions{Trigger: engine.ListOpen})
	stale := false
	var revalidate bool
	s.update(id, func(p *panel) {
		p.loading--
		if p.gen != gen {
			stale = true
			return
		}
		if err != nil {
			return
		}
		if p.loc != loc {
			clear(p.selected)
			p.filter = ""
			p.usage = nil
			p.items = nil // the cursor starts at the top unless keep names an item
		}
		if p.loc != loc || seq > p.shown {
			p.show(l, seq)
			revalidate = l.Revalidating
		}
		p.loc = loc
		if record && (len(p.history) == 0 || p.history[p.histPos] != loc) {
			p.history = append(p.history[:p.histPos+1], loc)
			if len(p.history) > maxHistory {
				p.history = p.history[len(p.history)-maxHistory:]
			}
			p.histPos = len(p.history) - 1
		}
		p.rebuild(keep)
		s.watchDirsLocked()
	})
	if stale {
		return context.Canceled
	}
	if err != nil {
		return err
	}
	if err := s.marks.visit(loc); err != nil {
		s.log.Debug("saving recent locations", "err", err)
	}
	if revalidate {
		s.awaitRevalidation(id)
	}
	s.wg.Go(func() { s.fetchUsage(id, loc) })
	return nil
}

const maxHistory = 100

// show puts listing l, started as listing seq, on display.
func (p *panel) show(l engine.Listing, seq uint64) {
	p.entries, p.err, p.listed, p.shown = l.Entries, nil, l.Fetched, seq
	p.version, p.revalidating = l.Version, l.Revalidating
	if p.listed.IsZero() {
		p.listed = time.Now()
	}
}

// dropMissingSelection unselects names no longer listed.
func (p *panel) dropMissingSelection() {
	names := make(map[string]bool, len(p.entries))
	for _, e := range p.entries {
		names[e.Name] = true
	}
	for n := range p.selected {
		if !names[n] {
			delete(p.selected, n)
		}
	}
}

// applyDelta brings the listing to d.To, reporting false when the panel's version
// doesn't match d.From.
func (p *panel) applyDelta(d *engine.DirDelta) bool {
	if p.version == 0 || p.version != d.From {
		return false
	}
	if len(d.Upserts) > 0 || len(d.Removes) > 0 {
		at := make(map[string]int, len(p.entries))
		for i, e := range p.entries {
			at[e.Name] = i
		}
		entries := slices.Clone(p.entries)
		removed := make(map[string]bool, len(d.Removes))
		for _, n := range d.Removes {
			removed[n] = true
		}
		for _, e := range d.Upserts {
			if i, ok := at[e.Name]; ok {
				entries[i] = e
			} else {
				entries = append(entries, e)
			}
		}
		entries = slices.DeleteFunc(entries, func(e vfs.Entry) bool { return removed[e.Name] })
		p.entries = entries
		p.dropMissingSelection()
		p.rebuild("")
	}
	p.version, p.listed, p.revalidating = d.To, d.Fetched, false
	return true
}

// awaitRevalidation updates panel id when the engine's revalidation of its listing
// ends. Subscribers usually hear first through a delta; this covers a delta too large
// to send or one sent before the panel's watch was in place.
func (s *Session) awaitRevalidation(id int) {
	s.wg.Go(func() {
		if err := s.reload(s.ctx, id, engine.ListAwait, true); err != nil && s.ctx.Err() == nil {
			s.log.Debug("awaiting a revalidation", "panel", id, "err", err)
		}
	})
}

// Revalidate lists panel id's directory again if the engine's policy says it may be out
// of date, as when the panel gains focus. The cached listing stays on display meanwhile.
func (s *Session) Revalidate(ctx context.Context, id int) error {
	return s.reload(ctx, id, engine.ListFocus, true)
}

func (s *Session) fetchUsage(id int, loc vfs.Location) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	fsys, err := s.eng.FS(ctx, loc.Site)
	if err != nil {
		return
	}
	u, ok := vfs.As[vfs.Usager](fsys)
	if !ok {
		return
	}
	got, err := u.Usage(ctx, loc.Path)
	if err != nil {
		s.log.Debug("usage", "loc", loc, "err", err)
		return
	}
	s.update(id, func(p *panel) {
		if p.loc == loc {
			p.usage = &got
		}
	})
}

// Refresh lists panel id's directory again, keeping the cursor and selection.
func (s *Session) Refresh(ctx context.Context, id int) error {
	return s.reload(ctx, id, engine.ListExplicit, false)
}

// reload lists panel id's directory again for trigger, keeping the cursor and selection.
// In the background, the panel doesn't show as loading and its usage isn't fetched.
func (s *Session) reload(ctx context.Context, id int, trigger engine.ListTrigger, background bool) error {
	var loc vfs.Location
	var gen, seq, since uint64
	s.update(id, func(p *panel) {
		p.seq++
		loc, gen, seq, since = p.loc, p.gen, p.seq, p.version
		if !background {
			p.loading++
		}
	})
	l, err := s.eng.List(ctx, loc, engine.ListOptions{Trigger: trigger, Since: since})
	var revalidate bool
	s.update(id, func(p *panel) {
		if !background {
			p.loading--
		}
		// A listing older than the one on display, by start or by version, is dropped.
		if p.gen != gen || p.loc != loc || seq < p.shown || (l.Version != 0 && l.Version < p.version) {
			return
		}
		if err != nil {
			p.err = err
			return
		}
		if l.Unchanged {
			if p.version == l.Version {
				p.err, p.listed, p.revalidating, p.shown = nil, l.Fetched, l.Revalidating, seq
				revalidate = l.Revalidating
			}
			return
		}
		p.show(l, seq)
		revalidate = l.Revalidating
		p.dropMissingSelection()
		p.rebuild("")
	})
	if revalidate && trigger != engine.ListAwait {
		s.awaitRevalidation(id)
	}
	if err == nil && !background {
		s.wg.Go(func() { s.fetchUsage(id, loc) })
	}
	return err
}

// OpenResult says what opening the item at the cursor did.
type OpenResult struct {
	// View is a file to show, when the item is not a directory.
	View *vfs.Location
}

// Open enters the directory at panel id's cursor, or returns the file to view.
func (s *Session) Open(ctx context.Context, id int) (OpenResult, error) {
	st := s.Panel(id)
	it, ok := st.Current()
	if !ok {
		return OpenResult{}, nil
	}
	if it.Parent {
		return OpenResult{}, s.Parent(ctx, id)
	}
	loc := vfs.Location{Site: st.Location.Site, Path: it.Path}
	isDir := it.IsDir()
	if it.Type == vfs.TypeSymlink {
		fsys, err := s.eng.FS(ctx, loc.Site)
		if err != nil {
			return OpenResult{}, err
		}
		target, err := vfs.StatFollow(ctx, fsys, loc.Path)
		if err != nil {
			return OpenResult{}, err
		}
		isDir = target.IsDir()
	}
	if isDir {
		return OpenResult{}, s.Navigate(ctx, id, loc)
	}
	return OpenResult{View: &loc}, nil
}

// Parent shows the parent directory, with the cursor on the directory left.
func (s *Session) Parent(ctx context.Context, id int) error {
	loc := s.Panel(id).Location
	if loc.Path == "/" {
		return nil
	}
	return s.navigate(ctx, id, vfs.Location{Site: loc.Site, Path: vfs.Dir(loc.Path)}, vfs.Base(loc.Path), true)
}

// Back shows the previous location in panel id's history.
func (s *Session) Back(ctx context.Context, id int) error { return s.step(ctx, id, -1) }

// Forward undoes Back.
func (s *Session) Forward(ctx context.Context, id int) error { return s.step(ctx, id, 1) }

func (s *Session) step(ctx context.Context, id, delta int) error {
	s.mu.Lock()
	p := s.panel(id)
	pos := p.histPos + delta
	if pos < 0 || pos >= len(p.history) {
		s.mu.Unlock()
		return nil
	}
	loc := p.history[pos]
	s.mu.Unlock()
	if err := s.navigate(ctx, id, loc, "", false); err != nil {
		return err
	}
	s.update(id, func(p *panel) {
		if p.loc == loc && pos < len(p.history) && p.history[pos] == loc {
			p.histPos = pos
		}
	})
	return nil
}

// SetCursor moves panel id's cursor to row i, clamped to the rows.
func (s *Session) SetCursor(id, i int) {
	s.update(id, func(p *panel) {
		p.cursor = max(min(i, len(p.items)-1), 0)
	})
}

// MoveCursor moves panel id's cursor by delta rows.
func (s *Session) MoveCursor(id, delta int) {
	s.update(id, func(p *panel) {
		p.cursor = max(min(p.cursor+delta, len(p.items)-1), 0)
	})
}

// CursorTo moves panel id's cursor to the item named name, if it is shown.
func (s *Session) CursorTo(id int, name string) {
	s.update(id, func(p *panel) {
		for i, it := range p.items {
			if !it.Parent && it.Name == name {
				p.cursor = i
				return
			}
		}
	})
}

// ToggleSelect flips the selection of the item at panel id's cursor and moves the
// cursor down.
func (s *Session) ToggleSelect(id int) {
	s.update(id, func(p *panel) {
		it, ok := p.current()
		if !ok {
			return
		}
		if !it.Parent {
			p.setSelected(it.Name, !it.Selected)
		}
		p.cursor = min(p.cursor+1, len(p.items)-1)
	})
}

func (p *panel) setSelected(name string, on bool) {
	if on {
		p.selected[name] = true
	} else {
		delete(p.selected, name)
	}
	for i := range p.items {
		if !p.items[i].Parent && p.items[i].Name == name {
			p.items[i].Selected = on
		}
	}
}

// SelectPattern selects (or with on false unselects) the shown items whose names match
// the glob pattern, ignoring case. It returns how many matched.
func (s *Session) SelectPattern(id int, pattern string, on bool) (int, error) {
	pat := fold(pattern)
	if _, err := path.Match(pat, ""); err != nil {
		return 0, fmt.Errorf("pattern %q: %w", pattern, vfs.ErrInvalid)
	}
	var n int
	s.update(id, func(p *panel) {
		for _, it := range slices.Clone(p.items) {
			if it.Parent {
				continue
			}
			if ok, _ := path.Match(pat, fold(it.Name)); ok {
				p.setSelected(it.Name, on)
				n++
			}
		}
	})
	return n, nil
}

// InvertSelection selects the shown items that aren't selected and unselects the rest.
func (s *Session) InvertSelection(id int) {
	s.update(id, func(p *panel) {
		for _, it := range slices.Clone(p.items) {
			if !it.Parent {
				p.setSelected(it.Name, !it.Selected)
			}
		}
	})
}

// ClearSelection unselects everything in panel id.
func (s *Session) ClearSelection(id int) {
	s.update(id, func(p *panel) {
		clear(p.selected)
		for i := range p.items {
			p.items[i].Selected = false
		}
	})
}

// SetSort changes panel id's order.
func (s *Session) SetSort(id int, sort Sort) {
	s.update(id, func(p *panel) {
		p.sort = sort
		p.rebuild("")
	})
}

// SetFilter shows only items whose names contain filter, ignoring case, or match it as
// a glob when it has wildcards. "" shows everything.
func (s *Session) SetFilter(id int, filter string) {
	s.update(id, func(p *panel) {
		p.filter = filter
		p.rebuild("")
	})
}

// SetShowHidden shows or hides entries whose names start with ".".
func (s *Session) SetShowHidden(id int, show bool) {
	s.update(id, func(p *panel) {
		p.showHidden = show
		p.rebuild("")
	})
}

// Targets returns the entries an operation on panel id applies to: the selected items,
// or the one at the cursor when nothing is selected. The ".." row is never a target.
func (s *Session) Targets(id int) []vfs.Entry {
	st := s.Panel(id)
	var out []vfs.Entry
	for _, it := range st.Items {
		if it.Selected {
			out = append(out, it.Entry)
		}
	}
	if len(out) == 0 {
		if it, ok := st.Current(); ok && !it.Parent {
			out = append(out, it.Entry)
		}
	}
	return out
}
