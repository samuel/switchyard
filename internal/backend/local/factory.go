package local

import (
	"context"

	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// Factory is the registry factory for the "file" scheme.
func Factory(_ context.Context, _ registry.SiteConfig, _ registry.Prompter) (vfs.FS, error) {
	return New(Options{}), nil
}
