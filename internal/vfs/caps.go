package vfs

import (
	"context"
	"io/fs"
	"iter"
	"reflect"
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

// Selective is implemented by a backend that has the methods of capability interfaces it
// may not support, such as a proxy whose support depends on the backend it forwards to.
// Supports reports whether the capability interface with the given name ("Renamer",
// "Actioner", ...) works.
type Selective interface {
	Supports(name string) bool
}

// As returns fsys as capability T, such as Renamer, if it has it. Use it rather than a
// type assertion to discover capabilities, so Selective backends are honored.
func As[T any](fsys FS) (T, bool) {
	t, ok := fsys.(T)
	if ok {
		if s, sel := fsys.(Selective); sel && !s.Supports(reflect.TypeFor[T]().Name()) {
			var zero T
			return zero, false
		}
	}
	return t, ok
}

// Watcher reports changes to directories, including ones made by other programs.
type Watcher interface {
	// Watch reports changes to the entries of directory p, each as p itself, until ctx
	// ends or the watch fails; a failure is the last value. Changes close together may be
	// reported once.
	Watch(ctx context.Context, p string) iter.Seq2[string, error]
}

// Usager reports the space of the volume holding a path.
type Usager interface {
	Usage(ctx context.Context, p string) (Usage, error)
}

// Usage is a volume's size and free space in bytes; -1 means unknown.
type Usage struct {
	Total int64
	Free  int64 // free on the volume
	Avail int64 // free for this user, which may be less than Free
}

// CapabilityNames lists the capability interfaces of this package by name.
var CapabilityNames = []string{
	"Renamer", "Copier", "RemoveAller", "Trasher", "Chmoder", "Chowner", "Chtimeser",
	"Symlinker", "Readlinker", "Hasher", "Watcher", "Usager",
}

// Supports reports whether fsys has the capability interface of this package named name.
func Supports(fsys FS, name string) bool {
	var ok bool
	switch name {
	case "Renamer":
		_, ok = As[Renamer](fsys)
	case "Copier":
		_, ok = As[Copier](fsys)
	case "RemoveAller":
		_, ok = As[RemoveAller](fsys)
	case "Trasher":
		_, ok = As[Trasher](fsys)
	case "Chmoder":
		_, ok = As[Chmoder](fsys)
	case "Chowner":
		_, ok = As[Chowner](fsys)
	case "Chtimeser":
		_, ok = As[Chtimeser](fsys)
	case "Symlinker":
		_, ok = As[Symlinker](fsys)
	case "Readlinker":
		_, ok = As[Readlinker](fsys)
	case "Hasher":
		_, ok = As[Hasher](fsys)
	case "Watcher":
		_, ok = As[Watcher](fsys)
	case "Usager":
		_, ok = As[Usager](fsys)
	}
	return ok
}
