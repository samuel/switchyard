package sftp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"samuelks.com/switchyard/internal/vfs"
)

var (
	_ vfs.Renamer    = (*FS)(nil)
	_ vfs.Copier     = (*FS)(nil)
	_ vfs.Chmoder    = (*FS)(nil)
	_ vfs.Chowner    = (*FS)(nil)
	_ vfs.Chtimeser  = (*FS)(nil)
	_ vfs.Symlinker  = (*FS)(nil)
	_ vfs.Readlinker = (*FS)(nil)
	_ vfs.Hasher     = (*FS)(nil)
	_ vfs.Usager     = (*FS)(nil)
	_ vfs.Selective  = (*FS)(nil)
)

// Supports implements vfs.Selective: server-side copies and checksums depend on the
// server's extensions.
func (f *FS) Supports(name string) bool {
	switch name {
	case "Copier":
		return f.has("copy-data")
	case "Hasher":
		return f.hasCheckFile()
	case "Usager":
		return f.has("statvfs@openssh.com")
	}
	return true
}

func (f *FS) hasCheckFile() bool {
	return f.has("check-file") || f.has("check-file-name")
}

// Rename implements vfs.Renamer.
func (f *FS) Rename(ctx context.Context, from, to string, opts vfs.RenameOptions) error {
	c, err := f.begin(ctx, "rename", from, to)
	if err != nil {
		return err
	}
	if from == to {
		if _, err := c.lstat(ctx, from); err != nil {
			return explain(ctx, c, "rename", from, err, false)
		}
		return nil
	}
	if vfs.IsWithin(to, from) {
		return vfs.PathError("rename", from, vfs.ErrInvalid)
	}
	dst, err := c.lstat(ctx, to)
	exists := err == nil
	switch {
	case exists && (!opts.Overwrite || isDir(dst)):
		return vfs.PathError("rename", to, vfs.ErrExist)
	case exists && !f.has("posix-rename@openssh.com"):
		return vfs.RenameReplace(ctx, f, from, to)
	case opts.Overwrite && f.has("posix-rename@openssh.com"):
		err = c.posixRename(ctx, from, to)
	default:
		// Servers differ on whether RENAME replaces; the check above keeps it from
		// doing so in all but a race.
		err = c.rename(ctx, from, to)
	}
	if err != nil {
		if _, lerr := c.lstat(ctx, from); errors.Is(lerr, vfs.ErrNotExist) {
			return vfs.PathError("rename", from, vfs.ErrNotExist)
		}
		return explain(ctx, c, "rename", to, err, !opts.Overwrite)
	}
	return nil
}

// CanCopyFrom implements vfs.Copier: the server copies with copy-data between instances
// connected to it as the same user.
func (f *FS) CanCopyFrom(src vfs.FS) bool {
	s, ok := src.(*FS)
	return ok && f.has("copy-data") && s.conn.server() == f.conn.server()
}

// CopyFrom implements vfs.Copier. The copy is written to a temporary file and renamed
// into place; it gets the source's permission bits.
func (f *FS) CopyFrom(ctx context.Context, src vfs.FS, srcPath, dstPath string) error {
	if !f.CanCopyFrom(src) {
		return vfs.PathError("copy", srcPath, vfs.ErrNotSupported)
	}
	c, err := f.begin(ctx, "copy", srcPath, dstPath)
	if err != nil {
		return err
	}
	sa, err := c.stat(ctx, srcPath)
	switch {
	case err != nil:
		return explain(ctx, c, "copy", srcPath, err, false)
	case isDir(sa):
		return vfs.PathError("copy", srcPath, vfs.ErrIsDir)
	case !isRegular(sa):
		return vfs.PathError("copy", srcPath, vfs.ErrNotSupported)
	}
	if da, err := c.lstat(ctx, dstPath); err == nil && isDir(da) {
		return vfs.PathError("copy", dstPath, vfs.ErrIsDir)
	}
	rh, err := c.open(ctx, srcPath, fxfRead, attrs{})
	if err != nil {
		return fail(ctx, "copy", srcPath, err)
	}
	defer c.closeLater(rh)
	var a attrs
	if sa.flags&attrPermissions != 0 {
		a.setPerm(sa.mode())
	}
	tmp := tempName(dstPath)
	wh, err := c.open(ctx, tmp, fxfWrite|fxfCreat|fxfExcl|fxfTrunc, a)
	if err != nil {
		return explain(ctx, c, "copy", dstPath, err, false)
	}
	err = c.copyData(ctx, rh, wh)
	if err == nil && a.flags != 0 {
		err = c.fsetstat(ctx, wh, a)
	}
	if err == nil {
		err = c.closeHandle(ctx, wh)
	} else {
		c.closeLater(wh)
	}
	if err == nil {
		err = f.replace(ctx, c, tmp, dstPath, false)
	}
	if err != nil {
		cleanup(ctx, func(ctx context.Context) {
			c.remove(ctx, tmp) //nolint:errcheck // the copy error is the one to report
		})
		return fail(ctx, "copy", dstPath, err)
	}
	return nil
}

// setstat changes attributes of p, following symlinks.
func (f *FS) setstat(ctx context.Context, op, p string, a func(c *client) (attrs, error)) error {
	c, err := f.begin(ctx, op, p)
	if err != nil {
		return err
	}
	attr, err := a(c)
	if err != nil {
		return explain(ctx, c, op, p, err, false)
	}
	if err := c.setstat(ctx, p, attr); err != nil {
		return explain(ctx, c, op, p, err, false)
	}
	return nil
}

// Chmod implements vfs.Chmoder.
func (f *FS) Chmod(ctx context.Context, p string, mode fs.FileMode) error {
	return f.setstat(ctx, "chmod", p, func(*client) (attrs, error) {
		var a attrs
		a.setPerm(mode)
		return a, nil
	})
}

// Chtimes implements vfs.Chtimeser. Version 3 sets both times at once, so the access
// time is read first and set back.
func (f *FS) Chtimes(ctx context.Context, p string, mtime time.Time) error {
	return f.setstat(ctx, "chtimes", p, func(c *client) (attrs, error) {
		cur, err := c.stat(ctx, p)
		if err != nil {
			return attrs{}, err
		}
		atime := time.Unix(int64(cur.atime), 0)
		if cur.flags&attrACModTime == 0 {
			atime = mtime
		}
		var a attrs
		a.setTimes(atime, mtime)
		return a, nil
	})
}

// Chown implements vfs.Chowner. Owner and group are numeric IDs or names seen in
// earlier listings.
func (f *FS) Chown(ctx context.Context, p, owner, group string) error {
	return f.setstat(ctx, "chown", p, func(c *client) (attrs, error) {
		cur, err := c.stat(ctx, p)
		if err != nil {
			return attrs{}, err
		}
		if owner == "" && group == "" {
			return attrs{}, nil
		}
		if cur.flags&attrUIDGID == 0 {
			return attrs{}, vfs.ErrNotSupported
		}
		a := attrs{flags: attrUIDGID, uid: cur.uid, gid: cur.gid}
		if owner != "" {
			id, ok := f.names.id(owner, false)
			if !ok {
				return attrs{}, fmt.Errorf("unknown user %q: %w", owner, vfs.ErrInvalid)
			}
			a.uid = id
		}
		if group != "" {
			id, ok := f.names.id(group, true)
			if !ok {
				return attrs{}, fmt.Errorf("unknown group %q: %w", group, vfs.ErrInvalid)
			}
			a.gid = id
		}
		return a, nil
	})
}

// Symlink implements vfs.Symlinker.
func (f *FS) Symlink(ctx context.Context, target, link string) error {
	c, err := f.begin(ctx, "symlink", link)
	if err != nil {
		return err
	}
	if target == "" {
		return vfs.PathError("symlink", link, vfs.ErrInvalid)
	}
	if err := c.symlink(ctx, target, link); err != nil {
		return explain(ctx, c, "symlink", link, err, true)
	}
	return nil
}

// Readlink implements vfs.Readlinker.
func (f *FS) Readlink(ctx context.Context, p string) (string, error) {
	c, err := f.begin(ctx, "readlink", p)
	if err != nil {
		return "", err
	}
	target, err := c.readlink(ctx, p)
	if err != nil {
		if a, lerr := c.lstat(ctx, p); lerr == nil && a.perm&sIFMT != sIFLNK {
			return "", vfs.PathError("readlink", p, vfs.ErrInvalid)
		}
		return "", explain(ctx, c, "readlink", p, err, false)
	}
	return target, nil
}

// Usage implements vfs.Usager with the statvfs@openssh.com extension.
func (f *FS) Usage(ctx context.Context, p string) (vfs.Usage, error) {
	c, err := f.begin(ctx, "usage", p)
	if err != nil {
		return vfs.Usage{}, err
	}
	if !f.has("statvfs@openssh.com") {
		return vfs.Usage{}, vfs.PathError("usage", p, vfs.ErrNotSupported)
	}
	u, err := c.statvfs(ctx, p)
	if err != nil {
		return vfs.Usage{}, explain(ctx, c, "usage", p, err, false)
	}
	return u, nil
}

// HashAlgos implements vfs.Hasher.
func (f *FS) HashAlgos() []vfs.HashAlgo {
	return []vfs.HashAlgo{vfs.HashSHA256, vfs.HashSHA1, vfs.HashMD5}
}

// HashCost implements vfs.Hasher: the server reads the file.
func (f *FS) HashCost() vfs.HashCost {
	return vfs.CostRemote
}

// Hash implements vfs.Hasher with the check-file extension. If the server can't use the
// algorithm, the file is read through the client instead.
func (f *FS) Hash(ctx context.Context, p string, algo vfs.HashAlgo) ([]byte, error) {
	c, err := f.begin(ctx, "hash", p)
	if err != nil {
		return nil, err
	}
	if !algo.Valid() || algo == vfs.HashCRC32 {
		return nil, vfs.PathError("hash", p, vfs.ErrNotSupported)
	}
	if f.hasCheckFile() {
		sum, err := c.checkFile(ctx, p, string(algo))
		if err == nil {
			return sum, nil
		}
		if !errors.Is(err, vfs.ErrNotSupported) {
			return nil, explain(ctx, c, "hash", p, err, false)
		}
	}
	return vfs.HashRead(ctx, f, p, algo)
}
