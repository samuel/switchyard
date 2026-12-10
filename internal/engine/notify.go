package engine

import (
	"context"
	"errors"
	"io/fs"
	"iter"
	"time"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/vfs"
)

// notifyFS wraps a pooled backend instance and reports, after each change that
// succeeds, which directory listings changed. It has every capability method and says
// through Supports which ones the backend has.
type notifyFS struct {
	vfs.FS
	site   string
	notify func(vfs.Location)
	lost   func(site string)
}

var (
	_ vfs.Selective          = (*notifyFS)(nil)
	_ vfs.Renamer            = (*notifyFS)(nil)
	_ vfs.Copier             = (*notifyFS)(nil)
	_ vfs.RemoveAller        = (*notifyFS)(nil)
	_ vfs.Trasher            = (*notifyFS)(nil)
	_ vfs.Chmoder            = (*notifyFS)(nil)
	_ vfs.Chowner            = (*notifyFS)(nil)
	_ vfs.Chtimeser          = (*notifyFS)(nil)
	_ vfs.Symlinker          = (*notifyFS)(nil)
	_ vfs.Readlinker         = (*notifyFS)(nil)
	_ vfs.Hasher             = (*notifyFS)(nil)
	_ vfs.Usager             = (*notifyFS)(nil)
	_ vfs.Watcher            = (*notifyFS)(nil)
	_ action.Actioner        = (*notifyFS)(nil)
	_ action.DownloadRenewer = (*notifyFS)(nil)
)

// unwrap returns the backend behind a pooled instance.
func unwrap(fsys vfs.FS) vfs.FS {
	if n, ok := fsys.(*notifyFS); ok {
		return n.FS
	}
	return fsys
}

// changedIn reports the directories holding paths, if err is nil, and returns err. A
// connection failure is reported too: the backend may reconnect to changed state.
func (n *notifyFS) changedIn(err error, paths ...string) error {
	if err == nil && n.notify != nil {
		for _, p := range paths {
			n.notify(vfs.Location{Site: n.site, Path: vfs.Dir(p)})
		}
	}
	if errors.Is(err, vfs.ErrConnection) && n.lost != nil {
		n.lost(n.site)
	}
	return err
}

func (n *notifyFS) Supports(name string) bool { return action.Supports(n.FS, name) }

func (n *notifyFS) Create(ctx context.Context, p string, opts vfs.CreateOptions) (vfs.Writer, error) {
	w, err := n.FS.Create(ctx, p, opts)
	if err != nil {
		return nil, err
	}
	return &notifyWriter{Writer: w, n: n, p: p}, nil
}

type notifyWriter struct {
	vfs.Writer
	n *notifyFS
	p string
}

func (w *notifyWriter) Close() error { return w.n.changedIn(w.Writer.Close(), w.p) }

func (n *notifyFS) Mkdir(ctx context.Context, p string) error {
	return n.changedIn(n.FS.Mkdir(ctx, p), p)
}

func (n *notifyFS) Remove(ctx context.Context, p string) error {
	return n.changedIn(n.FS.Remove(ctx, p), p)
}

func (n *notifyFS) Rename(ctx context.Context, from, to string, opts vfs.RenameOptions) error {
	r, ok := vfs.As[vfs.Renamer](n.FS)
	if !ok {
		return vfs.PathError("rename", from, vfs.ErrNotSupported)
	}
	return n.changedIn(r.Rename(ctx, from, to, opts), from, to)
}

func (n *notifyFS) CanCopyFrom(src vfs.FS) bool {
	c, ok := vfs.As[vfs.Copier](n.FS)
	return ok && c.CanCopyFrom(unwrap(src))
}

func (n *notifyFS) CopyFrom(ctx context.Context, src vfs.FS, srcPath, dstPath string) error {
	c, ok := vfs.As[vfs.Copier](n.FS)
	if !ok {
		return vfs.PathError("copy", dstPath, vfs.ErrNotSupported)
	}
	return n.changedIn(c.CopyFrom(ctx, unwrap(src), srcPath, dstPath), dstPath)
}

func (n *notifyFS) RemoveAll(ctx context.Context, p string) error {
	return n.changedIn(vfs.RemoveAll(ctx, n.FS, p), p)
}

func (n *notifyFS) CanTrash(ctx context.Context, p string) (bool, error) {
	t, ok := vfs.As[vfs.Trasher](n.FS)
	if !ok {
		return false, nil
	}
	return t.CanTrash(ctx, p)
}

func (n *notifyFS) Trash(ctx context.Context, p string) error {
	t, ok := vfs.As[vfs.Trasher](n.FS)
	if !ok {
		return vfs.PathError("trash", p, vfs.ErrNotSupported)
	}
	return n.changedIn(t.Trash(ctx, p), p)
}

func (n *notifyFS) TrashInfo() vfs.TrashInfo {
	if t, ok := vfs.As[vfs.Trasher](n.FS); ok {
		return t.TrashInfo()
	}
	return vfs.TrashInfo{}
}

func (n *notifyFS) Chmod(ctx context.Context, p string, mode fs.FileMode) error {
	c, ok := vfs.As[vfs.Chmoder](n.FS)
	if !ok {
		return vfs.PathError("chmod", p, vfs.ErrNotSupported)
	}
	return n.changedIn(c.Chmod(ctx, p, mode), p)
}

func (n *notifyFS) Chown(ctx context.Context, p, owner, group string) error {
	c, ok := vfs.As[vfs.Chowner](n.FS)
	if !ok {
		return vfs.PathError("chown", p, vfs.ErrNotSupported)
	}
	return n.changedIn(c.Chown(ctx, p, owner, group), p)
}

func (n *notifyFS) Chtimes(ctx context.Context, p string, mtime time.Time) error {
	c, ok := vfs.As[vfs.Chtimeser](n.FS)
	if !ok {
		return vfs.PathError("chtimes", p, vfs.ErrNotSupported)
	}
	return n.changedIn(c.Chtimes(ctx, p, mtime), p)
}

func (n *notifyFS) Symlink(ctx context.Context, target, link string) error {
	s, ok := vfs.As[vfs.Symlinker](n.FS)
	if !ok {
		return vfs.PathError("symlink", link, vfs.ErrNotSupported)
	}
	return n.changedIn(s.Symlink(ctx, target, link), link)
}

func (n *notifyFS) Readlink(ctx context.Context, p string) (string, error) {
	r, ok := vfs.As[vfs.Readlinker](n.FS)
	if !ok {
		return "", vfs.PathError("readlink", p, vfs.ErrNotSupported)
	}
	return r.Readlink(ctx, p)
}

func (n *notifyFS) Usage(ctx context.Context, p string) (vfs.Usage, error) {
	u, ok := vfs.As[vfs.Usager](n.FS)
	if !ok {
		return vfs.Usage{}, vfs.PathError("usage", p, vfs.ErrNotSupported)
	}
	return u.Usage(ctx, p)
}

func (n *notifyFS) HashAlgos() []vfs.HashAlgo {
	if h, ok := vfs.As[vfs.Hasher](n.FS); ok {
		return h.HashAlgos()
	}
	return nil
}

func (n *notifyFS) HashCost() vfs.HashCost {
	if h, ok := vfs.As[vfs.Hasher](n.FS); ok {
		return h.HashCost()
	}
	return vfs.CostRead
}

func (n *notifyFS) Hash(ctx context.Context, p string, algo vfs.HashAlgo) ([]byte, error) {
	return vfs.Hash(ctx, n.FS, p, algo)
}

func (n *notifyFS) Watch(ctx context.Context, p string) iter.Seq2[string, error] {
	w, ok := vfs.As[vfs.Watcher](n.FS)
	if !ok {
		return func(yield func(string, error) bool) { yield("", vfs.PathError("watch", p, vfs.ErrNotSupported)) }
	}
	return w.Watch(ctx, p)
}

func (n *notifyFS) Actions() []action.Spec {
	if a, ok := vfs.As[action.Actioner](n.FS); ok {
		return a.Actions()
	}
	return nil
}

func (n *notifyFS) Applies(id string, sel []vfs.Entry) bool {
	a, ok := vfs.As[action.Actioner](n.FS)
	return ok && a.Applies(id, sel)
}

func (n *notifyFS) RunAction(ctx context.Context, req action.Request, progress action.ProgressFunc) (action.Result, error) {
	a, ok := vfs.As[action.Actioner](n.FS)
	if !ok {
		return action.Result{}, vfs.PathError("action", req.Dir, vfs.ErrNotSupported)
	}
	res, err := a.RunAction(ctx, req, progress)
	if err == nil && n.notify != nil {
		for _, p := range res.Refresh {
			n.notify(vfs.Location{Site: n.site, Path: p})
		}
	}
	return res, err
}

func (n *notifyFS) RenewDownload(ctx context.Context, token string) (action.DownloadSource, error) {
	r, ok := vfs.As[action.DownloadRenewer](n.FS)
	if !ok {
		return action.DownloadSource{}, vfs.ErrNotSupported
	}
	return r.RenewDownload(ctx, token)
}
