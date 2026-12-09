//go:build unix && !linux && !darwin

package local

const maxPathLen = 1024

func renameNoReplace(from, to string) error {
	return renameCheckFirst(from, to)
}
