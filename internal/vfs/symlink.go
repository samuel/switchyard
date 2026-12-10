package vfs

import "context"

// MaxSymlinks bounds symlink resolution, matching Linux's MAXSYMLINKS.
const MaxSymlinks = 40

// ResolveLinks follows symlinks starting at p and returns the final path and its entry.
// Relative targets resolve against the link's directory. More than MaxSymlinks hops fail
// with ErrLinkLoop; a dangling link fails with ErrNotExist.
func ResolveLinks(ctx context.Context, fsys FS, p string) (string, Entry, error) {
	cur := p
	for range MaxSymlinks + 1 {
		e, err := fsys.Stat(ctx, cur)
		if err != nil {
			return "", Entry{}, err
		}
		if e.Type != TypeSymlink {
			return cur, e, nil
		}
		target := e.Target
		if target == "" {
			rl, ok := As[Readlinker](fsys)
			if !ok {
				return "", Entry{}, PathError("readlink", cur, ErrNotSupported)
			}
			if target, err = rl.Readlink(ctx, cur); err != nil {
				return "", Entry{}, err
			}
		}
		if target != "" && target[0] == '/' {
			cur = Clean(target)
		} else {
			cur = Join(Dir(cur), target)
		}
	}
	return "", Entry{}, PathError("stat", p, ErrLinkLoop)
}

// StatFollow is Stat that follows symlinks. The result describes the final target but keeps
// p's Name and Path, like os.Stat.
func StatFollow(ctx context.Context, fsys FS, p string) (Entry, error) {
	_, e, err := ResolveLinks(ctx, fsys, p)
	if err != nil {
		return Entry{}, err
	}
	e.Name, e.Path = Base(p), p
	return e, nil
}

// LoopDetector tracks directories visited by a walk that follows symlinks. The zero value
// is ready to use.
type LoopDetector struct {
	seen map[string]struct{}
}

// Visit records directory e, found at resolvedPath after following links, and reports
// whether it is new. Directories are keyed by Entry.ID when the backend sets it, otherwise
// by resolved path.
func (d *LoopDetector) Visit(e Entry, resolvedPath string) bool {
	key := "path:" + resolvedPath
	if e.ID != "" {
		key = "id:" + e.ID
	}
	if _, ok := d.seen[key]; ok {
		return false
	}
	if d.seen == nil {
		d.seen = make(map[string]struct{})
	}
	d.seen[key] = struct{}{}
	return true
}
