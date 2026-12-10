package server

import (
	"context"
	"fmt"
	"strings"

	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/rpc/conv"
	"samuelks.com/switchyard/internal/rpc/pb"
	"samuelks.com/switchyard/internal/vfs"
)

type engineService struct {
	pb.UnimplementedEngineServiceServer
	s *Server
}

func (e engineService) Submit(ctx context.Context, req *pb.SubmitRequest) (*pb.SubmitResponse, error) {
	spec := conv.GoSpec(req.GetSpec())
	if d := spec.Download; d != nil {
		// A handle names a source an action on this daemon returned; a client that ran
		// the action itself sends the source.
		h, isHandle := strings.CutPrefix(d.URL.Reveal(), pb.HandlePrefix)
		src, ok := e.s.lookupDownload(h)
		if !isHandle {
			src, ok = *d, true
		}
		if !ok {
			return nil, pb.ToStatus(fmt.Errorf("unknown or expired download: %w", vfs.ErrInvalid))
		}
		d.URL, d.Headers = src.URL, src.Headers
	}
	id, err := e.s.engine.Submit(ctx, spec)
	if err != nil {
		return nil, pb.ToStatus(err)
	}
	return &pb.SubmitResponse{Id: string(id)}, nil
}

func (e engineService) Jobs(ctx context.Context, _ *pb.JobsRequest) (*pb.JobsResponse, error) {
	jobs, err := e.s.engine.Jobs(ctx)
	if err != nil {
		return nil, pb.ToStatus(err)
	}
	out := &pb.JobsResponse{}
	for _, j := range jobs {
		out.Jobs = append(out.Jobs, conv.FromJobState(j))
	}
	return out, nil
}

func (e engineService) Job(ctx context.Context, req *pb.JobRequest) (*pb.JobResponse, error) {
	j, err := e.s.engine.Job(ctx, engine.JobID(req.GetId()))
	if err != nil {
		return nil, pb.ToStatus(err)
	}
	return &pb.JobResponse{Job: conv.FromJobState(j)}, nil
}

func (e engineService) Control(ctx context.Context, req *pb.ControlRequest) (*pb.ControlResponse, error) {
	if err := e.s.engine.Control(ctx, engine.JobID(req.GetId()), conv.GoJobOp(req.GetOp())); err != nil {
		return nil, pb.ToStatus(err)
	}
	return &pb.ControlResponse{}, nil
}

func (e engineService) Subscribe(req *pb.SubscribeRequest, stream pb.EngineService_SubscribeServer) error {
	ctx := stream.Context()
	filter := conv.GoFilter(req.GetFilter())
	for ev, err := range e.s.engine.Subscribe(ctx, filter) {
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return pb.ToStatus(err)
		}
		if err := stream.Send(&pb.SubscribeResponse{Event: conv.FromEvent(ev)}); err != nil {
			return err
		}
	}
	return nil
}

func (e engineService) ListDir(req *pb.ListDirRequest, stream pb.EngineService_ListDirServer) error {
	ctx := stream.Context()
	trigger := engine.ListTrigger(max(int(req.GetTrigger())-1, 0))
	l, err := e.s.engine.List(ctx, pb.GoLocation(req.GetDir()), engine.ListOptions{Trigger: trigger, Since: req.GetSince()})
	if err != nil {
		return pb.ToStatus(err)
	}
	resp := &pb.ListDirResponse{
		Version: l.Version, Fetched: pb.Time(l.Fetched), Cached: l.Cached, Revalidating: l.Revalidating, Unchanged: l.Unchanged,
	}
	for _, ent := range l.Entries {
		resp.Entries = append(resp.Entries, pb.FromEntry(ent))
		if len(resp.Entries) == listBatch {
			if err := stream.Send(resp); err != nil {
				return err
			}
			resp = &pb.ListDirResponse{}
		}
	}
	if len(resp.Entries) > 0 || len(l.Entries) == 0 {
		return stream.Send(resp)
	}
	return nil
}

func (e engineService) AnswerPrompt(ctx context.Context, req *pb.AnswerPromptRequest) (*pb.AnswerPromptResponse, error) {
	if err := e.s.engine.AnswerPrompt(ctx, engine.PromptID(req.GetId()), conv.GoAnswer(req.GetAnswer())); err != nil {
		return nil, pb.ToStatus(err)
	}
	return &pb.AnswerPromptResponse{}, nil
}
