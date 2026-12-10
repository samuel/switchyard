package local

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const maxPathLen = 4096

// renameNoReplace renames from to to, failing with EEXIST if to exists. It uses
// renameat2(RENAME_NOREPLACE) and falls back to a check-then-rename on file systems that
// don't support it.
func renameNoReplace(from, to string) error {
	err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		return renameCheckFirst(from, to)
	}
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

// blockSize is the unit of a statfs block count: the fragment size where reported.
func blockSize(st *unix.Statfs_t) int64 {
	if st.Frsize > 0 {
		return st.Frsize
	}
	return st.Bsize
}
