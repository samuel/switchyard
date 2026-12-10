// Package remote is a vfs backend that forwards each call to a site on the daemon over
// RPC.
package remote

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"iter"
	"slices"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/rpc/pb"
	"samuelks.com/switchyard/internal/vfs"
)

// chunkSize is the most file data per stream message.
const chunkSize = 256 << 10

// FS is a site on the daemon. It has every capability method and reports through
// Supports which ones the daemon's backend has.
type FS struct {
	c      pb.FileSystemServiceClient
	site   string
	desc   *pb.DescribeResponse
	info   vfs.Info
	caps   []string
	closed atomic.Bool
}

var (
	_ vfs.Selective   = (*FS)(nil)
	_ vfs.Renamer     = (*FS)(nil)
	_ vfs.Copier      = (*FS)(nil)
	_ vfs.RemoveAller = (*FS)(nil)
	_ vfs.Trasher     = (*FS)(nil)
	_ vfs.Chmoder     = (*FS)(nil)
	_ vfs.Chowner     = (*FS)(nil)
	_ vfs.Chtimeser   = (*FS)(nil)
	_ vfs.Symlinker   = (*FS)(nil)
	_ vfs.Readlinker  = (*FS)(nil)
	_ vfs.Hasher      = (*FS)(nil)
	_ vfs.Usager      = (*FS)(nil)
	_ action.Actioner = (*FS)(nil)
)

// New connects to site through the daemon on cc.
func New(ctx context.Context, cc grpc.ClientConnInterface, site string) (*FS, error) {
	c := pb.NewFileSystemServiceClient(cc)
	desc, err := c.Describe(ctx, &pb.DescribeRequest{Site: site})
	if err != nil {
		return nil, pb.FromStatus(err)
	}
	return &FS{c: c, site: site, desc: desc, info: pb.GoInfo(desc.GetInfo()), caps: desc.GetCapabilities()}, nil
}

// Supports implements vfs.Selective.
func (f *FS) Supports(name string) bool { return slices.Contains(f.caps, name) }

// Info implements vfs.FS.
func (f *FS) Info() vfs.Info { return f.info }

// Close implements vfs.FS. The connection belongs to the caller.
func (f *FS) Close() error {
	f.closed.Store(true)
	return nil
}

func (f *FS) begin(ctx context.Context, op, p string) error {
	if f.closed.Load() {
		return vfs.PathError(op, p, vfs.ErrClosed)
	}
	if err := ctx.Err(); err != nil {
		return vfs.PathError(op, p, err)
	}
	return nil
}

// call runs an RPC that returns only an error.
func call[Req, Resp any](ctx context.Context, f *FS, op, p string, rpc func(context.Context, Req, ...grpc.CallOption) (Resp, error), req Req) error {
	if err := f.begin(ctx, op, p); err != nil {
		return err
	}
	_, err := rpc(ctx, req)
	return pb.FromStatus(err)
}

// Stat implements vfs.FS.
func (f *FS) Stat(ctx context.Context, p string) (vfs.Entry, error) {
	if err := f.begin(ctx, "stat", p); err != nil {
		return vfs.Entry{}, err
	}
	resp, err := f.c.Stat(ctx, &pb.StatRequest{Site: f.site, Path: p})
	if err != nil {
		return vfs.Entry{}, pb.FromStatus(err)
	}
	return pb.GoEntry(resp.GetEntry()), nil
}

// List implements vfs.FS.
func (f *FS) List(ctx context.Context, p string) iter.Seq2[vfs.Entry, error] {
	return func(yield func(vfs.Entry, error) bool) {
		if err := f.begin(ctx, "list", p); err != nil {
			yield(vfs.Entry{}, err)
			return
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stream, err := f.c.List(ctx, &pb.ListRequest{Site: f.site, Path: p})
		if err != nil {
			yield(vfs.Entry{}, pb.FromStatus(err))
			return
		}
		for {
			resp, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				yield(vfs.Entry{}, pb.FromStatus(err))
				return
			}
			for _, e := range resp.GetEntries() {
				if err := ctx.Err(); err != nil {
					yield(vfs.Entry{}, vfs.PathError("list", p, err))
					return
				}
				if !yield(pb.GoEntry(e), nil) {
					return
				}
			}
		}
	}
}

// Open implements vfs.FS.
func (f *FS) Open(ctx context.Context, p string, opts vfs.OpenOptions) (vfs.Reader, error) {
	if err := f.begin(ctx, "open", p); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	stream, err := f.c.Open(ctx, &pb.OpenRequest{
		Site: f.site, Path: p, Offset: opts.Offset, Length: opts.Length, Extra: opts.Extra, Secrets: pb.Secrets(opts.Secrets),
	})
	if err == nil {
		_, err = stream.Recv() // the open's outcome
	}
	if err != nil {
		cancel()
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, pb.FromStatus(err)
	}
	return &reader{stream: stream, cancel: cancel}, nil
}

type reader struct {
	stream grpc.ServerStreamingClient[pb.OpenResponse]
	cancel context.CancelFunc
	buf    []byte
	err    error
	closed bool
}

func (r *reader) Read(b []byte) (int, error) {
	if r.closed {
		return 0, vfs.ErrClosed
	}
	for len(r.buf) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		resp, err := r.stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				r.err = io.EOF
			} else {
				r.err = pb.FromStatus(err)
			}
			continue
		}
		r.buf = resp.GetData()
	}
	n := copy(b, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *reader) Close() error {
	r.cancel()
	r.closed = true
	r.buf = nil
	return nil
}

// Create implements vfs.FS.
func (f *FS) Create(ctx context.Context, p string, opts vfs.CreateOptions) (vfs.Writer, error) {
	if err := f.begin(ctx, "create", p); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	stream, err := f.c.Create(ctx)
	if err == nil {
		err = stream.Send(&pb.CreateRequest{Msg: &pb.CreateRequest_Start{Start: &pb.CreateStart{
			Site: f.site, Path: p, Offset: opts.Offset, Exclusive: opts.Exclusive, Size: opts.Size,
			ModTime: pb.Time(opts.ModTime), Mode: uint32(opts.Mode), Extra: opts.Extra, Secrets: pb.Secrets(opts.Secrets),
		}}})
	}
	if err == nil || errors.Is(err, io.EOF) {
		_, err = stream.Recv() // the create's outcome
	}
	if err != nil {
		cancel()
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, pb.FromStatus(err)
	}
	return &writer{stream: stream, cancel: cancel}, nil
}

type writer struct {
	stream grpc.BidiStreamingClient[pb.CreateRequest, pb.CreateResponse]
	cancel context.CancelFunc
	done   bool
	err    error
}

// fail ends the write after a send failed, returning the server's error.
func (w *writer) fail(err error) error {
	if errors.Is(err, io.EOF) {
		// The server ended the stream; its status says why.
		_, err = w.stream.Recv()
		if err == nil || errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
	}
	w.err = pb.FromStatus(err)
	w.done = true
	w.cancel()
	return w.err
}

func (w *writer) Write(b []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	if w.done {
		return 0, vfs.ErrClosed
	}
	var n int
	for len(b) > 0 {
		c := b[:min(len(b), chunkSize)]
		if err := w.stream.Send(&pb.CreateRequest{Msg: &pb.CreateRequest_Data{Data: c}}); err != nil {
			return n, w.fail(err)
		}
		n += len(c)
		b = b[len(c):]
	}
	return n, nil
}

// finish sends the last message and waits for the server to act on it.
func (w *writer) finish(msg *pb.CreateRequest) error {
	if w.done {
		return nil
	}
	if err := w.stream.Send(msg); err != nil {
		return w.fail(err)
	}
	_, err := w.stream.Recv()
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	w.done = true
	w.cancel()
	return pb.FromStatus(err)
}

func (w *writer) Close() error {
	if w.err != nil {
		return w.err
	}
	return w.finish(&pb.CreateRequest{Msg: &pb.CreateRequest_Commit{Commit: true}})
}

func (w *writer) Abort() error {
	if w.err != nil {
		return nil
	}
	return w.finish(&pb.CreateRequest{Msg: &pb.CreateRequest_Abort{Abort: true}})
}

// Mkdir implements vfs.FS.
func (f *FS) Mkdir(ctx context.Context, p string) error {
	return call(ctx, f, "mkdir", p, f.c.Mkdir, &pb.MkdirRequest{Site: f.site, Path: p})
}

// Remove implements vfs.FS.
func (f *FS) Remove(ctx context.Context, p string) error {
	return call(ctx, f, "remove", p, f.c.Remove, &pb.RemoveRequest{Site: f.site, Path: p})
}

// Rename implements vfs.Renamer.
func (f *FS) Rename(ctx context.Context, from, to string, opts vfs.RenameOptions) error {
	return call(ctx, f, "rename", from, f.c.Rename, &pb.RenameRequest{Site: f.site, From: from, To: to, Overwrite: opts.Overwrite})
}

// CanCopyFrom implements vfs.Copier: the source must be the same site on the same daemon.
func (f *FS) CanCopyFrom(src vfs.FS) bool {
	s, ok := src.(*FS)
	return ok && s.c == f.c && s.site == f.site
}

// CopyFrom implements vfs.Copier.
func (f *FS) CopyFrom(ctx context.Context, src vfs.FS, srcPath, dstPath string) error {
	if !f.CanCopyFrom(src) {
		return vfs.PathError("copy", dstPath, vfs.ErrNotSupported)
	}
	return call(ctx, f, "copy", dstPath, f.c.CopyFrom, &pb.CopyFromRequest{Site: f.site, SrcPath: srcPath, DstPath: dstPath})
}

// RemoveAll implements vfs.RemoveAller.
func (f *FS) RemoveAll(ctx context.Context, p string) error {
	return call(ctx, f, "removeall", p, f.c.RemoveAll, &pb.RemoveAllRequest{Site: f.site, Path: p})
}

// CanTrash implements vfs.Trasher.
func (f *FS) CanTrash(ctx context.Context, p string) (bool, error) {
	if err := f.begin(ctx, "trash", p); err != nil {
		return false, err
	}
	resp, err := f.c.CanTrash(ctx, &pb.CanTrashRequest{Site: f.site, Path: p})
	if err != nil {
		return false, pb.FromStatus(err)
	}
	return resp.GetOk(), nil
}

// Trash implements vfs.Trasher.
func (f *FS) Trash(ctx context.Context, p string) error {
	return call(ctx, f, "trash", p, f.c.Trash, &pb.TrashRequest{Site: f.site, Path: p})
}

// TrashInfo implements vfs.Trasher.
func (f *FS) TrashInfo() vfs.TrashInfo {
	t := f.desc.GetTrashInfo()
	return vfs.TrashInfo{Label: t.GetLabel(), Restorable: t.GetRestorable()}
}

// Chmod implements vfs.Chmoder.
func (f *FS) Chmod(ctx context.Context, p string, mode fs.FileMode) error {
	return call(ctx, f, "chmod", p, f.c.Chmod, &pb.ChmodRequest{Site: f.site, Path: p, Mode: uint32(mode)})
}

// Chown implements vfs.Chowner.
func (f *FS) Chown(ctx context.Context, p, owner, group string) error {
	return call(ctx, f, "chown", p, f.c.Chown, &pb.ChownRequest{Site: f.site, Path: p, Owner: owner, Group: group})
}

// Chtimes implements vfs.Chtimeser.
func (f *FS) Chtimes(ctx context.Context, p string, mtime time.Time) error {
	return call(ctx, f, "chtimes", p, f.c.Chtimes, &pb.ChtimesRequest{Site: f.site, Path: p, Mtime: pb.Time(mtime)})
}

// Symlink implements vfs.Symlinker.
func (f *FS) Symlink(ctx context.Context, target, link string) error {
	return call(ctx, f, "symlink", link, f.c.Symlink, &pb.SymlinkRequest{Site: f.site, Target: target, Link: link})
}

// Readlink implements vfs.Readlinker.
func (f *FS) Readlink(ctx context.Context, p string) (string, error) {
	if err := f.begin(ctx, "readlink", p); err != nil {
		return "", err
	}
	resp, err := f.c.Readlink(ctx, &pb.ReadlinkRequest{Site: f.site, Path: p})
	if err != nil {
		return "", pb.FromStatus(err)
	}
	return resp.GetTarget(), nil
}

// Usage implements vfs.Usager.
func (f *FS) Usage(ctx context.Context, p string) (vfs.Usage, error) {
	if err := f.begin(ctx, "usage", p); err != nil {
		return vfs.Usage{}, err
	}
	resp, err := f.c.Usage(ctx, &pb.UsageRequest{Site: f.site, Path: p})
	if err != nil {
		return vfs.Usage{}, pb.FromStatus(err)
	}
	return vfs.Usage{Total: resp.GetTotal(), Free: resp.GetFree(), Avail: resp.GetAvail()}, nil
}

// HashAlgos implements vfs.Hasher.
func (f *FS) HashAlgos() []vfs.HashAlgo {
	var out []vfs.HashAlgo
	for _, a := range f.desc.GetHashAlgos() {
		out = append(out, vfs.HashAlgo(a))
	}
	return out
}

// HashCost implements vfs.Hasher.
func (f *FS) HashCost() vfs.HashCost { return pb.GoHashCost(f.desc.GetHashCost()) }

// Hash implements vfs.Hasher.
func (f *FS) Hash(ctx context.Context, p string, algo vfs.HashAlgo) ([]byte, error) {
	if err := f.begin(ctx, "hash", p); err != nil {
		return nil, err
	}
	resp, err := f.c.Hash(ctx, &pb.HashRequest{Site: f.site, Path: p, Algo: string(algo)})
	if err != nil {
		return nil, pb.FromStatus(err)
	}
	return resp.GetSum(), nil
}

// Actions implements action.Actioner.
func (f *FS) Actions() []action.Spec {
	var out []action.Spec
	for _, s := range f.desc.GetActions() {
		out = append(out, pb.GoActionSpec(s))
	}
	return out
}

// Applies implements action.Actioner.
func (f *FS) Applies(id string, sel []vfs.Entry) bool {
	req := &pb.AppliesRequest{Site: f.site, Id: id}
	for _, e := range sel {
		req.Selection = append(req.Selection, pb.FromEntry(e))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := f.c.Applies(ctx, req)
	return err == nil && resp.GetApplies()
}

// RunAction implements action.Actioner. A download in the result carries a handle to the
// source the daemon keeps, which a job spec passes back.
func (f *FS) RunAction(ctx context.Context, req action.Request, progress action.ProgressFunc) (action.Result, error) {
	if err := f.begin(ctx, "action", req.Dir); err != nil {
		return action.Result{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := f.c.RunAction(ctx, &pb.RunActionRequest{Site: f.site, Request: pb.FromActionRequest(req)})
	if err != nil {
		return action.Result{}, pb.FromStatus(err)
	}
	for {
		resp, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return action.Result{}, pb.FromStatus(err)
		}
		switch m := resp.GetMsg().(type) {
		case *pb.RunActionResponse_Progress:
			progress.Report(action.Progress{Message: m.Progress.GetMessage(), Done: m.Progress.GetDone(), Total: m.Progress.GetTotal()})
		case *pb.RunActionResponse_Result:
			return pb.GoActionResult(m.Result), nil
		}
	}
}
