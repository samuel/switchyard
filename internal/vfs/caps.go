package vfs

import (
	"context"
	"io/fs"
	"time"
)

// Renamer renames entries within one backend instance.
type Renamer interface {
	// Rename moves from to to. Moving into a different directory fails with
	// ErrNotSupported on backends that can't. Renaming a path onto itself is a no-op, and
	// moving a directory into its own subtree fails with ErrInvalid. See RenameOptions for
	// existing destinations.
	Rename(ctx context.Context, from, to string, opts RenameOptions) error
}

// RenameOptions configures Rename.
type RenameOptions struct {
	// Overwrite replaces an existing destination that is not a directory. Without it, or
	// if the destination is a directory, an existing destination fails with ErrExist.
	// Backends with Caps.AtomicRename replace in one step; for the others, see
	// RenameReplace.
	Overwrite bool
}

// Copier copies files without passing their data through the client.
type Copier interface {
	// CanCopyFrom reports whether CopyFrom can copy from src server-side: src is the same
	// instance, or another instance of the same backend the server can reach.
	CanCopyFrom(src FS) bool
	// CopyFrom copies file srcPath on src (following symlinks) to dstPath, replacing an
	// existing file. A directory at either path fails with ErrIsDir.
	CopyFrom(ctx context.Context, src FS, srcPath, dstPath string) error
}

// RemoveAller removes a tree natively.
type RemoveAller interface {
	// RemoveAll removes p and everything below it. A missing p is not an error.
	RemoveAll(ctx context.Context, p string) error
}

// Trasher moves entries to a recoverable trash.
type Trasher interface {
	// CanTrash reports whether p can be trashed. Availability varies by volume, bucket, or
	// account and may need a network call; an error means "unknown", not "no".
	CanTrash(ctx context.Context, p string) (bool, error)
	// Trash moves p, and everything below it, to the trash as one item.
	Trash(ctx context.Context, p string) error
	// TrashInfo describes the trash for UI wording and confirmations.
	TrashInfo() TrashInfo
}

// TrashInfo describes a backend's trash.
type TrashInfo struct {
	Label      string // "Move to Trash", "Delete (recoverable, versioned bucket)"
	Restorable bool   // a restore action exists
}

// Chmoder changes permission bits. Chmod, Chown, and Chtimes follow symlinks, like their
// POSIX counterparts.
type Chmoder interface {
	Chmod(ctx context.Context, p string, mode fs.FileMode) error
}

// Chowner changes ownership. An empty owner or group is left unchanged.
type Chowner interface {
	Chown(ctx context.Context, p, owner, group string) error
}

// Chtimeser changes modification times.
type Chtimeser interface {
	Chtimes(ctx context.Context, p string, mtime time.Time) error
}

// Symlinker creates symbolic links.
type Symlinker interface {
	// Symlink creates link pointing at target, which is stored as given. An existing
	// entry at link fails with ErrExist.
	Symlink(ctx context.Context, target, link string) error
}

// Readlinker reads symbolic links.
type Readlinker interface {
	// Readlink returns the target of symlink p as stored. A non-symlink fails with
	// ErrInvalid.
	Readlink(ctx context.Context, p string) (string, error)
}

// Hasher computes checksums.
type Hasher interface {
	// HashAlgos lists supported algorithms in the backend's preference order.
	HashAlgos() []HashAlgo
	// HashCost says what a Hash call costs.
	HashCost() HashCost
	// Hash returns the checksum of file p. An unsupported algo fails with
	// ErrNotSupported.
	Hash(ctx context.Context, p string, algo HashAlgo) ([]byte, error)
}

// HashCost says what computing a checksum costs.
type HashCost int

// Hash costs, cheapest first.
const (
	CostStored HashCost = iota // free: the backend already stores it
	CostRemote                 // the server reads the file
	CostRead                   // the client reads the file
)

func (c HashCost) String() string {
	switch c {
	case CostStored:
		return "stored"
	case CostRemote:
		return "remote"
	default:
		return "read"
	}
}
