//go:build unix

package local

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"strconv"
	"sync"
	"syscall"

	"samuelks.com/switchyard/internal/vfs"
)

// fillSys sets the fields that come from the platform's stat structure.
func fillSys(e *vfs.Entry, fi fs.FileInfo) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	e.ID = formatInt(st.Dev) + ":" + formatInt(st.Ino)
	e.Owner = userName(st.Uid)
	e.Group = groupName(st.Gid)
	e.Meta = map[string]string{vfs.MetaLinkCount: formatInt(st.Nlink)}
}

// formatInt formats stat fields, whose integer types differ by platform.
func formatInt[T ~int32 | ~int64 | ~uint16 | ~uint32 | ~uint64](v T) string {
	if v < 0 {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatUint(uint64(v), 10)
}

// openNoBlock opens p for reading without blocking on FIFOs.
func openNoBlock(p string) (*os.File, error) {
	return os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

// mapErr marks OS errors with the matching vfs sentinel. ENOENT, EEXIST, and EACCES already
// match the io/fs errors.
func mapErr(err error) error {
	var errno syscall.Errno
	if err == nil || !errors.As(err, &errno) {
		return err
	}
	switch errno {
	case syscall.ENOTEMPTY:
		return vfs.Mark(err, vfs.ErrNotEmpty)
	case syscall.ENOTDIR:
		return vfs.Mark(err, vfs.ErrNotDir)
	case syscall.EISDIR:
		return vfs.Mark(err, vfs.ErrIsDir)
	case syscall.ELOOP:
		return vfs.Mark(err, vfs.ErrLinkLoop)
	case syscall.ENOSPC, syscall.EDQUOT:
		return vfs.Mark(err, vfs.ErrQuota)
	case syscall.EXDEV:
		return vfs.Mark(err, vfs.ErrNotSupported)
	case syscall.EINVAL, syscall.ENAMETOOLONG, syscall.EILSEQ:
		return vfs.Mark(err, vfs.ErrInvalid)
	case syscall.EROFS, syscall.EPERM:
		return vfs.Mark(err, vfs.ErrPermission)
	}
	return err
}

var (
	idMu   sync.Mutex
	users  = map[uint32]string{}
	groups = map[uint32]string{}
)

// userName returns the name for uid, or the number when it has none.
func userName(uid uint32) string {
	return cachedName(users, uid, func(id string) (string, error) {
		u, err := user.LookupId(id)
		if err != nil {
			return "", err
		}
		return u.Username, nil
	})
}

// groupName returns the name for gid, or the number when it has none.
func groupName(gid uint32) string {
	return cachedName(groups, gid, func(id string) (string, error) {
		g, err := user.LookupGroupId(id)
		if err != nil {
			return "", err
		}
		return g.Name, nil
	})
}

func cachedName(cache map[uint32]string, id uint32, lookup func(string) (string, error)) string {
	idMu.Lock()
	defer idMu.Unlock()
	if name, ok := cache[id]; ok {
		return name
	}
	s := strconv.FormatUint(uint64(id), 10)
	name, err := lookup(s)
	if err != nil {
		name = s
	}
	cache[id] = name
	return name
}

// lookupUID resolves a user name or number; "" means unchanged (-1).
func lookupUID(owner string) (int, error) {
	if owner == "" {
		return -1, nil
	}
	if n, err := strconv.Atoi(owner); err == nil {
		return n, nil
	}
	u, err := user.Lookup(owner)
	if err != nil {
		return 0, fmt.Errorf("user %q: %w", owner, vfs.ErrInvalid)
	}
	return strconv.Atoi(u.Uid)
}

// lookupGID resolves a group name or number; "" means unchanged (-1).
func lookupGID(group string) (int, error) {
	if group == "" {
		return -1, nil
	}
	if n, err := strconv.Atoi(group); err == nil {
		return n, nil
	}
	g, err := user.LookupGroup(group)
	if err != nil {
		return 0, fmt.Errorf("group %q: %w", group, vfs.ErrInvalid)
	}
	return strconv.Atoi(g.Gid)
}
