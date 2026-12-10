package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
)

type transferOptions struct {
	recursive  bool
	onConflict string
	symlinks   string
}

func (o *transferOptions) flags(cmd *cobra.Command, recursive bool) {
	if recursive {
		cmd.Flags().BoolVarP(&o.recursive, "recursive", "r", false, "copy directories and their contents")
	}
	cmd.Flags().StringVar(&o.onConflict, "on-conflict", "",
		"when the destination exists: ask, overwrite, skip, skip-same, newer, rename, continue, or fail\n(default ask with --interactive, otherwise fail)")
	cmd.Flags().StringVar(&o.symlinks, "symlinks", "", "symbolic links: preserve, follow, or skip (default preserve where the destination supports links)")
}

func (a *app) cpCmd(name string) *cobra.Command {
	var o transferOptions
	cmd := &cobra.Command{
		Use:   name + " [flags] <source>... <destination>",
		Short: "Copy files and directories",
		Long: `Copy sources to a destination. When the destination is an existing directory the
sources are copied into it; otherwise the single source is copied to that name.`,
		Args: minArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.runTransfer(cmd.Context(), name, transfer.KindCopy, args, o)
		},
	}
	switch name {
	case "put":
		cmd.Use = "put [flags] <local>... <location>"
		cmd.Short = "Copy local files to a location"
		cmd.Long = "Copy local files and directories to a location; cp with local sources."
	case "get":
		cmd.Use = "get [flags] <location>... <local>"
		cmd.Short = "Copy files from a location to local disk"
		cmd.Long = "Copy files and directories to local disk; cp with a local destination."
	}
	o.flags(cmd, true)
	a.detachFlag(cmd)
	return cmd
}

func (a *app) mvCmd() *cobra.Command {
	var o transferOptions
	cmd := &cobra.Command{
		Use:   "mv [flags] <source>... <destination>",
		Short: "Move or rename files and directories",
		Long: `Move sources to a destination. Within one site this renames; across sites it
copies, verifies the copy, and deletes the source permanently.`,
		Args: minArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.runTransfer(cmd.Context(), "mv", transfer.KindMove, args, o)
		},
	}
	o.flags(cmd, false)
	a.detachFlag(cmd)
	return cmd
}

// conflictPolicy resolves --on-conflict.
func (a *app) conflictPolicy(flag string) (transfer.ConflictPolicy, error) {
	if flag == "" {
		if a.interactive() {
			return transfer.ConflictAsk, nil
		}
		return transfer.ConflictFail, nil
	}
	p, err := transfer.ParseConflictPolicy(flag)
	if err != nil {
		return 0, usageError{fmt.Errorf("--on-conflict: %w", err)}
	}
	if p == transfer.ConflictAsk && !a.interactive() {
		return 0, usagef("--on-conflict=ask needs --interactive and a terminal on stdin")
	}
	return p, nil
}

func (a *app) runTransfer(ctx context.Context, cmdName string, kind transfer.JobKind, args []string, o transferOptions) error {
	conflict, err := a.conflictPolicy(o.onConflict)
	if err != nil {
		return err
	}
	symlinks := transfer.SymlinksDefault
	if o.symlinks != "" {
		if symlinks, err = transfer.ParseSymlinkMode(o.symlinks); err != nil || symlinks == transfer.SymlinksDefault {
			return usagef("--symlinks: want preserve, follow, or skip, got %q", o.symlinks)
		}
	}
	cfg, err := a.config()
	if err != nil {
		return err
	}
	srcArgs, dstArg := args[:len(args)-1], args[len(args)-1]
	var sources []vfs.Location
	for _, s := range srcArgs {
		l, err := a.location(s)
		if err != nil {
			return err
		}
		if cmdName == "put" && l.Site != vfs.LocalSite {
			return usagef("put: source %s is not a local path", s)
		}
		sources = append(sources, l)
	}
	dst, err := a.location(dstArg)
	if err != nil {
		return err
	}
	if cmdName == "get" && dst.Site != vfs.LocalSite {
		return usagef("get: destination %s is not a local path", dstArg)
	}
	if kind == transfer.KindCopy && !o.recursive {
		for _, l := range sources {
			fsys, err := a.fs(ctx, l)
			if err != nil {
				return err
			}
			e, err := fsys.Stat(ctx, l.Path)
			if err != nil {
				return err
			}
			if e.IsDir() {
				return fmt.Errorf("%s is a directory (use -r to copy it)", show(l))
			}
		}
	}
	spec := transfer.Spec{
		Kind: kind, Sources: sources, Conflict: conflict, Symlinks: symlinks,
		NoModTime: !cfg.Transfer.PreserveMtime,
	}
	if err := a.destination(ctx, &spec, dst, strings.HasSuffix(dstArg, "/")); err != nil {
		return err
	}
	return a.submitAndWait(ctx, spec)
}

// destination fills in spec.Dest and DestName from the user's destination: into an
// existing directory, or to a new or existing name for a single source.
func (a *app) destination(ctx context.Context, spec *transfer.Spec, dst vfs.Location, wantDir bool) error {
	fsys, err := a.fs(ctx, dst)
	if err != nil {
		return err
	}
	e, err := fsys.Stat(ctx, dst.Path)
	if err == nil && e.Type == vfs.TypeSymlink {
		e, err = vfs.StatFollow(ctx, fsys, dst.Path)
	}
	switch {
	case err == nil && e.IsDir():
		spec.Dest = dst
		return nil
	case err != nil && !errors.Is(err, vfs.ErrNotExist):
		return err
	case len(spec.Sources) > 1:
		if err == nil {
			return fmt.Errorf("%s is not a directory", show(dst))
		}
		return fmt.Errorf("destination directory %s does not exist", show(dst))
	case err != nil && wantDir:
		return fmt.Errorf("destination directory %s does not exist", show(dst))
	case dst.Path == "/":
		return fmt.Errorf("%s is not a directory", show(dst))
	}
	spec.Dest = vfs.Location{Site: dst.Site, Path: vfs.Dir(dst.Path)}
	spec.DestName = vfs.Base(dst.Path)
	return nil
}

func (a *app) rmCmd() *cobra.Command {
	var (
		recursive     bool
		permanent     bool
		trashFallback string
	)
	cmd := &cobra.Command{
		Use:   "rm [flags] <location>...",
		Short: "Move entries to the trash, or delete them",
		Long: `Move entries to the trash, or delete them permanently with --permanent. The
default comes from [delete] in the config. Where there is no trash, --trash-fallback
decides: ask, permanent, or fail.`,
		Args: minArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cfg, err := a.config()
			if err != nil {
				return err
			}
			mode, err := transfer.ParseDeleteMode(cfg.Delete.Default)
			if err != nil {
				return err
			}
			if permanent {
				mode = transfer.DeletePermanent
			}
			fallback, err := a.trashFallback(cmd.Flags().Changed("trash-fallback"), trashFallback, cfg.Delete.TrashFallback)
			if err != nil {
				return err
			}
			var sources []vfs.Location
			for _, arg := range args {
				l, err := a.location(arg)
				if err != nil {
					return err
				}
				fsys, err := a.fs(ctx, l)
				if err != nil {
					return err
				}
				e, err := fsys.Stat(ctx, l.Path)
				if err != nil {
					return err
				}
				if e.IsDir() && !recursive {
					return fmt.Errorf("%s is a directory (use -r to remove it)", show(l))
				}
				sources = append(sources, l)
			}
			spec := transfer.Spec{Kind: transfer.KindDelete, Sources: sources, DeleteMode: mode, TrashFallback: fallback}
			return a.submitAndWait(ctx, spec)
		},
	}
	cmd.Flags().BoolVarP(&recursive, "recursive", "r", false, "remove directories and their contents")
	cmd.Flags().BoolVar(&permanent, "permanent", false, "delete permanently instead of moving to the trash")
	cmd.Flags().StringVar(&trashFallback, "trash-fallback", "", "where there is no trash: ask, permanent, or fail (default from the config)")
	a.detachFlag(cmd)
	return cmd
}

// trashFallback resolves --trash-fallback. ask from the flag needs an interactive
// terminal; ask from the config falls back to fail without one.
func (a *app) trashFallback(changed bool, flag, configured string) (transfer.TrashFallback, error) {
	v := configured
	if changed {
		v = flag
	}
	f, err := transfer.ParseTrashFallback(v)
	if err != nil {
		if changed {
			return 0, usageError{fmt.Errorf("--trash-fallback: %w", err)}
		}
		return 0, err
	}
	if f == transfer.FallbackAsk && !a.interactive() {
		if changed {
			return 0, usagef("--trash-fallback=ask needs --interactive and a terminal on stdin")
		}
		return transfer.FallbackFail, nil
	}
	return f, nil
}

// submitAndWait runs a job to completion, showing progress on a terminal, or with
// --detach leaves it to the daemon.
func (a *app) submitAndWait(ctx context.Context, spec transfer.Spec) error {
	e, err := a.submitter(ctx)
	if err != nil {
		return err
	}
	id, err := e.Submit(ctx, spec)
	if err != nil {
		return err
	}
	if a.opts.detach {
		return a.detached(id)
	}
	st, err := a.wait(ctx, e, id)
	if err != nil {
		return err
	}
	return a.report(st)
}

// submitter returns the engine to submit a job to, which with --detach must be the
// daemon.
func (a *app) submitter(ctx context.Context) (engine.API, error) {
	e, err := a.engine(ctx)
	if err != nil {
		return nil, err
	}
	if a.opts.detach && a.rpc == nil {
		return nil, usagef("--detach needs the daemon (see --daemon)")
	}
	return e, nil
}

// detachFlag adds --detach to a command that runs a job.
func (a *app) detachFlag(cmd *cobra.Command) {
	runsJobs(cmd)
	cmd.Flags().BoolVar(&a.opts.detach, "detach", false, "leave the job to the daemon and print its ID instead of waiting")
}

// detached reports a job left running in the daemon.
func (a *app) detached(id transfer.JobID) error {
	if a.opts.json {
		return writeJSON(a.stdout, map[string]string{"id": string(id)})
	}
	fmt.Fprintln(a.stdout, id)
	fmt.Fprintf(a.stderr, "Job %s is running in the daemon; follow it with '%s queue attach %s'\n", id, a.name, id)
	return nil
}

// wait follows a job until it finishes or stops, showing progress on a terminal. An
// interrupt cancels a job in the daemon, and stops an in-process one so that queue resume
// can finish it. Attached to the daemon with --interactive, the job's questions are
// asked here.
func (a *app) wait(ctx context.Context, e engine.API, id transfer.JobID) (transfer.JobState, error) {
	op, opName := transfer.OpInterrupt, "interrupt"
	if a.rpc != nil {
		op, opName = transfer.OpCancel, "cancel"
	}
	stop := context.AfterFunc(ctx, func() {
		if err := e.Control(context.Background(), id, transfer.JobOp{Kind: op}); err != nil && !errors.Is(err, vfs.ErrInvalid) {
			fmt.Fprintf(a.stderr, "%s: %s: %v\n", a.name, opName, err)
		}
	})
	defer stop()
	wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	filter := transfer.EventFilter{Jobs: []transfer.JobID{id}, Prompts: a.rpc != nil && a.interactive()}
	defer a.status.clear()
	resumed := false
	for ev, err := range e.Subscribe(wctx, filter) {
		if err != nil {
			return transfer.JobState{}, err
		}
		if p := ev.Prompt; p != nil {
			ans, err := termPrompter{a}.Prompt(ctx, p.Prompt)
			if err != nil {
				continue // interrupted; the job is being canceled
			}
			if err := e.AnswerPrompt(wctx, p.ID, ans); err != nil {
				fmt.Fprintf(a.stderr, "%s: answer: %v\n", a.name, err)
			}
			continue
		}
		if st := ev.Job; st != nil {
			a.status.set(progressLine(*st), false)
			if st.State == transfer.StateNeedsInput && st.Resumable && filter.Prompts && !resumed {
				// It asked before this command could answer; now it can.
				resumed = true
				err := e.Control(wctx, id, transfer.JobOp{Kind: transfer.OpResume})
				if err == nil || errors.Is(err, vfs.ErrInvalid) {
					continue
				}
			}
			if st.State.Done() || st.Resumable {
				return *st, nil
			}
		}
	}
	return transfer.JobState{}, wctx.Err()
}

// progressLine describes a running job in one line.
func progressLine(st transfer.JobState) string {
	p := st.Progress
	more := ""
	if p.Planning {
		more = "+"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %d/%d%s files", st.Spec.Kind, p.Files, p.FilesTotal, more)
	if p.BytesTotal > 0 {
		fmt.Fprintf(&b, ", %s/%s%s", humanBytes(p.Bytes), humanBytes(p.BytesTotal), more)
	}
	if p.Rate > 0 {
		fmt.Fprintf(&b, ", %s/s", humanBytes(int64(p.Rate)))
	}
	if p.ETA > 0 {
		fmt.Fprintf(&b, ", %s left", p.ETA.Round(time.Second))
	}
	switch st.State {
	case transfer.StatePaused, transfer.StateNeedsInput:
		fmt.Fprintf(&b, " (%s)", st.State)
	}
	return b.String()
}

// jobJSON is the JSON form of a finished job.
type jobJSON struct {
	ID        string          `json:"id"`
	Kind      string          `json:"kind"`
	State     string          `json:"state"`
	Resumable bool            `json:"resumable,omitempty"`
	Input     string          `json:"input,omitempty"`
	Error     string          `json:"error,omitempty"`
	Files     int64           `json:"files"`
	Bytes     int64           `json:"bytes"`
	Skipped   int64           `json:"skipped"`
	Failed    int64           `json:"failed"`
	Errors    []taskErrorJSON `json:"errors"`
	Duration  float64         `json:"duration_seconds"`
}

type taskErrorJSON struct {
	Op      string `json:"op"`
	Path    string `json:"path"`
	Error   string `json:"error"`
	Skipped bool   `json:"skipped,omitempty"`
}

func toJobJSON(st transfer.JobState) jobJSON {
	j := jobJSON{
		ID: string(st.ID), Kind: st.Spec.Kind.String(), State: st.State.String(), Error: st.Err,
		Resumable: st.Resumable, Input: st.Input,
		Files: st.Progress.Files - st.Progress.Skipped, Bytes: st.Progress.Bytes, Skipped: st.Progress.Skipped,
		Failed: st.Progress.Failed, Errors: []taskErrorJSON{},
	}
	if !st.Started.IsZero() && !st.Finished.IsZero() {
		j.Duration = st.Finished.Sub(st.Started).Seconds()
	}
	for _, te := range st.Errors {
		j.Errors = append(j.Errors, taskErrorJSON{Op: te.Op, Path: te.Path, Error: te.Err, Skipped: te.Skipped})
	}
	return j
}

// report writes a finished job as JSON with --json, then returns its result.
func (a *app) report(st transfer.JobState) error {
	if a.opts.json {
		if err := writeJSON(a.stdout, toJobJSON(st)); err != nil {
			return err
		}
	}
	return a.result(st)
}

// result prints a finished job's errors by path (they are in the JSON with --json) and
// turns its state into the command's result.
func (a *app) result(st transfer.JobState) error {
	noTrash, exists := false, false
	errs := slices.Clone(st.Errors)
	slices.SortStableFunc(errs, func(x, y transfer.TaskError) int { return strings.Compare(x.Path, y.Path) })
	for _, te := range errs {
		if te.Skipped {
			continue
		}
		if !a.opts.json {
			fmt.Fprintf(a.stderr, "%s: %s\n", a.name, display(te.Err))
		}
		if strings.Contains(te.Err, "no trash available") {
			noTrash = true
		}
		if strings.Contains(te.Err, "file already exists") && st.Spec.Conflict == transfer.ConflictFail {
			exists = true
		}
	}
	if dropped := st.ErrorCount - len(st.Errors); dropped > 0 && !a.opts.json {
		fmt.Fprintf(a.stderr, "%s: ... and %d more errors\n", a.name, dropped)
	}
	if exists {
		fmt.Fprintf(a.stderr, "%s: use --on-conflict to overwrite, skip, or rename existing files\n", a.name)
	}
	if noTrash {
		fmt.Fprintf(a.stderr, "%s: use --permanent, or --trash-fallback=permanent, to delete where there is no trash\n", a.name)
	}
	switch st.State {
	case transfer.StateCompleted:
		if a.stderrTTY && !a.opts.json {
			a.summary(st)
		}
		return nil
	case transfer.StateCanceled:
		return errors.New("canceled")
	case transfer.StateInterrupted:
		return fmt.Errorf("interrupted; finish it with '%s queue resume %s'", a.name, st.ID)
	}
	if st.State == transfer.StateNeedsInput && st.Resumable {
		return fmt.Errorf("job %s needs input: %s\nResume it with '%s --interactive queue resume %s', or answer with flags such as --on-conflict",
			st.ID, display(st.Input), a.name, st.ID)
	}
	if st.Err != "" {
		return errors.New(display(st.Err))
	}
	failed := st.Progress.Failed
	if st.Resumable && !a.opts.json {
		fmt.Fprintf(a.stderr, "%s: retry the failed items with '%s queue resume %s'\n", a.name, a.name, st.ID)
	}
	ok := st.Progress.Files - st.Progress.Skipped
	msg := fmt.Errorf("%d %s failed", failed, plural(failed, "item", "items"))
	if ok > 0 {
		return partialError{msg}
	}
	return msg
}

func (a *app) summary(st transfer.JobState) {
	p := st.Progress
	verb := map[transfer.JobKind]string{
		transfer.KindCopy: "Copied", transfer.KindMove: "Moved", transfer.KindDelete: "Deleted", transfer.KindDownload: "Downloaded",
		transfer.KindSync: "Synced",
	}[st.Spec.Kind]
	if st.Spec.Kind == transfer.KindDelete && st.Spec.DeleteMode == transfer.DeleteTrash {
		verb = "Trashed"
	}
	n := p.Files - p.Skipped
	line := fmt.Sprintf("%s %d %s", verb, n, plural(n, "item", "items"))
	// Bytes include skipped files, so they are shown only when nothing was skipped.
	if p.Bytes > 0 && p.Skipped == 0 && st.Spec.Kind != transfer.KindDelete {
		line += " (" + humanBytes(p.Bytes) + ")"
	}
	if p.Skipped > 0 {
		line += ", skipped " + strconv.FormatInt(p.Skipped, 10)
	}
	if !st.Started.IsZero() {
		line += " in " + st.Finished.Sub(st.Started).Round(10*time.Millisecond).String()
	}
	fmt.Fprintln(a.stderr, line)
}

func plural(n int64, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
