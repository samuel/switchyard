// Package conv converts engine types to and from their protocol messages.
package conv

import (
	"maps"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"

	"samuelks.com/switchyard/internal/rpc/pb"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs/registry"
)

func init() {
	pb.RegisterError(pb.ErrorKind_ERROR_KIND_UNKNOWN_JOB, transfer.ErrUnknownJob, codes.NotFound)
	pb.RegisterError(pb.ErrorKind_ERROR_KIND_NEEDS_INPUT, transfer.ErrNeedsInput, codes.FailedPrecondition)
	pb.RegisterError(pb.ErrorKind_ERROR_KIND_NO_ANSWER, registry.ErrNoAnswer, codes.FailedPrecondition)
	pb.RegisterError(pb.ErrorKind_ERROR_KIND_ENGINE_CLOSED, transfer.ErrClosed, codes.Unavailable)
}

// FromSpec converts a job spec. Secrets are included only when reveal is set, for a
// request; job states never carry them.
func FromSpec(s transfer.Spec, reveal bool) *pb.JobSpec {
	out := &pb.JobSpec{
		Kind: pb.JobKind(s.Kind + 1), Dest: pb.FromLocation(s.Dest), DestName: s.DestName,
		Conflict: pb.ConflictPolicy(s.Conflict + 1), Symlinks: pb.SymlinkMode(s.Symlinks + 1),
		Filters: &pb.Filters{
			Include: s.Filters.Include, Exclude: s.Filters.Exclude, SkipHidden: s.Filters.SkipHidden,
			MaxDepth: int32(s.Filters.MaxDepth), //nolint:gosec // small counts
		},
		DeleteMode: pb.DeleteMode(s.DeleteMode + 1), TrashFallback: pb.TrashFallback(s.TrashFallback + 1),
		NoModTime: s.NoModTime, NoMode: s.NoMode, DownloadSite: s.DownloadSite, Options: maps.Clone(s.Options),
		Priority: int32(s.Priority), //nolint:gosec // small counts
	}
	for _, l := range s.Sources {
		out.Sources = append(out.Sources, pb.FromLocation(l))
	}
	if d := s.Download; d != nil {
		if reveal {
			out.Download = pb.FromDownloadSource(d)
		} else {
			out.Download = &pb.DownloadSource{Name: d.Name, Size: d.Size, Ranged: d.Ranged, RenewToken: d.RenewToken}
		}
	}
	if so := s.Sync; so != nil {
		out.Sync = &pb.SyncOptions{
			Compare: pb.CompareMode(so.Compare + 1), Mirror: so.Mirror, MaxDelete: int32(so.MaxDelete), //nolint:gosec // small counts
			AllowEmptySource: so.AllowEmptySource, DryRun: so.DryRun,
		}
	}
	if reveal {
		out.Secrets = pb.Secrets(s.Secrets)
	}
	return out
}

func enum[T ~int, P ~int32](v P) T { return T(max(int(v)-1, 0)) }

// GoSpec converts a job spec.
func GoSpec(s *pb.JobSpec) transfer.Spec {
	f := s.GetFilters()
	out := transfer.Spec{
		Kind: enum[transfer.JobKind](s.GetKind()), Dest: pb.GoLocation(s.GetDest()), DestName: s.GetDestName(),
		Conflict: enum[transfer.ConflictPolicy](s.GetConflict()), Symlinks: enum[transfer.SymlinkMode](s.GetSymlinks()),
		Filters: transfer.Filters{
			Include: f.GetInclude(), Exclude: f.GetExclude(), SkipHidden: f.GetSkipHidden(), MaxDepth: int(f.GetMaxDepth()),
		},
		DeleteMode: enum[transfer.DeleteMode](s.GetDeleteMode()), TrashFallback: enum[transfer.TrashFallback](s.GetTrashFallback()),
		NoModTime: s.GetNoModTime(), NoMode: s.GetNoMode(), Download: pb.GoDownloadSource(s.GetDownload()),
		DownloadSite: s.GetDownloadSite(), Options: s.GetOptions(), Secrets: pb.GoSecrets(s.GetSecrets()),
		Priority: int(s.GetPriority()),
	}
	for _, l := range s.GetSources() {
		out.Sources = append(out.Sources, pb.GoLocation(l))
	}
	if so := s.GetSync(); so != nil {
		out.Sync = &transfer.SyncOptions{
			Compare: enum[transfer.CompareMode](so.GetCompare()), Mirror: so.GetMirror(), MaxDelete: int(so.GetMaxDelete()),
			AllowEmptySource: so.GetAllowEmptySource(), DryRun: so.GetDryRun(),
		}
	}
	return out
}

func duration(d time.Duration) *durationpb.Duration {
	if d == 0 {
		return nil
	}
	return durationpb.New(d)
}

// FromJobState converts a job snapshot, without secrets.
func FromJobState(st transfer.JobState) *pb.JobState {
	p := st.Progress
	out := &pb.JobState{
		Id: string(st.ID), Spec: FromSpec(st.Spec, false), State: pb.JobStateKind(st.State + 1),
		Progress: &pb.Progress{
			Files: p.Files, FilesTotal: p.FilesTotal, Bytes: p.Bytes, BytesTotal: p.BytesTotal, Skipped: p.Skipped,
			Failed: p.Failed, Planning: p.Planning, Rate: p.Rate, Eta: duration(p.ETA),
		},
		ErrorCount: int32(st.ErrorCount), Err: st.Err, Input: st.Input, Resumable: st.Resumable, //nolint:gosec // small counts
		PlanTotal: int32(st.PlanTotal), Created: pb.Time(st.Created), Started: pb.Time(st.Started), //nolint:gosec // small counts
		Finished: pb.Time(st.Finished),
	}
	for _, c := range p.Current {
		out.Progress.Current = append(out.Progress.Current, &pb.CurrentTask{Id: uint64(c.ID), Op: c.Op, Path: c.Path, Bytes: c.Bytes, Size: c.Size})
	}
	for _, e := range st.Errors {
		out.Errors = append(out.Errors, &pb.TaskError{
			Op: e.Op, Path: e.Path, Err: e.Err, Attempts: int32(e.Attempts), Skipped: e.Skipped, Time: pb.Time(e.Time), //nolint:gosec // small counts
		})
	}
	for _, e := range st.Plan {
		out.Plan = append(out.Plan, &pb.PlanEntry{Op: e.Op, Path: e.Path, Size: e.Size})
	}
	return out
}

// GoJobState converts a job snapshot.
func GoJobState(st *pb.JobState) transfer.JobState {
	p := st.GetProgress()
	out := transfer.JobState{
		ID: transfer.JobID(st.GetId()), Spec: GoSpec(st.GetSpec()), State: enum[transfer.State](st.GetState()),
		Progress: transfer.Progress{
			Files: p.GetFiles(), FilesTotal: p.GetFilesTotal(), Bytes: p.GetBytes(), BytesTotal: p.GetBytesTotal(),
			Skipped: p.GetSkipped(), Failed: p.GetFailed(), Planning: p.GetPlanning(), Rate: p.GetRate(),
			ETA: p.GetEta().AsDuration(),
		},
		ErrorCount: int(st.GetErrorCount()), Err: st.GetErr(), Input: st.GetInput(), Resumable: st.GetResumable(),
		PlanTotal: int(st.GetPlanTotal()), Created: pb.GoTime(st.GetCreated()), Started: pb.GoTime(st.GetStarted()),
		Finished: pb.GoTime(st.GetFinished()),
	}
	for _, c := range p.GetCurrent() {
		out.Progress.Current = append(out.Progress.Current, transfer.CurrentTask{
			ID: transfer.TaskID(c.GetId()), Op: c.GetOp(), Path: c.GetPath(), Bytes: c.GetBytes(), Size: c.GetSize(),
		})
	}
	for _, e := range st.GetErrors() {
		out.Errors = append(out.Errors, transfer.TaskError{
			Op: e.GetOp(), Path: e.GetPath(), Err: e.GetErr(), Attempts: int(e.GetAttempts()), Skipped: e.GetSkipped(),
			Time: pb.GoTime(e.GetTime()),
		})
	}
	for _, e := range st.GetPlan() {
		out.Plan = append(out.Plan, transfer.PlanEntry{Op: e.GetOp(), Path: e.GetPath(), Size: e.GetSize()})
	}
	return out
}

// FromJobOp converts a control request.
func FromJobOp(op transfer.JobOp) *pb.JobOp {
	out := &pb.JobOp{
		Kind: pb.JobOpKind(op.Kind + 1), Task: uint64(op.Task), Priority: int32(op.Priority), //nolint:gosec // small counts
		Secrets: pb.Secrets(op.Secrets),
	}
	if op.Conflict != nil {
		c := pb.ConflictPolicy(*op.Conflict + 1)
		out.Conflict = &c
	}
	if op.TrashFallback != nil {
		f := pb.TrashFallback(*op.TrashFallback + 1)
		out.TrashFallback = &f
	}
	return out
}

// GoJobOp converts a control request.
func GoJobOp(op *pb.JobOp) transfer.JobOp {
	out := transfer.JobOp{
		Kind: enum[transfer.OpKind](op.GetKind()), Task: transfer.TaskID(op.GetTask()), Priority: int(op.GetPriority()),
		Secrets: pb.GoSecrets(op.GetSecrets()),
	}
	if op.Conflict != nil {
		c := enum[transfer.ConflictPolicy](op.GetConflict())
		out.Conflict = &c
	}
	if op.TrashFallback != nil {
		f := enum[transfer.TrashFallback](op.GetTrashFallback())
		out.TrashFallback = &f
	}
	return out
}

// FromFilter converts an event filter.
func FromFilter(f transfer.EventFilter) *pb.EventFilter {
	out := &pb.EventFilter{Prompts: f.Prompts, NoJobs: f.NoJobs, NoJobPrompts: f.NoJobPrompts}
	for _, id := range f.Jobs {
		out.Jobs = append(out.Jobs, string(id))
	}
	for _, d := range f.Dirs {
		out.Dirs = append(out.Dirs, pb.FromLocation(d))
	}
	return out
}

// GoFilter converts an event filter.
func GoFilter(f *pb.EventFilter) transfer.EventFilter {
	out := transfer.EventFilter{Prompts: f.GetPrompts(), NoJobs: f.GetNoJobs(), NoJobPrompts: f.GetNoJobPrompts()}
	for _, id := range f.GetJobs() {
		out.Jobs = append(out.Jobs, transfer.JobID(id))
	}
	for _, d := range f.GetDirs() {
		out.Dirs = append(out.Dirs, pb.GoLocation(d))
	}
	return out
}

// FromEvent converts an event.
func FromEvent(ev transfer.Event) *pb.Event {
	out := &pb.Event{PromptClosed: string(ev.PromptClosed), Ready: ev.Ready}
	if ev.Job != nil {
		out.Job = FromJobState(*ev.Job)
	}
	if p := ev.Prompt; p != nil {
		q := p.Prompt
		out.Prompt = &pb.PromptRequest{Id: string(p.ID), Job: string(p.Job), Prompt: &pb.Prompt{
			Key: q.Key, Kind: pb.PromptKind(q.Kind + 1), Title: q.Title, Message: q.Message, Choices: q.Choices,
			Default: q.Default, AllowApplyToAll: q.AllowApplyToAll,
		}}
	}
	if ev.DirChanged != nil {
		out.DirChanged = pb.FromLocation(*ev.DirChanged)
		out.DirDelta = fromDelta(ev.DirDelta)
	}
	return out
}

// maxDeltaChanges caps a delta sent in one event; a larger one goes without it and the
// subscriber lists the directory again, in a stream that can be any size.
const maxDeltaChanges = 2000

func fromDelta(d *transfer.DirDelta) *pb.DirDelta {
	if d == nil || len(d.Upserts)+len(d.Removes) > maxDeltaChanges {
		return nil
	}
	out := &pb.DirDelta{From: d.From, To: d.To, Removes: d.Removes, Fetched: pb.Time(d.Fetched)}
	for _, e := range d.Upserts {
		out.Upserts = append(out.Upserts, pb.FromEntry(e))
	}
	return out
}

func goDelta(d *pb.DirDelta) *transfer.DirDelta {
	if d == nil {
		return nil
	}
	out := &transfer.DirDelta{From: d.GetFrom(), To: d.GetTo(), Removes: d.GetRemoves(), Fetched: pb.GoTime(d.GetFetched())}
	for _, e := range d.GetUpserts() {
		out.Upserts = append(out.Upserts, pb.GoEntry(e))
	}
	return out
}

// GoEvent converts an event.
func GoEvent(ev *pb.Event) transfer.Event {
	out := transfer.Event{PromptClosed: transfer.PromptID(ev.GetPromptClosed()), Ready: ev.GetReady()}
	if ev.Job != nil {
		st := GoJobState(ev.Job)
		out.Job = &st
	}
	if p := ev.GetPrompt(); p != nil {
		q := p.GetPrompt()
		out.Prompt = &transfer.PromptRequest{ID: transfer.PromptID(p.GetId()), Job: transfer.JobID(p.GetJob()), Prompt: registry.Prompt{
			Key: q.GetKey(), Kind: enum[registry.PromptKind](q.GetKind()), Title: q.GetTitle(), Message: q.GetMessage(),
			Choices: q.GetChoices(), Default: q.GetDefault(), AllowApplyToAll: q.GetAllowApplyToAll(),
		}}
	}
	if ev.DirChanged != nil {
		l := pb.GoLocation(ev.DirChanged)
		out.DirChanged = &l
		out.DirDelta = goDelta(ev.GetDirDelta())
	}
	return out
}

// FromAnswer converts a prompt answer, revealing a secret answer for the request.
func FromAnswer(a registry.Answer) *pb.Answer {
	return &pb.Answer{Yes: a.Yes, Choice: a.Choice, Text: a.Text, Secret: a.Secret.Reveal(), ApplyToAll: a.ApplyToAll}
}

// GoAnswer converts a prompt answer.
func GoAnswer(a *pb.Answer) registry.Answer {
	ans := registry.Answer{Yes: a.GetYes(), Choice: a.GetChoice(), Text: a.GetText(), ApplyToAll: a.GetApplyToAll()}
	if a.GetSecret() != "" {
		ans.Secret = secret.New(a.GetSecret())
	}
	return ans
}
