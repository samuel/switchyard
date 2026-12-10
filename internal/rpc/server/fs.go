package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/rpc/pb"
	"samuelks.com/switchyard/internal/vfs"
)

// chunkSize is the most file data or entries per stream message.
const (
	chunkSize = 256 << 10
	listBatch = 256
)

type fsService struct {
	pb.UnimplementedFileSystemServiceServer
	s *Server
}

func (f fsService) fs(ctx context.Context, site string) (vfs.FS, error) {
	fsys, err := f.s.engine.FS(ctx, site)
	return fsys, pb.ToStatus(err)
}

// capability returns site's backend as T, or an ErrNotSupported status.
func capability[T any](ctx context.Context, f fsService, site, op, p string) (T, error) {
	var zero T
	fsys, err := f.fs(ctx, site)
	if err != nil {
		return zero, err
	}
	c, ok := vfs.As[T](fsys)
	if !ok {
		return zero, pb.ToStatus(vfs.PathError(op, p, vfs.ErrNotSupported))
	}
	return c, nil
}

func (f fsService) Describe(ctx context.Context, req *pb.DescribeRequest) (*pb.DescribeResponse, error) {
	fsys, err := f.fs(ctx, req.GetSite())
	if err != nil {
		return nil, err
	}
	out := &pb.DescribeResponse{Info: pb.FromInfo(fsys.Info()), HashCost: pb.FromHashCost(vfs.CostRead)}
	for _, name := range action.CapabilityNames() {
		if action.Supports(fsys, name) {
			out.Capabilities = append(out.Capabilities, name)
		}
	}
	if h, ok := vfs.As[vfs.Hasher](fsys); ok {
		for _, a := range h.HashAlgos() {
			out.HashAlgos = append(out.HashAlgos, string(a))
		}
		out.HashCost = pb.FromHashCost(h.HashCost())
	}
	if t, ok := vfs.As[vfs.Trasher](fsys); ok {
		ti := t.TrashInfo()
		out.TrashInfo = &pb.TrashInfo{Label: ti.Label, Restorable: ti.Restorable}
	}
	if a, ok := vfs.As[action.Actioner](fsys); ok {
		for _, spec := range a.Actions() {
			out.Actions = append(out.Actions, pb.FromActionSpec(spec))
		}
	}
	return out, nil
}

func (f fsService) Stat(ctx context.Context, req *pb.StatRequest) (*pb.StatResponse, error) {
	fsys, err := f.fs(ctx, req.GetSite())
	if err != nil {
		return nil, err
	}
	e, err := fsys.Stat(ctx, req.GetPath())
	if err != nil {
		return nil, pb.ToStatus(err)
	}
	return &pb.StatResponse{Entry: pb.FromEntry(e)}, nil
}

func (f fsService) List(req *pb.ListRequest, stream pb.FileSystemService_ListServer) error {
	ctx := stream.Context()
	fsys, err := f.fs(ctx, req.GetSite())
	if err != nil {
		return err
	}
	var batch []*pb.Entry
	for e, err := range fsys.List(ctx, req.GetPath()) {
		if err != nil {
			// Entries already listed go first, as the iterator yielded them.
			if len(batch) > 0 {
				if serr := stream.Send(&pb.ListResponse{Entries: batch}); serr != nil {
					return serr
				}
			}
			return pb.ToStatus(err)
		}
		batch = append(batch, pb.FromEntry(e))
		if len(batch) == listBatch {
			if err := stream.Send(&pb.ListResponse{Entries: batch}); err != nil {
				return err
			}
			batch = nil
		}
	}
	if len(batch) > 0 {
		return stream.Send(&pb.ListResponse{Entries: batch})
	}
	return nil
}

func (f fsService) Open(req *pb.OpenRequest, stream pb.FileSystemService_OpenServer) error {
	ctx := stream.Context()
	fsys, err := f.fs(ctx, req.GetSite())
	if err != nil {
		return err
	}
	r, err := fsys.Open(ctx, req.GetPath(), vfs.OpenOptions{
		Offset: req.GetOffset(), Length: req.GetLength(), Extra: req.GetExtra(), Secrets: pb.GoSecrets(req.GetSecrets()),
	})
	if err != nil {
		return pb.ToStatus(err)
	}
	defer r.Close()
	if err := stream.Send(&pb.OpenResponse{}); err != nil {
		return err
	}
	buf := make([]byte, chunkSize)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if serr := stream.Send(&pb.OpenResponse{Data: buf[:n]}); serr != nil {
				return serr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return pb.ToStatus(err)
		}
	}
}

func (f fsService) Create(stream pb.FileSystemService_CreateServer) error {
	ctx := stream.Context()
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return pb.ToStatus(fmt.Errorf("create: first message must start the write: %w", vfs.ErrInvalid))
	}
	fsys, err := f.fs(ctx, start.GetSite())
	if err != nil {
		return err
	}
	w, err := fsys.Create(ctx, start.GetPath(), vfs.CreateOptions{
		Offset: start.GetOffset(), Exclusive: start.GetExclusive(), Size: start.GetSize(),
		ModTime: pb.GoTime(start.GetModTime()), Mode: fs.FileMode(start.GetMode()),
		Extra: start.GetExtra(), Secrets: pb.GoSecrets(start.GetSecrets()),
	})
	if err != nil {
		return pb.ToStatus(err)
	}
	done := false
	defer func() {
		if !done {
			w.Abort() //nolint:errcheck // the stream already failed
		}
	}()
	if err := stream.Send(&pb.CreateResponse{}); err != nil {
		return err
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			return err // includes io.EOF: a stream that ends without commit aborts
		}
		switch m := msg.GetMsg().(type) {
		case *pb.CreateRequest_Data:
			if _, err := w.Write(m.Data); err != nil {
				return pb.ToStatus(err)
			}
		case *pb.CreateRequest_Commit:
			done = true
			if err := w.Close(); err != nil {
				return pb.ToStatus(err)
			}
			return stream.Send(&pb.CreateResponse{})
		case *pb.CreateRequest_Abort:
			done = true
			if err := w.Abort(); err != nil {
				return pb.ToStatus(err)
			}
			return stream.Send(&pb.CreateResponse{})
		default:
			return pb.ToStatus(fmt.Errorf("create: unexpected message: %w", vfs.ErrInvalid))
		}
	}
}

func (f fsService) Mkdir(ctx context.Context, req *pb.MkdirRequest) (*pb.MkdirResponse, error) {
	fsys, err := f.fs(ctx, req.GetSite())
	if err != nil {
		return nil, err
	}
	return &pb.MkdirResponse{}, pb.ToStatus(fsys.Mkdir(ctx, req.GetPath()))
}

func (f fsService) Remove(ctx context.Context, req *pb.RemoveRequest) (*pb.RemoveResponse, error) {
	fsys, err := f.fs(ctx, req.GetSite())
	if err != nil {
		return nil, err
	}
	return &pb.RemoveResponse{}, pb.ToStatus(fsys.Remove(ctx, req.GetPath()))
}

func (f fsService) Rename(ctx context.Context, req *pb.RenameRequest) (*pb.RenameResponse, error) {
	r, err := capability[vfs.Renamer](ctx, f, req.GetSite(), "rename", req.GetFrom())
	if err != nil {
		return nil, err
	}
	return &pb.RenameResponse{}, pb.ToStatus(r.Rename(ctx, req.GetFrom(), req.GetTo(), vfs.RenameOptions{Overwrite: req.GetOverwrite()}))
}

func (f fsService) CopyFrom(ctx context.Context, req *pb.CopyFromRequest) (*pb.CopyFromResponse, error) {
	fsys, err := f.fs(ctx, req.GetSite())
	if err != nil {
		return nil, err
	}
	c, ok := vfs.As[vfs.Copier](fsys)
	if !ok || !c.CanCopyFrom(fsys) {
		return nil, pb.ToStatus(vfs.PathError("copy", req.GetDstPath(), vfs.ErrNotSupported))
	}
	return &pb.CopyFromResponse{}, pb.ToStatus(c.CopyFrom(ctx, fsys, req.GetSrcPath(), req.GetDstPath()))
}

func (f fsService) RemoveAll(ctx context.Context, req *pb.RemoveAllRequest) (*pb.RemoveAllResponse, error) {
	fsys, err := f.fs(ctx, req.GetSite())
	if err != nil {
		return nil, err
	}
	return &pb.RemoveAllResponse{}, pb.ToStatus(vfs.RemoveAll(ctx, fsys, req.GetPath()))
}

func (f fsService) CanTrash(ctx context.Context, req *pb.CanTrashRequest) (*pb.CanTrashResponse, error) {
	t, err := capability[vfs.Trasher](ctx, f, req.GetSite(), "trash", req.GetPath())
	if err != nil {
		return nil, err
	}
	ok, err := t.CanTrash(ctx, req.GetPath())
	if err != nil {
		return nil, pb.ToStatus(err)
	}
	return &pb.CanTrashResponse{Ok: ok}, nil
}

func (f fsService) Trash(ctx context.Context, req *pb.TrashRequest) (*pb.TrashResponse, error) {
	t, err := capability[vfs.Trasher](ctx, f, req.GetSite(), "trash", req.GetPath())
	if err != nil {
		return nil, err
	}
	return &pb.TrashResponse{}, pb.ToStatus(t.Trash(ctx, req.GetPath()))
}

func (f fsService) Chmod(ctx context.Context, req *pb.ChmodRequest) (*pb.ChmodResponse, error) {
	c, err := capability[vfs.Chmoder](ctx, f, req.GetSite(), "chmod", req.GetPath())
	if err != nil {
		return nil, err
	}
	return &pb.ChmodResponse{}, pb.ToStatus(c.Chmod(ctx, req.GetPath(), fs.FileMode(req.GetMode())))
}

func (f fsService) Chown(ctx context.Context, req *pb.ChownRequest) (*pb.ChownResponse, error) {
	c, err := capability[vfs.Chowner](ctx, f, req.GetSite(), "chown", req.GetPath())
	if err != nil {
		return nil, err
	}
	return &pb.ChownResponse{}, pb.ToStatus(c.Chown(ctx, req.GetPath(), req.GetOwner(), req.GetGroup()))
}

func (f fsService) Chtimes(ctx context.Context, req *pb.ChtimesRequest) (*pb.ChtimesResponse, error) {
	c, err := capability[vfs.Chtimeser](ctx, f, req.GetSite(), "chtimes", req.GetPath())
	if err != nil {
		return nil, err
	}
	return &pb.ChtimesResponse{}, pb.ToStatus(c.Chtimes(ctx, req.GetPath(), pb.GoTime(req.GetMtime())))
}

func (f fsService) Symlink(ctx context.Context, req *pb.SymlinkRequest) (*pb.SymlinkResponse, error) {
	s, err := capability[vfs.Symlinker](ctx, f, req.GetSite(), "symlink", req.GetLink())
	if err != nil {
		return nil, err
	}
	return &pb.SymlinkResponse{}, pb.ToStatus(s.Symlink(ctx, req.GetTarget(), req.GetLink()))
}

func (f fsService) Readlink(ctx context.Context, req *pb.ReadlinkRequest) (*pb.ReadlinkResponse, error) {
	r, err := capability[vfs.Readlinker](ctx, f, req.GetSite(), "readlink", req.GetPath())
	if err != nil {
		return nil, err
	}
	target, err := r.Readlink(ctx, req.GetPath())
	if err != nil {
		return nil, pb.ToStatus(err)
	}
	return &pb.ReadlinkResponse{Target: target}, nil
}

func (f fsService) Usage(ctx context.Context, req *pb.UsageRequest) (*pb.UsageResponse, error) {
	u, err := capability[vfs.Usager](ctx, f, req.GetSite(), "usage", req.GetPath())
	if err != nil {
		return nil, err
	}
	got, err := u.Usage(ctx, req.GetPath())
	if err != nil {
		return nil, pb.ToStatus(err)
	}
	return &pb.UsageResponse{Total: got.Total, Free: got.Free, Avail: got.Avail}, nil
}

func (f fsService) Hash(ctx context.Context, req *pb.HashRequest) (*pb.HashResponse, error) {
	h, err := capability[vfs.Hasher](ctx, f, req.GetSite(), "hash", req.GetPath())
	if err != nil {
		return nil, err
	}
	sum, err := h.Hash(ctx, req.GetPath(), vfs.HashAlgo(req.GetAlgo()))
	if err != nil {
		return nil, pb.ToStatus(err)
	}
	return &pb.HashResponse{Sum: sum}, nil
}

func (f fsService) Applies(ctx context.Context, req *pb.AppliesRequest) (*pb.AppliesResponse, error) {
	a, err := capability[action.Actioner](ctx, f, req.GetSite(), "action", "")
	if err != nil {
		return nil, err
	}
	sel := make([]vfs.Entry, len(req.GetSelection()))
	for i, e := range req.GetSelection() {
		sel[i] = pb.GoEntry(e)
	}
	return &pb.AppliesResponse{Applies: a.Applies(req.GetId(), sel)}, nil
}

func (f fsService) RunAction(req *pb.RunActionRequest, stream pb.FileSystemService_RunActionServer) error {
	ctx := stream.Context()
	ar := pb.GoActionRequest(req.GetRequest())
	a, err := capability[action.Actioner](ctx, f, req.GetSite(), "action", ar.Dir)
	if err != nil {
		return err
	}
	// Progress calls are serialized, so sends don't overlap; a failed send ends the
	// action through the stream's context.
	res, err := a.RunAction(ctx, ar, func(p action.Progress) {
		stream.Send(&pb.RunActionResponse{Msg: &pb.RunActionResponse_Progress{ //nolint:errcheck // see above
			Progress: &pb.ActionProgress{Message: p.Message, Done: p.Done, Total: p.Total},
		}})
	})
	if err != nil {
		return pb.ToStatus(err)
	}
	var handle string
	if res.Download != nil {
		handle = f.s.addDownload(*res.Download)
	}
	return stream.Send(&pb.RunActionResponse{Msg: &pb.RunActionResponse_Result{Result: pb.FromActionResult(res, handle)}})
}
