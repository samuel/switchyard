//go:build !darwin && !linux && !windows

package local

import "samuelks.com/switchyard/internal/vfs"

func usage(p string) (vfs.Usage, error) {
	return vfs.Usage{}, vfs.PathError("usage", p, vfs.ErrNotSupported)
}
