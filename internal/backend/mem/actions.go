package mem

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/vfs"
)

var _ action.Actioner = (*FS)(nil)

// Action IDs.
const (
	ActionFill         = "mem.fill"
	ActionTouch        = "mem.touch"
	ActionRestoreTrash = "mem.restore_trash"
)

const fillChunk = 64 << 10

var actionSpecs = []action.Spec{
	{
		ID:          ActionFill,
		Label:       "Create test file",
		Description: "Create a file of the given size in the current directory.",
		Scope:       action.ScopeDirectory,
		Params: []vfs.ParamSpec{
			{Key: "name", Label: "Name", Kind: vfs.ParamString, Required: true},
			{Key: "size", Label: "Size in bytes", Kind: vfs.ParamInt, Default: "1024"},
			{Key: "pattern", Label: "Contents", Kind: vfs.ParamEnum, Choices: []string{"zero", "seq"}, Default: "zero"},
		},
	},
	{
		ID:          ActionTouch,
		Label:       "Touch",
		Description: "Set the modification time of the selected files to now.",
		Scope:       action.ScopeEntries,
		MinEntries:  1,
	},
	{
		ID:          ActionRestoreTrash,
		Label:       "Restore trash",
		Description: "Put every trashed item back where it was, unless that path is taken.",
		Scope:       action.ScopeBackend,
	},
}

// Actions implements action.Actioner.
func (f *FS) Actions() []action.Spec {
	return actionSpecs
}

// Applies implements action.Actioner. mem.touch applies only to files.
func (f *FS) Applies(id string, sel []vfs.Entry) bool {
	if id != ActionTouch {
		return true
	}
	for _, e := range sel {
		if e.Type != vfs.TypeFile {
			return false
		}
	}
	return true
}

// RunAction implements action.Actioner.
func (f *FS) RunAction(ctx context.Context, req action.Request, progress action.ProgressFunc) (action.Result, error) {
	if err := f.begin(ctx, "action", req.Dir); err != nil {
		return action.Result{}, err
	}
	spec, ok := action.Find(f, req.ID)
	if !ok {
		return action.Result{}, fmt.Errorf("action %s: %w", req.ID, vfs.ErrNotSupported)
	}
	req, err := spec.Resolve(req)
	if err != nil {
		return action.Result{}, err
	}
	switch req.ID {
	case ActionFill:
		return f.fill(ctx, req, progress)
	case ActionTouch:
		return f.touch(ctx, req)
	default:
		return f.restoreTrash(), nil
	}
}

func (f *FS) fill(ctx context.Context, req action.Request, progress action.ProgressFunc) (action.Result, error) {
	name := req.Params["name"]
	if err := vfs.CheckName(name); err != nil {
		return action.Result{}, err
	}
	size, err := strconv.ParseInt(req.Params["size"], 10, 64)
	if err != nil || size < 0 {
		return action.Result{}, fmt.Errorf("action %s: invalid size %q", req.ID, req.Params["size"])
	}
	p := vfs.Join(req.Dir, name)
	w, err := f.Create(ctx, p, vfs.CreateOptions{Exclusive: true, Size: size})
	if err != nil {
		return action.Result{}, err
	}
	chunk := make([]byte, fillChunk)
	for done := int64(0); done < size; {
		n := min(int64(len(chunk)), size-done)
		if req.Params["pattern"] == "seq" {
			for i := range n {
				chunk[i] = byte(done + i)
			}
		}
		if _, err := w.Write(chunk[:n]); err != nil {
			w.Abort() //nolint:errcheck // the write error is the one worth reporting
			return action.Result{}, err
		}
		done += n
		progress.Report(action.Progress{Message: "Writing " + name, Done: done, Total: size})
	}
	if err := w.Close(); err != nil {
		return action.Result{}, err
	}
	return action.Result{Message: fmt.Sprintf("Created %s (%d bytes)", name, size), Refresh: []string{req.Dir}}, nil
}

func (f *FS) touch(ctx context.Context, req action.Request) (action.Result, error) {
	now := time.Now()
	refresh := make(map[string]bool)
	for _, p := range req.Paths {
		if err := f.Chtimes(ctx, p, now); err != nil {
			return action.Result{}, err
		}
		refresh[vfs.Dir(p)] = true
	}
	res := action.Result{Message: fmt.Sprintf("Touched %d files", len(req.Paths))}
	for dir := range refresh {
		res.Refresh = append(res.Refresh, dir)
	}
	return res, nil
}

func (f *FS) restoreTrash() action.Result {
	s := f.store
	s.mu.Lock()
	defer s.mu.Unlock()
	var kept []trashItem
	var restored []string
	for _, t := range s.trash {
		parent, name, err := s.lookupParent(t.path)
		if err != nil {
			kept = append(kept, t)
			continue
		}
		if _, taken := parent.kids[name]; taken {
			kept = append(kept, t)
			continue
		}
		parent.kids[name] = t.node
		restored = append(restored, vfs.Dir(t.path))
	}
	s.trash = kept
	msg := fmt.Sprintf("Restored %d items", len(restored))
	if len(kept) > 0 {
		msg += fmt.Sprintf("; %d could not be restored", len(kept))
	}
	return action.Result{Message: msg, Refresh: restored}
}
