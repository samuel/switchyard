package vfs

import (
	"errors"
	"io/fs"
)

// Sentinel errors. Backends map native errors to these, wrapped with %w (usually in an
// *fs.PathError), so callers can decide between retrying and failing with errors.Is.
// ErrNotExist, ErrExist, ErrPermission, ErrInvalid, and ErrClosed are the io/fs errors, so
// errors from package os match them directly.
var (
	ErrNotExist   = fs.ErrNotExist
	ErrExist      = fs.ErrExist
	ErrPermission = fs.ErrPermission
	ErrInvalid    = fs.ErrInvalid // invalid argument, such as a relative path
	ErrClosed     = fs.ErrClosed  // use of a closed FS, reader, or writer

	ErrNotSupported = errors.ErrUnsupported
	ErrNotEmpty     = errors.New("directory not empty")
	ErrNotDir       = errors.New("not a directory")
	ErrIsDir        = errors.New("is a directory")
	ErrLinkLoop     = errors.New("too many levels of symbolic links")
	ErrAuth         = errors.New("authentication failed")
	ErrConnection   = errors.New("connection error") // retryable
	ErrQuota        = errors.New("quota exceeded")
)

// IsRetryable reports whether err is worth retrying with backoff.
func IsRetryable(err error) bool {
	return errors.Is(err, ErrConnection)
}

// Mark returns err annotated with kind: errors.Is(result, kind) holds, errors.Is and
// errors.As still see err, and the message is err's. Mark returns err unchanged if it is
// nil or already matches kind.
func Mark(err, kind error) error {
	if err == nil || errors.Is(err, kind) {
		return err
	}
	return &markedError{err: err, kind: kind}
}

type markedError struct {
	err  error
	kind error
}

func (e *markedError) Error() string   { return e.err.Error() }
func (e *markedError) Unwrap() []error { return []error{e.err, e.kind} }

// PathError returns an *fs.PathError for op on p.
func PathError(op, p string, err error) error {
	return &fs.PathError{Op: op, Path: p, Err: err}
}
