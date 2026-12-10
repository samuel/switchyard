package transfer

import (
	"slices"
	"time"

	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// JobID identifies a job.
type JobID string

// TaskID identifies a task within the engine.
type TaskID uint64

// PromptID identifies an outstanding prompt.
type PromptID string

// State is a job's lifecycle state.
type State int

// Job states.
const (
	StateQueued      State = iota // waiting for a worker
	StatePlanning                 // listing sources; no task has started
	StateRunning                  // tasks are running
	StatePaused                   // paused by the user
	StateNeedsInput               // waiting for a prompt answer, or stopped for want of one
	StateInterrupted              // stopped before finishing; can resume
	StateCompleted                // every task succeeded or was skipped
	StateFailed                   // finished with failed tasks, or couldn't start
	StateCanceled                 // canceled by the user
)

var stateNames = []string{
	"queued", "planning", "running", "paused", "needs-input", "interrupted",
	"completed", "failed", "canceled",
}

func (s State) String() string { return enumName(stateNames, s) }

// Active reports whether a job in state s is working or waiting to: queued, planning,
// running, or needing input.
func (s State) Active() bool {
	return s <= StateRunning || s == StateNeedsInput
}

// Done reports whether s is final.
func (s State) Done() bool {
	return s == StateCompleted || s == StateFailed || s == StateCanceled
}

// Progress is a job's running totals. Totals grow while Planning is true.
type Progress struct {
	Files      int64 // files finished, including skipped ones
	FilesTotal int64
	Bytes      int64 // bytes finished, including skipped files
	BytesTotal int64
	Skipped    int64 // files skipped by the conflict policy or the user
	Failed     int64 // tasks that failed
	Planning   bool
	Rate       float64       // bytes per second, smoothed
	ETA        time.Duration // 0 when unknown
	Current    []CurrentTask // running tasks
}

// CurrentTask is a running task.
type CurrentTask struct {
	ID    TaskID
	Op    string
	Path  string // destination path, or the source for deletes
	Bytes int64
	Size  int64
}

// TaskError is a failed or skipped task.
type TaskError struct {
	Op       string
	Path     string
	Err      string
	Attempts int
	Skipped  bool // the item was left out rather than failed
	Time     time.Time
}

// JobState is a snapshot of a job.
type JobState struct {
	ID       JobID
	Spec     Spec
	State    State
	Progress Progress
	Errors   []TaskError // the most recent maxErrors entries
	// ErrorCount counts every TaskError, including ones dropped from Errors.
	ErrorCount int
	Err        string // why the job failed as a whole, if it did
	// Input says what a stopped NeedsInput job waits for, such as an unanswered prompt.
	Input string
	// Resumable means the job is stopped (interrupted, needing input, or failed) and
	// OpResume restarts it.
	Resumable bool
	// Plan lists what a dry run would do, up to maxPlan entries; PlanTotal counts them
	// all.
	Plan      []PlanEntry
	PlanTotal int
	Created   time.Time
	Started   time.Time
	Finished  time.Time
}

// Active reports whether the job is working or waiting to, as opposed to finished,
// paused, or stopped until resumed.
func (s JobState) Active() bool {
	return s.State.Active() && !s.Resumable
}

// PlanEntry is one step of a dry run.
type PlanEntry struct {
	Op   string // "copy", "update", "mkdir", "symlink", "delete", or "trash"
	Path string // the destination path, or the path deleted
	Size int64
}

// OpKind is a control operation.
type OpKind int

// Control operations.
const (
	OpPause    OpKind = iota // pause the job or task
	OpResume                 // resume it; restarts an interrupted, needs-input, or failed job
	OpCancel                 // cancel the job, or skip the task
	OpPriority               // set the job's priority
	// OpInterrupt stops the job, keeping its partial files, so OpResume can restart it.
	// Without a Store it is OpCancel.
	OpInterrupt
)

// JobOp is a control request for a job, or for one of its tasks when Task is set.
type JobOp struct {
	Kind     OpKind
	Task     TaskID
	Priority int // for OpPriority
	// Restarting a job with OpResume can change how it answers questions, and must
	// supply its secret options again (they are never stored).
	Conflict      *ConflictPolicy
	TrashFallback *TrashFallback
	Secrets       map[string]secret.Value
}

// PromptRequest is a question waiting for an answer.
type PromptRequest struct {
	ID     PromptID
	Job    JobID // "" for prompts outside a job, such as host key checks
	Prompt registry.Prompt
}

// Event is something subscribers hear about. Exactly one field is set.
type Event struct {
	Job          *JobState      // a job changed state or made progress
	Prompt       *PromptRequest // a question needs an answer
	PromptClosed PromptID       // a prompt was answered or withdrawn
	DirChanged   *vfs.Location  // a directory's listing changed
	// DirDelta, with DirChanged, says how the engine's cached listing of the directory
	// changed. Without it, a subscriber lists the directory again.
	DirDelta *DirDelta
	// Ready is the first event of every subscription: from here on, the subscriber gets
	// every matching event and answers matching prompts.
	Ready bool
}

// DirDelta turns version From of a cached listing into version To. A delta with no
// changes (From == To) reports that a revalidation found the listing current.
type DirDelta struct {
	From, To uint64
	Upserts  []vfs.Entry // entries added or changed
	Removes  []string    // names removed
	Fetched  time.Time   // when version To was listed
}

// EventFilter selects events for a subscriber.
type EventFilter struct {
	Jobs []JobID // empty means every job
	// Prompts means the subscriber answers prompts: those of the jobs it follows and
	// those outside any job. Prompts go out only while such a subscriber exists;
	// otherwise they fail with registry.ErrNoAnswer.
	Prompts bool
	// Dirs are directories whose changes the subscriber hears about.
	Dirs []vfs.Location
	// NoJobs leaves out job events.
	NoJobs bool
	// NoJobPrompts limits Prompts to prompts outside any job, such as a connection's
	// host key or password prompts for a command's own listing.
	NoJobPrompts bool
}

func (f EventFilter) matches(id JobID) bool {
	if len(f.Jobs) == 0 || id == "" {
		return true
	}
	return slices.Contains(f.Jobs, id)
}

// answers reports whether the subscriber answers prompts for job ("" for none).
func (f EventFilter) answers(job JobID) bool {
	if !f.Prompts {
		return false
	}
	if f.NoJobPrompts {
		return job == ""
	}
	return f.matches(job)
}
