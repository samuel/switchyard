package registry

import (
	"context"
	"errors"

	"samuelks.com/switchyard/internal/secret"
)

// Prompter asks the user something mid-operation: host key confirmation, a password or
// passphrase, an overwrite decision. The TUI, CLI, and GUI each implement it; the daemon
// routes prompts to an interactive client. A prompt is plain data so it can cross the RPC
// boundary.
type Prompter interface {
	// Prompt asks q and waits for the answer. It returns ErrNoAnswer when no one can
	// answer (a non-interactive CLI, or a daemon with no interactive client), and an error
	// wrapping ctx.Err() if ctx ends first.
	Prompt(ctx context.Context, q Prompt) (Answer, error)
}

// ErrNoAnswer means nobody is available to answer a prompt.
var ErrNoAnswer = errors.New("no one available to answer the prompt")

// PromptKind is the kind of answer a prompt expects.
type PromptKind int

// Prompt kinds.
const (
	PromptConfirm PromptKind = iota // yes or no
	PromptChoice                    // one of Prompt.Choices
	PromptText                      // free text
	PromptSecret                    // a password or passphrase, never echoed
)

// Prompt is a question for the user.
type Prompt struct {
	// Key identifies the question type, such as "sftp.hostkey" or "transfer.conflict", so
	// a non-interactive frontend can answer it from flags.
	Key     string
	Kind    PromptKind
	Title   string
	Message string
	Choices []string // for PromptChoice
	Default string   // default choice or text
	// AllowApplyToAll offers applying the answer to every later prompt with the same Key
	// in the same job.
	AllowApplyToAll bool
}

// Answer is the user's response to a Prompt.
type Answer struct {
	Yes        bool         // for PromptConfirm
	Choice     string       // for PromptChoice
	Text       string       // for PromptText
	Secret     secret.Value // for PromptSecret
	ApplyToAll bool
}

// NoPrompter answers every prompt with ErrNoAnswer.
type NoPrompter struct{}

// Prompt implements Prompter.
func (NoPrompter) Prompt(context.Context, Prompt) (Answer, error) {
	return Answer{}, ErrNoAnswer
}
