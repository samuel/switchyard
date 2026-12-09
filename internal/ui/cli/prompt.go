package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// termPrompter answers engine prompts on the terminal.
type termPrompter struct{ a *app }

// Prompt implements registry.Prompter.
func (p termPrompter) Prompt(ctx context.Context, q registry.Prompt) (registry.Answer, error) {
	ans, err := p.a.ask(ctx, q)
	if errors.Is(err, io.EOF) {
		return defaultAnswer(q), nil
	}
	return ans, err
}

type lineResult struct {
	line string
	err  error
}

// readLine reads one line from stdin without its line ending. A single goroutine reads
// stdin, so a prompt abandoned when ctx ends doesn't leave a reader behind to steal the
// next answer.
func (a *app) readLine(ctx context.Context) (string, error) {
	a.linesOnce.Do(func() {
		a.lines = make(chan lineResult)
		r := bufio.NewReader(a.stdin)
		go func() {
			for {
				line, err := r.ReadString('\n')
				if err != nil && line != "" && errors.Is(err, io.EOF) {
					err = nil
				}
				a.lines <- lineResult{strings.TrimRight(line, "\r\n"), err}
				if err != nil {
					return
				}
			}
		}()
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-a.lines:
		return res.line, res.err
	}
}

// ask shows q on the terminal and reads the answer.
func (a *app) ask(ctx context.Context, q registry.Prompt) (registry.Answer, error) {
	a.status.pause()
	defer a.status.resume()
	w := a.stderr
	if q.Title != "" && q.Kind != registry.PromptSecret {
		fmt.Fprintf(w, "%s\n", q.Title)
	}
	if q.Message != "" {
		fmt.Fprintf(w, "%s\n", q.Message)
	}
	for {
		switch q.Kind {
		case registry.PromptConfirm:
			def := "y/N"
			if isYes(q.Default) {
				def = "Y/n"
			}
			if q.AllowApplyToAll {
				fmt.Fprintf(w, "[%s, or yes-all/no-all] ", def)
			} else {
				fmt.Fprintf(w, "[%s] ", def)
			}
			line, err := a.readLine(ctx)
			if err != nil {
				return registry.Answer{}, err
			}
			line = strings.ToLower(strings.TrimSpace(line))
			switch {
			case line == "":
				return registry.Answer{Yes: isYes(q.Default)}, nil
			case q.AllowApplyToAll && (line == "yes-all" || line == "no-all"):
				return registry.Answer{Yes: line == "yes-all", ApplyToAll: true}, nil
			case line == "y" || line == "yes":
				return registry.Answer{Yes: true}, nil
			case line == "n" || line == "no":
				return registry.Answer{}, nil
			}
		case registry.PromptChoice:
			for i, c := range q.Choices {
				fmt.Fprintf(w, "  %d) %s\n", i+1, c)
			}
			hint := "number or name"
			if q.AllowApplyToAll {
				hint += "; add ' all' to apply to the rest"
			}
			if q.Default != "" {
				fmt.Fprintf(w, "Choice (%s) [%s]: ", hint, q.Default)
			} else {
				fmt.Fprintf(w, "Choice (%s): ", hint)
			}
			line, err := a.readLine(ctx)
			if err != nil {
				return registry.Answer{}, err
			}
			line = strings.TrimSpace(line)
			all := false
			if q.AllowApplyToAll {
				if rest, ok := strings.CutSuffix(line, " all"); ok {
					line, all = strings.TrimSpace(rest), true
				}
			}
			if line == "" {
				line = q.Default
			}
			if n, err := strconv.Atoi(line); err == nil && n >= 1 && n <= len(q.Choices) {
				line = q.Choices[n-1]
			}
			if slices.Contains(q.Choices, line) {
				return registry.Answer{Choice: line, ApplyToAll: all}, nil
			}
		case registry.PromptText:
			if q.Default != "" {
				fmt.Fprintf(w, "[%s]: ", q.Default)
			} else {
				fmt.Fprint(w, "> ")
			}
			line, err := a.readLine(ctx)
			if err != nil {
				return registry.Answer{}, err
			}
			if line == "" {
				line = q.Default
			}
			return registry.Answer{Text: line}, nil
		case registry.PromptSecret:
			label := q.Title
			if label == "" {
				label = "Password"
			}
			fmt.Fprint(w, label+": ")
			s, err := a.readSecret()
			fmt.Fprintln(w)
			if err != nil {
				return registry.Answer{}, err
			}
			return registry.Answer{Secret: secret.New(s)}, nil
		default:
			return registry.Answer{}, fmt.Errorf("unknown prompt kind %d", q.Kind)
		}
		fmt.Fprintln(w, "Please answer with one of the listed choices.")
	}
}

func isYes(s string) bool {
	return s == "yes" || s == "y" || s == "true"
}

// defaultAnswer is the answer when the terminal can't give one.
func defaultAnswer(q registry.Prompt) registry.Answer {
	switch q.Kind {
	case registry.PromptConfirm:
		return registry.Answer{Yes: isYes(q.Default)}
	case registry.PromptChoice:
		return registry.Answer{Choice: q.Default}
	case registry.PromptText:
		return registry.Answer{Text: q.Default}
	}
	return registry.Answer{}
}
