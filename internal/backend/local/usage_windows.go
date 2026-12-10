package local

import (
	"io/fs"

	"golang.org/x/sys/windows"

	"samuelks.com/switchyard/internal/vfs"
)

func usage(p string) (vfs.Usage, error) {
	name, err := windows.UTF16PtrFromString(osPath(p))
	if err != nil {
		return vfs.Usage{}, vfs.PathError("usage", p, vfs.ErrInvalid)
	}
	var avail, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(name, &avail, &total, &free); err != nil {
		return vfs.Usage{}, mapErr(&fs.PathError{Op: "usage", Path: p, Err: err})
	}
	return vfs.Usage{Total: int64(total), Free: int64(free), Avail: int64(avail)}, nil //nolint:gosec // sizes fit in an int64
}
