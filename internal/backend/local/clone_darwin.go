package local

import (
	"errors"

	"golang.org/x/sys/unix"
)

// cloneFile clones src (following symlinks) to the new path dst with clonefile(2), or
// returns errNoClone when the volume can't clone.
func cloneFile(src, dst string) error {
	err := unix.Clonefile(src, dst, 0)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) {
		return errNoClone
	}
	return err
}
