package vfs

import (
	"context"
	"io"
	"io/fs"
	"iter"
	"time"

	"samuelks.com/switchyard/internal/secret"
)

// FS is the interface every backend implements. Optional features are separate interfaces
// (Renamer, Copier, Trasher, ...) discovered with type assertions.
//
// Paths are absolute and clean (see CheckPath); anything else fails with ErrInvalid.
// Errors wrap the sentinel errors in this package.
//
// # Concurrency
//
// An FS is safe for concurrent use: any mix of calls may run at once, including several
// live List iterators. A backend whose transport can do one thing at a time serializes
// internally and sets Caps.MaxConns to 1. A single Reader, Writer, or List iterator is
// owned by one goroutine until it is closed or the loop ends. Parallelism across
// connections is the engine's job; a backend never opens extra connections on its own.
//
// # Streaming, cleanup, and cancellation
//
// The ctx passed to Open, Create, or List governs the whole lifetime of the returned
// reader, writer, or iterator. Canceling it unblocks in-flight I/O promptly, and the
// pending or next call returns an error wrapping ctx.Err().
//
// Callers close every Reader exactly once, whether or not they read to EOF, including
// after cancellation.
//
// Callers end every Writer with Close (commit) or Abort (discard); calling either after the
// other, or twice, is a no-op returning nil. If ctx is canceled before Close, the write is
// aborted and Close returns the context error. Nothing partial is ever committed under the
// final name.
//
// List yields entries in no particular order until it is done, fails, or the caller stops.
// An error is always the last value yielded. When the caller breaks out of the loop, the
// backend releases its cursor or handle before returning; no goroutine outlives the loop.
// Iterators are single-use.
type FS interface {
	// Info describes the backend instance.
	Info() Info
	// Stat describes p without following a final symlink.
	Stat(ctx context.Context, p string) (Entry, error)
	// List yields the entries of directory p, without "." and "..". It yields ErrNotDir if
	// p is not a directory.
	List(ctx context.Context, p string) iter.Seq2[Entry, error]
	// Open opens file p for reading, following symlinks. Opening a directory fails with
	// ErrIsDir, from Open or the first Read.
	Open(ctx context.Context, p string, opts OpenOptions) (Reader, error)
	// Create opens file p for writing. The parent directory must exist. An existing file is
	// replaced when the writer commits, unless opts.Exclusive is set; an existing symlink
	// is replaced, not followed; an existing directory fails with ErrIsDir.
	Create(ctx context.Context, p string, opts CreateOptions) (Writer, error)
	// Mkdir creates directory p. The parent must exist; an existing entry at p fails with
	// ErrExist.
	Mkdir(ctx context.Context, p string) error
	// Remove removes a file, symlink, or empty directory. A non-empty directory fails with
	// ErrNotEmpty.
	Remove(ctx context.Context, p string) error
	// Close releases the instance. Later calls fail with ErrClosed.
	Close() error
}

// Reader reads a file's contents. See FS for the cleanup rules.
type Reader interface {
	io.ReadCloser
}

// Writer writes a file's contents. Close commits the data under the final name; Abort
// discards it. See FS for the cleanup rules.
type Writer interface {
	io.WriteCloser
	// Abort discards the write. An existing file the writer would have replaced is left
	// unchanged; with CreateOptions.Offset, its first Offset bytes are left unchanged.
	Abort() error
}

// OpenOptions configures Open.
type OpenOptions struct {
	// Offset starts reading at this byte. Backends without Caps.OpenOffset fail with
	// ErrNotSupported when it is positive. Reading past the end yields io.EOF.
	Offset int64
	// Length limits how many bytes are read; 0 or less means to the end.
	Length int64
	// Extra holds backend options (see ParamSpec); Secrets holds their secret values.
	Extra   map[string]string
	Secrets map[string]secret.Value
}

// CreateOptions configures Create.
type CreateOptions struct {
	// Offset continues an existing file for resume: its first Offset bytes are kept, the
	// rest is replaced by what is written. The file must exist and be at least Offset bytes
	// long. Backends without Caps.CreateOffset fail with ErrNotSupported when it is
	// positive.
	Offset int64
	// Exclusive fails with ErrExist if p already exists.
	Exclusive bool
	// Size is the expected final size, a hint for APIs that need it; 0 means unknown.
	Size int64
	// ModTime is stored when nonzero and the backend has Caps.PreservesModTime.
	ModTime time.Time
	// Mode holds permission bits for a new file; 0 means the backend default.
	Mode fs.FileMode
	// Extra holds backend options (see ParamSpec); Secrets holds their secret values.
	Extra   map[string]string
	Secrets map[string]secret.Value
}
