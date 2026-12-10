package pb

import (
	"context"
	"errors"
	"io/fs"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"samuelks.com/switchyard/internal/vfs"
)

// errorKinds pairs each kind with its sentinel, most specific first.
var errorKinds = []struct {
	kind ErrorKind
	err  error
	code codes.Code
}{
	{ErrorKind_ERROR_KIND_NOT_EMPTY, vfs.ErrNotEmpty, codes.FailedPrecondition},
	{ErrorKind_ERROR_KIND_NOT_DIR, vfs.ErrNotDir, codes.FailedPrecondition},
	{ErrorKind_ERROR_KIND_IS_DIR, vfs.ErrIsDir, codes.FailedPrecondition},
	{ErrorKind_ERROR_KIND_LINK_LOOP, vfs.ErrLinkLoop, codes.FailedPrecondition},
	{ErrorKind_ERROR_KIND_NOT_EXIST, vfs.ErrNotExist, codes.NotFound},
	{ErrorKind_ERROR_KIND_EXIST, vfs.ErrExist, codes.AlreadyExists},
	{ErrorKind_ERROR_KIND_PERMISSION, vfs.ErrPermission, codes.PermissionDenied},
	{ErrorKind_ERROR_KIND_AUTH, vfs.ErrAuth, codes.Unauthenticated},
	{ErrorKind_ERROR_KIND_INVALID, vfs.ErrInvalid, codes.InvalidArgument},
	{ErrorKind_ERROR_KIND_CLOSED, vfs.ErrClosed, codes.FailedPrecondition},
	{ErrorKind_ERROR_KIND_NOT_SUPPORTED, vfs.ErrNotSupported, codes.Unimplemented},
	{ErrorKind_ERROR_KIND_CONNECTION, vfs.ErrConnection, codes.Unavailable},
	{ErrorKind_ERROR_KIND_QUOTA, vfs.ErrQuota, codes.ResourceExhausted},
	{ErrorKind_ERROR_KIND_CANCELED, context.Canceled, codes.Canceled},
	{ErrorKind_ERROR_KIND_DEADLINE, context.DeadlineExceeded, codes.DeadlineExceeded},
}

// RegisterError adds a sentinel outside vfs, such as the engine's, to the error mapping.
// Call it from init.
func RegisterError(kind ErrorKind, err error, code codes.Code) {
	errorKinds = append(errorKinds, struct {
		kind ErrorKind
		err  error
		code codes.Code
	}{kind, err, code})
}

// ToStatus converts an error for the wire: a gRPC status whose detail names the
// sentinels it matches and keeps an fs.PathError's parts. Nil stays nil.
func ToStatus(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(interface{ GRPCStatus() *status.Status }); ok {
		return err
	}
	detail := &Error{Message: err.Error()}
	if pe, ok := err.(*fs.PathError); ok { //nolint:errorlint // only a top-level PathError keeps its parts
		detail.Op, detail.Path, detail.Message = pe.Op, pe.Path, pe.Err.Error()
	}
	code := codes.Unknown
	for _, k := range errorKinds {
		if errors.Is(err, k.err) {
			if len(detail.Kinds) == 0 {
				code = k.code
			}
			detail.Kinds = append(detail.Kinds, k.kind)
		}
	}
	st, serr := status.New(code, err.Error()).WithDetails(detail)
	if serr != nil {
		return status.Error(code, err.Error())
	}
	return st.Err()
}

// FromStatus converts an error from the wire back into one that matches the same
// sentinels with errors.Is and has the same text. Nil stays nil.
func FromStatus(err error) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	for _, d := range st.Details() {
		detail, ok := d.(*Error)
		if !ok {
			continue
		}
		out := errors.New(detail.GetMessage())
		for _, kind := range detail.GetKinds() {
			for _, k := range errorKinds {
				if k.kind == kind {
					out = vfs.Mark(out, k.err)
				}
			}
		}
		if detail.GetOp() != "" {
			out = vfs.PathError(detail.GetOp(), detail.GetPath(), out)
		}
		return out
	}
	out := errors.New(st.Message())
	switch st.Code() {
	case codes.Canceled:
		return vfs.Mark(out, context.Canceled)
	case codes.DeadlineExceeded:
		return vfs.Mark(out, context.DeadlineExceeded)
	case codes.Unavailable:
		return vfs.Mark(out, vfs.ErrConnection)
	case codes.Unimplemented:
		return vfs.Mark(out, vfs.ErrNotSupported)
	}
	return out
}
