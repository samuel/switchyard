//go:build unix && !darwin

package local

func newTrash(opts Options) trasher {
	return newXDGTrash(opts.TrashDir)
}
