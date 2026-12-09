//go:build !unix

package local

import (
	"io/fs"
	"os"

	"samuelks.com/switchyard/internal/vfs"
)

const maxPathLen = 0

func fillSys(*vfs.Entry, fs.FileInfo) {}

func openNoBlock(p string) (*os.File, error) {
	return os.Open(p)
}

func mapErr(err error) error {
	return err
}

func lookupUID(owner string) (int, error) {
	if owner == "" {
		return -1, nil
	}
	return 0, vfs.ErrNotSupported
}

func lookupGID(group string) (int, error) {
	if group == "" {
		return -1, nil
	}
	return 0, vfs.ErrNotSupported
}

func renameNoReplace(from, to string) error {
	return renameCheckFirst(from, to)
}

func newTrash(Options) trasher {
	return nil
}
