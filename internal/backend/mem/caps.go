package mem

import (
	"context"
	"errors"
	"io/fs"
	"time"

	"samuelks.com/switchyard/internal/vfs"
)

var (
	_ vfs.FS          = (*FS)(nil)
	_ vfs.Renamer     = (*FS)(nil)
	_ vfs.Copier      = (*FS)(nil)
	_ vfs.RemoveAller = (*FS)(nil)
	_ vfs.Trasher     = (*FS)(nil)
	_ vfs.Chmoder     = (*FS)(nil)
	_ vfs.Chowner     = (*FS)(nil)
	_ vfs.Chtimeser   = (*FS)(nil)
	_ vfs.Symlinker   = (*FS)(nil)
	_ vfs.Readlinker  = (*FS)(nil)
	_ vfs.Usager      = (*FS)(nil)
	_ vfs.Hasher      = (*FS)(nil)
)

// rename does the work of its exported counterpart.Renamer.
func (f *FS) rename(ctx context.Context, from, to string, opts vfs.RenameOptions) error {
	if err := f.begin(ctx, "rename", from, to); err != nil {
		return err
	}
	s := f.store
	s.mu.Lock()
	defer s.mu.Unlock()
	if from == to {
		_, err := s.lookup(from)
		return pathErr("rename", from, err)
	}
	if vfs.IsWithin(to, from) {
		return vfs.PathError("rename", from, vfs.ErrInvalid)
	}
	srcParent, srcName, err := s.lookupParent(from)
	if err != nil {
		return vfs.PathError("rename", from, err)
	}
	n, ok := srcParent.kids[srcName]
	if !ok {
		return vfs.PathError("rename", from, vfs.ErrNotExist)
	}
	dstParent, dstName, err := s.lookupParent(to)
	if err != nil {
		return vfs.PathError("rename", to, err)
	}
	if existing, ok := dstParent.kids[dstName]; ok && (!opts.Overwrite || existing.typ == vfs.TypeDir) {
		return vfs.PathError("rename", to, vfs.ErrExist)
	}
	delete(srcParent.kids, srcName)
	dstParent.kids[dstName] = n
	return nil
}

// CanCopyFrom implements vfs.Copier: any instance on the same store.
func (f *FS) CanCopyFrom(src vfs.FS) bool {
	m, ok := src.(*FS)
	return ok && m.store == f.store
}

// copyFrom implements vfs.Copier. The copy shares the source's immutable data.
func (f *FS) copyFrom(ctx context.Context, src vfs.FS, srcPath, dstPath string) error {
	if !f.CanCopyFrom(src) {
		return vfs.PathError("copy", srcPath, vfs.ErrNotSupported)
	}
	if err := f.begin(ctx, "copy", srcPath, dstPath); err != nil {
		return err
	}
	resolved, _, err := vfs.ResolveLinks(ctx, f, srcPath)
	if err != nil {
		return err
	}
	s := f.store
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.lookup(resolved)
	if err != nil {
		return vfs.PathError("copy", srcPath, err)
	}
	if n.typ != vfs.TypeFile {
		return vfs.PathError("copy", srcPath, vfs.ErrIsDir)
	}
	parent, name, err := s.lookupParent(dstPath)
	if err != nil {
		return vfs.PathError("copy", dstPath, err)
	}
	dst := parent.kids[name]
	if dst != nil && dst.typ == vfs.TypeDir {
		return vfs.PathError("copy", dstPath, vfs.ErrIsDir)
	}
	if dst == nil || dst.typ != vfs.TypeFile {
		dst = s.newNode(vfs.TypeFile, n.mode)
		parent.kids[name] = dst
	}
	dst.data, dst.mode, dst.modTime = n.data, n.mode, n.modTime
	return nil
}

// removeAll implements vfs.RemoveAller.
func (f *FS) removeAll(ctx context.Context, p string) error {
	if err := f.begin(ctx, "removeall", p); err != nil {
		return err
	}
	if p == "/" {
		return vfs.PathError("removeall", p, vfs.ErrInvalid)
	}
	s := f.store
	s.mu.Lock()
	defer s.mu.Unlock()
	parent, name, err := s.lookupParent(p)
	if errors.Is(err, vfs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return vfs.PathError("removeall", p, err)
	}
	delete(parent.kids, name)
	return nil
}

// CanTrash implements vfs.Trasher.
func (f *FS) CanTrash(ctx context.Context, p string) (bool, error) {
	if err := f.begin(ctx, "cantrash", p); err != nil {
		return false, err
	}
	s := f.store
	s.mu.RLock()
	defer s.mu.RUnlock()
	if _, err := s.lookup(p); err != nil {
		return false, vfs.PathError("cantrash", p, err)
	}
	return p != "/", nil
}

// trash does the work of Trash. Items can be restored with the mem.restore_trash action.
func (f *FS) trash(ctx context.Context, p string) error {
	if err := f.begin(ctx, "trash", p); err != nil {
		return err
	}
	s := f.store
	s.mu.Lock()
	defer s.mu.Unlock()
	parent, name, err := s.lookupParent(p)
	if err != nil {
		return vfs.PathError("trash", p, err)
	}
	n, ok := parent.kids[name]
	if !ok {
		return vfs.PathError("trash", p, vfs.ErrNotExist)
	}
	delete(parent.kids, name)
	s.trash = append(s.trash, trashItem{path: p, node: n})
	return nil
}

// TrashInfo implements vfs.Trasher.
func (f *FS) TrashInfo() vfs.TrashInfo {
	return vfs.TrashInfo{Label: "Move to Trash", Restorable: true}
}

// update runs fn on the node at p under the store's write lock.
func (f *FS) update(ctx context.Context, op, p string, fn func(n *node) error) error {
	if err := f.begin(ctx, op, p); err != nil {
		return err
	}
	return f.updateLocked(op, p, fn)
}

// updateTarget is update after following symlinks at p.
func (f *FS) updateTarget(ctx context.Context, op, p string, fn func(n *node) error) error {
	if err := f.begin(ctx, op, p); err != nil {
		return err
	}
	resolved, _, err := vfs.ResolveLinks(ctx, f, p)
	if err != nil {
		return err
	}
	return f.updateLocked(op, resolved, fn)
}

func (f *FS) updateLocked(op, p string, fn func(n *node) error) error {
	s := f.store
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.lookup(p)
	if err != nil {
		return vfs.PathError(op, p, err)
	}
	return pathErr(op, p, fn(n))
}

// chmod does the work of its exported counterpart.Chmoder.
func (f *FS) chmod(ctx context.Context, p string, mode fs.FileMode) error {
	return f.updateTarget(ctx, "chmod", p, func(n *node) error {
		n.mode = mode.Perm()
		return nil
	})
}

// chown does the work of its exported counterpart.Chowner.
func (f *FS) chown(ctx context.Context, p, owner, group string) error {
	return f.updateTarget(ctx, "chown", p, func(n *node) error {
		if owner != "" {
			n.owner = owner
		}
		if group != "" {
			n.group = group
		}
		return nil
	})
}

// chtimes does the work of its exported counterpart.Chtimeser.
func (f *FS) chtimes(ctx context.Context, p string, mtime time.Time) error {
	return f.updateTarget(ctx, "chtimes", p, func(n *node) error {
		n.modTime = mtime
		return nil
	})
}

// symlink does the work of its exported counterpart.Symlinker.
func (f *FS) symlink(ctx context.Context, target, link string) error {
	if err := f.begin(ctx, "symlink", link); err != nil {
		return err
	}
	if target == "" {
		return vfs.PathError("symlink", link, vfs.ErrInvalid)
	}
	s := f.store
	s.mu.Lock()
	defer s.mu.Unlock()
	parent, name, err := s.lookupParent(link)
	if err != nil {
		return vfs.PathError("symlink", link, err)
	}
	if _, ok := parent.kids[name]; ok {
		return vfs.PathError("symlink", link, vfs.ErrExist)
	}
	n := s.newNode(vfs.TypeSymlink, 0o777)
	n.target = target
	parent.kids[name] = n
	return nil
}

// Readlink implements vfs.Readlinker.
func (f *FS) Readlink(ctx context.Context, p string) (string, error) {
	var target string
	err := f.update(ctx, "readlink", p, func(n *node) error {
		if n.typ != vfs.TypeSymlink {
			return vfs.ErrInvalid
		}
		target = n.target
		return nil
	})
	return target, err
}

// Usage implements vfs.Usager; see Store.SetCapacity.
func (f *FS) Usage(ctx context.Context, p string) (vfs.Usage, error) {
	u := vfs.Usage{Total: -1, Free: -1, Avail: -1}
	err := f.update(ctx, "usage", p, func(*node) error {
		if s := f.store; s.limit > 0 {
			free := max(s.limit-s.usedLocked(), 0)
			u = vfs.Usage{Total: s.limit, Free: free, Avail: free}
		}
		return nil
	})
	return u, err
}

// HashAlgos implements vfs.Hasher.
func (f *FS) HashAlgos() []vfs.HashAlgo {
	return vfs.HashPreference
}

// HashCost implements vfs.Hasher. The data never leaves the store, like a server-side hash.
func (f *FS) HashCost() vfs.HashCost {
	return vfs.CostRemote
}

// Hash implements vfs.Hasher.
func (f *FS) Hash(ctx context.Context, p string, algo vfs.HashAlgo) ([]byte, error) {
	if err := f.begin(ctx, "hash", p); err != nil {
		return nil, err
	}
	h, err := vfs.NewHash(algo)
	if err != nil {
		return nil, vfs.PathError("hash", p, err)
	}
	resolved, _, err := vfs.ResolveLinks(ctx, f, p)
	if err != nil {
		return nil, err
	}
	data, err := f.fileData(resolved)
	if err != nil {
		return nil, vfs.PathError("hash", p, err)
	}
	h.Write(data)
	return h.Sum(nil), nil
}

func pathErr(op, p string, err error) error {
	if err == nil {
		return nil
	}
	return vfs.PathError(op, p, err)
}
