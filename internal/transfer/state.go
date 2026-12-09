package transfer

import (
	"slices"
	"time"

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
	StateNeedsInput               // waiting for a prompt answer
	StateInterrupted              // was running when its engine stopped
	StateCompleted                // every task succeeded or was skipped
	StateFailed                   // finished with failed tasks, or couldn't start
	StateCanceled                 // canceled by the user
)

var stateNames = []string{
	"queued", "planning", "running", "paused", "needs-input", "interrupted",
	"completed", "failed", "canceled",
}

func (s State) String() string { return enumName(stateNames, s) }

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
	Created    time.Time
	Started    time.Time
	Finished   time.Time
}

// OpKind is a control operation.
type OpKind int

// Control operations.
const (
	OpPause    OpKind = iota // pause the job or task
	OpResume                 // resume it
	OpCancel                 // cancel the job, or skip the task
	OpPriority               // set the job's priority
)

// JobOp is a control request for a job, or for one of its tasks when Task is set.
type JobOp struct {
	Kind     OpKind
	Task     TaskID
	Priority int // for OpPriority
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
}

// EventFilter selects events for a subscriber.
type EventFilter struct {
	Jobs []JobID // empty means every job
	// Prompts means the subscriber answers prompts. Prompts go out only while such a
	// subscriber exists; otherwise they fail with registry.ErrNoAnswer.
	Prompts bool
}

func (f EventFilter) matches(id JobID) bool {
	if len(f.Jobs) == 0 || id == "" {
		return true
	}
	return slices.Contains(f.Jobs, id)
}
