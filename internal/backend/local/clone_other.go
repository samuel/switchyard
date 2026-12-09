//go:build !darwin

package local

// cloneFile returns errNoClone: outside macOS, copyContents gets reflinks and in-kernel
// copies from copy_file_range where the platform has it.
func cloneFile(_, _ string) error {
	return errNoClone
}
