package local

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const maxPathLen = 1024

// renameNoReplace renames from to to, failing with EEXIST if to exists. It uses
// renamex_np(RENAME_EXCL) and falls back to a check-then-rename on file systems that don't
// support it.
func renameNoReplace(from, to string) error {
	err := unix.RenamexNp(from, to, unix.RENAME_EXCL)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) {
		return renameCheckFirst(from, to)
	}
	if err != nil {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: err}
	}
	return nil
}

func blockSize(st *unix.Statfs_t) int64 { return int64(st.Bsize) }
