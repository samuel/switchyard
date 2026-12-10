package core

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
)

// TransferOptions configures Copy and Move.
type TransferOptions struct {
	Conflict transfer.ConflictPolicy
	Symlinks transfer.SymlinkMode
}

// Copy queues a job copying panel id's targets into dest.
func (s *Session) Copy(ctx context.Context, id int, dest vfs.Location, opts TransferOptions) (engine.JobID, error) {
	return s.transfer(ctx, transfer.KindCopy, id, dest, opts)
}

// Move queues a job moving panel id's targets into dest.
func (s *Session) Move(ctx context.Context, id int, dest vfs.Location, opts TransferOptions) (engine.JobID, error) {
	return s.transfer(ctx, transfer.KindMove, id, dest, opts)
}

func (s *Session) transfer(ctx context.Context, kind transfer.JobKind, id int, dest vfs.Location, opts TransferOptions) (engine.JobID, error) {
	srcs, err := s.sources(id)
	if err != nil {
		return "", err
	}
	dest.Path = vfs.Clean(dest.Path)
	return s.eng.Submit(ctx, engine.JobSpec{Kind: kind, Sources: srcs, Dest: dest, Conflict: opts.Conflict, Symlinks: opts.Symlinks})
}

// sources returns panel id's targets as locations.
func (s *Session) sources(id int) ([]vfs.Location, error) {
	site := s.Panel(id).Location.Site
	var srcs []vfs.Location
	for _, e := range s.Targets(id) {
		srcs = append(srcs, vfs.Location{Site: site, Path: e.Path})
	}
	if len(srcs) == 0 {
		return nil, errors.New("nothing to operate on")
	}
	return srcs, nil
}

// DeleteInfo says how a delete in a panel would happen, for the confirmation wording.
type DeleteInfo struct {
	// Trash means entries go to a recoverable trash.
	Trash bool
	// Label names the operation: the backend's trash label, or "Delete permanently".
	Label string
	// Fallback is what happens where the trash turns out to be unavailable.
	Fallback transfer.TrashFallback
}

// DeleteInfo reports how Delete on panel id would delete, with permanent asking for a
// permanent delete.
func (s *Session) DeleteInfo(ctx context.Context, id int, permanent bool) DeleteInfo {
	info := DeleteInfo{Label: "Delete permanently", Fallback: s.opts.TrashFallback}
	if permanent || s.opts.DeletePermanent {
		return info
	}
	loc := s.Panel(id).Location
	fsys, err := s.eng.FS(ctx, loc.Site)
	if err != nil {
		return info
	}
	t, ok := vfs.As[vfs.Trasher](fsys)
	if !ok {
		return info
	}
	p := loc.Path
	if targets := s.Targets(id); len(targets) > 0 {
		p = targets[0].Path
	}
	if can, err := t.CanTrash(ctx, p); err == nil && !can {
		return info
	}
	info.Trash = true
	info.Label = t.TrashInfo().Label
	if info.Label == "" {
		info.Label = "Move to Trash"
	}
	return info
}

// Delete queues a job deleting panel id's targets: to the trash unless permanent or
// the session deletes permanently by default.
func (s *Session) Delete(ctx context.Context, id int, permanent bool) (engine.JobID, error) {
	srcs, err := s.sources(id)
	if err != nil {
		return "", err
	}
	mode := transfer.DeleteTrash
	if permanent || s.opts.DeletePermanent {
		mode = transfer.DeletePermanent
	}
	spec := engine.JobSpec{Kind: transfer.KindDelete, Sources: srcs, DeleteMode: mode, TrashFallback: s.opts.TrashFallback}
	jobID, err := s.eng.Submit(ctx, spec)
	if err == nil {
		s.ClearSelection(id)
	}
	return jobID, err
}

// checkName rejects names that aren't a single path element.
func checkName(name string) error {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return fmt.Errorf("invalid name %q: %w", name, vfs.ErrInvalid)
	}
	return nil
}

// Mkdir creates directory name in panel id's directory and puts the cursor on it.
func (s *Session) Mkdir(ctx context.Context, id int, name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	loc := s.Panel(id).Location
	fsys, err := s.eng.FS(ctx, loc.Site)
	if err != nil {
		return err
	}
	if err := fsys.Mkdir(ctx, vfs.Join(loc.Path, name)); err != nil {
		return err
	}
	return s.refreshTo(ctx, id, name)
}

// refreshTo refreshes panel id and puts the cursor on name.
func (s *Session) refreshTo(ctx context.Context, id int, name string) error {
	if err := s.Refresh(ctx, id); err != nil {
		return err
	}
	s.CursorTo(id, name)
	return nil
}

// Rename renames the item at panel id's cursor to name, in the same directory.
func (s *Session) Rename(ctx context.Context, id int, name string) error {
	if err := checkName(name); err != nil {
		return err
	}
	st := s.Panel(id)
	it, ok := st.Current()
	if !ok || it.Parent {
		return errors.New("nothing to rename")
	}
	if it.Name == name {
		return nil
	}
	fsys, err := s.eng.FS(ctx, st.Location.Site)
	if err != nil {
		return err
	}
	r, ok := vfs.As[vfs.Renamer](fsys)
	if !ok {
		return vfs.PathError("rename", it.Path, vfs.ErrNotSupported)
	}
	if err := r.Rename(ctx, it.Path, vfs.Join(st.Location.Path, name), vfs.RenameOptions{}); err != nil {
		return err
	}
	return s.refreshTo(ctx, id, name)
}

// SyncOptions configures Sync.
type SyncOptions struct {
	Mirror    bool
	Permanent bool // mirror deletions skip the trash
	Compare   transfer.CompareMode
	DryRun    bool
}

// Sync queues a job making dst match panel id's directory. A dry run lists what would
// change in its JobState.Plan.
func (s *Session) Sync(ctx context.Context, id int, dst vfs.Location, opts SyncOptions) (engine.JobID, error) {
	src := s.Panel(id).Location
	mode := transfer.DeleteTrash
	if opts.Permanent || s.opts.DeletePermanent {
		mode = transfer.DeletePermanent
	}
	return s.eng.Submit(ctx, engine.JobSpec{
		Kind: transfer.KindSync, Sources: []vfs.Location{src}, Dest: dst, Conflict: transfer.ConflictOverwrite,
		DeleteMode: mode, TrashFallback: s.opts.TrashFallback,
		Sync: &transfer.SyncOptions{Compare: opts.Compare, Mirror: opts.Mirror, DryRun: opts.DryRun},
	})
}

// Actions returns the backend actions that apply in panel id: those for its targets and
// those for its directory and backend.
func (s *Session) Actions(ctx context.Context, id int) ([]action.Spec, error) {
	loc := s.Panel(id).Location
	fsys, err := s.eng.FS(ctx, loc.Site)
	if err != nil {
		return nil, err
	}
	act, ok := vfs.As[action.Actioner](fsys)
	if !ok {
		return nil, nil
	}
	targets := s.Targets(id)
	var out []action.Spec
	for _, spec := range act.Actions() {
		if spec.Scope == action.ScopeEntries {
			n := len(targets)
			if n == 0 || n < spec.MinEntries || (spec.MaxEntries > 0 && n > spec.MaxEntries) || !act.Applies(spec.ID, targets) {
				continue
			}
		}
		out = append(out, spec)
	}
	return out, nil
}

// ActionRequest holds the values the user gave for an action's parameters.
type ActionRequest struct {
	ID      string
	Params  map[string]string
	Secrets map[string]secret.Value
	// DownloadDir is where a download the action produces goes; the zero value means the
	// first other panel's directory when it is local.
	DownloadDir vfs.Location
	Conflict    transfer.ConflictPolicy
}

// ActionResult is what running an action did.
type ActionResult struct {
	Message string
	// Download is the job fetching the file the action produced, if it produced one.
	Download engine.JobID
}

// RunAction runs a backend action on panel id's targets (or its directory), reporting
// progress, then follows its result: refreshes listings, navigates to Open, and queues a
// Download.
func (s *Session) RunAction(ctx context.Context, id int, req ActionRequest, progress action.ProgressFunc) (ActionResult, error) {
	st := s.Panel(id)
	fsys, err := s.eng.FS(ctx, st.Location.Site)
	if err != nil {
		return ActionResult{}, err
	}
	act, ok := vfs.As[action.Actioner](fsys)
	if !ok {
		return ActionResult{}, vfs.PathError("action", st.Location.Path, vfs.ErrNotSupported)
	}
	spec, ok := action.Find(act, req.ID)
	if !ok {
		return ActionResult{}, fmt.Errorf("no action %q: %w", req.ID, vfs.ErrNotExist)
	}
	areq := action.Request{ID: spec.ID, Dir: st.Location.Path, Params: req.Params, Secrets: req.Secrets}
	if spec.Scope == action.ScopeEntries {
		for _, e := range s.Targets(id) {
			areq.Paths = append(areq.Paths, e.Path)
		}
	}
	areq, err = spec.Resolve(areq)
	if err != nil {
		return ActionResult{}, err
	}
	if progress == nil {
		progress = func(action.Progress) {}
	}
	res, err := act.RunAction(ctx, areq, progress)
	if err != nil {
		return ActionResult{}, err
	}
	out := ActionResult{Message: res.Message}
	if len(res.Refresh) > 0 {
		for _, p := range s.panels {
			if s.Panel(p.id).Location.Site == st.Location.Site {
				if err := s.Refresh(ctx, p.id); err != nil {
					s.log.Debug("refresh after action", "err", err)
				}
			}
		}
	}
	if res.Open != nil {
		if err := s.Navigate(ctx, id, *res.Open); err != nil {
			return out, err
		}
	}
	if res.Download != nil {
		dir := req.DownloadDir
		if dir.Site == "" {
			for i := range s.panels {
				if l := s.Panel(i).Location; i != id && l.Site == vfs.LocalSite {
					dir = l
					break
				}
			}
		}
		if dir.Site != vfs.LocalSite {
			return out, errors.New("the action produced a download, but no local directory to put it in")
		}
		jobID, err := s.eng.Submit(ctx, engine.JobSpec{Kind: transfer.KindDownload, Dest: dir, Download: res.Download,
			DownloadSite: st.Location.Site, Conflict: req.Conflict})
		if err != nil {
			return out, err
		}
		out.Download = jobID
	}
	return out, nil
}
