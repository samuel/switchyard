//go:build unix

package local

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"samuelks.com/switchyard/internal/vfs"
)

var _ vfs.Trasher = (*FS)(nil)

// CanTrash implements vfs.Trasher. It creates the trash for p's volume if needed.
func (f *FS) CanTrash(ctx context.Context, p string) (bool, error) {
	if err := f.begin(ctx, "cantrash", p); err != nil {
		return false, err
	}
	osp := osPath(p)
	if _, err := os.Lstat(osp); err != nil {
		return false, mapErr(err)
	}
	if p == "/" {
		return false, nil
	}
	ok, err := f.trash.canTrash(osp)
	if err != nil {
		return false, vfs.PathError("cantrash", p, underlying(err))
	}
	return ok, nil
}

// Trash implements vfs.Trasher. A symlink is trashed itself, not its target.
func (f *FS) Trash(ctx context.Context, p string) error {
	if err := f.begin(ctx, "trash", p); err != nil {
		return err
	}
	if p == "/" {
		return vfs.PathError("trash", p, vfs.ErrInvalid)
	}
	osp := osPath(p)
	if _, err := os.Lstat(osp); err != nil {
		return mapErr(err)
	}
	if _, err := f.trash.trash(osp); err != nil {
		return vfs.PathError("trash", p, underlying(err))
	}
	return nil
}

// TrashInfo implements vfs.Trasher.
func (f *FS) TrashInfo() vfs.TrashInfo {
	return vfs.TrashInfo{Label: "Move to Trash"}
}

// xdgTrash implements the freedesktop.org trash specification: a home trash for the
// volume holding it, and $topdir/.Trash/$uid or $topdir/.Trash-$uid on other volumes.
type xdgTrash struct {
	home string // home trash directory; "" when unknown
	uid  int
}

// newXDGTrash returns a trash using dir as the home trash, or $XDG_DATA_HOME/Trash when
// dir is empty.
func newXDGTrash(dir string) *xdgTrash {
	if dir == "" {
		data := os.Getenv("XDG_DATA_HOME")
		if !filepath.IsAbs(data) {
			data = ""
			if h, err := os.UserHomeDir(); err == nil {
				data = filepath.Join(h, ".local", "share")
			}
		}
		if data != "" {
			dir = filepath.Join(data, "Trash")
		}
	}
	return &xdgTrash{home: dir, uid: os.Getuid()}
}

func (x *xdgTrash) canTrash(osp string) (bool, error) {
	dir, _, err := x.dirFor(osp)
	return dir != "", err
}

func (x *xdgTrash) trash(osp string) (string, error) {
	dir, top, err := x.dirFor(osp)
	if err != nil {
		return "", err
	}
	if dir == "" {
		return "", vfs.ErrNotSupported
	}
	if osp == dir || strings.HasPrefix(dir, osp+"/") || strings.HasPrefix(osp, dir+"/") {
		return "", vfs.ErrInvalid // the trash itself, or something holding it
	}
	infoPath, dest, err := reserveTrashName(dir, filepath.Base(osp))
	if err != nil {
		return "", err
	}
	rec := osp
	if top != "" {
		if rec, err = filepath.Rel(top, osp); err != nil {
			os.Remove(infoPath)
			return "", err
		}
	}
	info := fmt.Sprintf("[Trash Info]\nPath=%s\nDeletionDate=%s\n",
		(&url.URL{Path: rec}).EscapedPath(), time.Now().Format("2006-01-02T15:04:05"))
	if err := os.WriteFile(infoPath, []byte(info), 0o600); err != nil {
		os.Remove(infoPath)
		return "", err
	}
	if err := os.Rename(osp, dest); err != nil {
		os.Remove(infoPath)
		return "", err
	}
	return dest, nil
}

// reserveTrashName claims a name in the trash by creating its info file exclusively and
// returns the info file and the destination in files/.
func reserveTrashName(dir, name string) (infoPath, dest string, err error) {
	for i := 1; i <= 10000; i++ {
		n := name
		if i > 1 {
			n = name + "." + strconv.Itoa(i)
		}
		infoPath = filepath.Join(dir, "info", n+".trashinfo")
		dest = filepath.Join(dir, "files", n)
		f, err := os.OpenFile(infoPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		if err := f.Close(); err != nil {
			os.Remove(infoPath)
			return "", "", err
		}
		if _, err := os.Lstat(dest); err == nil {
			os.Remove(infoPath) // left behind without an info file
			continue
		}
		return infoPath, dest, nil
	}
	return "", "", vfs.ErrExist
}

// dirFor returns the trash directory for osp, creating it if needed, and the directory
// that info paths are relative to ("" for absolute paths). It returns "" when the volume
// has no usable trash.
func (x *xdgTrash) dirFor(osp string) (dir, top string, err error) {
	fi, err := os.Lstat(osp)
	if err != nil {
		return "", "", err
	}
	dev := device(fi)
	if x.home != "" {
		hdev, err := existingDevice(x.home)
		if err != nil {
			return "", "", err
		}
		if hdev == dev {
			ok, err := x.ensure(x.home, dev)
			if !ok || err != nil {
				return "", "", err
			}
			return x.home, "", nil
		}
	}
	top = mountPoint(osp, dev)
	uid := strconv.Itoa(x.uid)
	// The admin-created $topdir/.Trash must be a sticky directory, not a symlink.
	if afi, err := os.Lstat(filepath.Join(top, ".Trash")); err == nil && afi.IsDir() && afi.Mode()&fs.ModeSticky != 0 {
		d := filepath.Join(top, ".Trash", uid)
		if ok, _ := x.ensure(d, dev); ok { // otherwise fall back to .Trash-$uid
			return d, top, nil
		}
	}
	d := filepath.Join(top, ".Trash-"+uid)
	ok, err := x.ensure(d, dev)
	if !ok || err != nil {
		return "", "", nil //nolint:nilerr // a volume we can't create a trash on has none
	}
	return d, top, nil
}

// ensure creates trash directory d with files/ and info/ and reports whether it is safe
// to use: a real directory owned by the user on device dev.
func (x *xdgTrash) ensure(d string, dev uint64) (bool, error) {
	if fi, err := os.Lstat(d); err == nil && !fi.IsDir() {
		return false, nil
	}
	for _, sub := range []string{"files", "info"} {
		if err := os.MkdirAll(filepath.Join(d, sub), 0o700); err != nil {
			return false, err
		}
	}
	fi, err := os.Lstat(d)
	if err != nil {
		return false, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && fi.IsDir() && int(st.Uid) == x.uid && device(fi) == dev, nil
}

// device returns the device number of fi.
func device(fi fs.FileInfo) uint64 {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0
	}
	return toUint64(st.Dev)
}

func toUint64[T ~int32 | ~uint64](v T) uint64 {
	return uint64(v) //nolint:gosec // device numbers are never negative
}

// existingDevice returns the device of p, or of its nearest existing parent.
func existingDevice(p string) (uint64, error) {
	for {
		fi, err := os.Stat(p)
		if err == nil {
			return device(fi), nil
		}
		parent := filepath.Dir(p)
		if !errors.Is(err, fs.ErrNotExist) || parent == p {
			return 0, err
		}
		p = parent
	}
}

// mountPoint returns the top directory of the volume holding osp.
func mountPoint(osp string, dev uint64) string {
	p := osp
	for {
		parent := filepath.Dir(p)
		if parent == p {
			return p
		}
		fi, err := os.Lstat(parent)
		if err != nil || device(fi) != dev {
			return p
		}
		p = parent
	}
}
