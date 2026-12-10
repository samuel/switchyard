package transfer

import (
	"maps"
	"slices"
	"time"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// Store persists jobs so they survive the engine stopping. Jobs of a runner without a
// Store are ephemeral. Implementations must be safe for concurrent use.
type Store interface {
	// NextSeq allocates a job sequence number, unique among the store's jobs.
	NextSeq() (uint64, error)
	// LoadJobs returns the stored jobs this runner may manage: its own, and those left
	// by processes that have exited. Jobs of other live processes are left out.
	LoadJobs() ([]JobRecord, error)
	// SaveJob inserts or replaces a job.
	SaveJob(rec JobRecord) error
	// LoadTasks returns a job's task records.
	LoadTasks(id JobID) ([]TaskRecord, error)
	// SaveTask inserts or replaces a task record.
	SaveTask(id JobID, rec TaskRecord) error
	// DeleteTasks removes a job's task records.
	DeleteTasks(id JobID) error
}

// JobRecord is what a Store keeps of a job. It never holds secret values: Spec.Secrets
// is empty (SecretKeys names what was there) and Spec.Download has no URL or headers.
type JobRecord struct {
	ID         JobID
	Seq        uint64
	Spec       Spec
	SecretKeys []string // keys of Spec.Secrets, which must be supplied again on resume
	State      State
	Priority   int
	// Answers are "apply to all" prompt answers, kept so a resumed job doesn't ask again.
	Answers    map[string]registry.Answer
	Progress   Progress
	Errors     []TaskError
	ErrorCount int
	Err        string
	Input      string // what a NeedsInput job is waiting for
	Created    time.Time
	Started    time.Time
	Finished   time.Time
}

// TaskKey identifies a planned task across runs: the destination is the planned path,
// before conflict resolution, so replanning finds the record again.
type TaskKey struct {
	Op      string
	SrcSite string
	SrcPath string
	DstPath string
}

// TaskRecordState is a task record's state.
type TaskRecordState int

// Task record states.
const (
	RecordRunning TaskRecordState = iota // started; its effect may be partly or wholly done
	RecordDone
	RecordSkipped
	RecordFailed
)

// TaskRecord is what a Store keeps of a task that started.
type TaskRecord struct {
	Key   TaskKey
	State TaskRecordState
	// Action and Resolved record the conflict decision ("write", "overwrite", or
	// "continue", and the path it writes), made once and replayed as is.
	Action   string
	Resolved string
	Partial  string // the partial file on the destination site, if any
	Err      string
}

// sanitize returns spec without secret values, and the keys of the secrets removed.
func sanitize(spec Spec) (Spec, []string) {
	keys := slices.Sorted(maps.Keys(spec.Secrets))
	spec.Secrets = nil
	if spec.Download != nil {
		d := spec.Download
		spec.Download = &action.DownloadSource{Name: d.Name, Size: d.Size, Ranged: d.Ranged, RenewToken: d.RenewToken}
	}
	spec.Sources = slices.Clone(spec.Sources)
	return spec, keys
}

// cleanAnswers drops secret answers, which are never stored.
func cleanAnswers(in map[string]registry.Answer) map[string]registry.Answer {
	out := make(map[string]registry.Answer, len(in))
	for k, a := range in {
		if !a.Secret.IsZero() {
			continue
		}
		out[k] = a
	}
	return out
}
