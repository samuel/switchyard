//go:build darwin || linux

package local

import (
	"io/fs"

	"golang.org/x/sys/unix"

	"samuelks.com/switchyard/internal/vfs"
)

func usage(p string) (vfs.Usage, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(osPath(p), &st); err != nil {
		return vfs.Usage{}, mapErr(&fs.PathError{Op: "usage", Path: p, Err: err})
	}
	bs := blockSize(&st)
	return vfs.Usage{
		Total: int64(st.Blocks) * bs, //nolint:gosec // block counts fit in an int64
		Free:  int64(st.Bfree) * bs,  //nolint:gosec // block counts fit in an int64
		Avail: int64(st.Bavail) * bs, //nolint:gosec // block counts fit in an int64
	}, nil
}
