package cli

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
)

func (a *app) queueCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "queue",
		Short: "List, resume, and cancel jobs",
		Long: `Jobs are kept in the job database until they complete. One that was interrupted, that
failed, or that needs an answer can be resumed: finished work is not repeated, and
partly copied files continue where they stopped. Canceling a stopped job removes its
partial files. Jobs running in another process are not listed.`,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usagef("unknown command %q", args[0])
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	var all bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List jobs",
		Args:  exactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			e, err := a.engine()
			if err != nil {
				return err
			}
			jobs, err := e.Jobs(cmd.Context())
			if err != nil {
				return err
			}
			var shown []transfer.JobState
			for _, st := range jobs {
				if all || st.State != transfer.StateCompleted && st.State != transfer.StateCanceled {
					shown = append(shown, st)
				}
			}
			return a.listJobs(shown)
		},
	}
	list.Flags().BoolVarP(&all, "all", "a", false, "include completed and canceled jobs")
	cancel := &cobra.Command{
		Use:   "cancel <id>...",
		Short: "Cancel jobs, removing their partial files",
		Args:  minArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := a.engine()
			if err != nil {
				return err
			}
			for _, id := range args {
				if err := e.Control(cmd.Context(), transfer.JobID(id), transfer.JobOp{Kind: transfer.OpCancel}); err != nil {
					return jobError(id, err)
				}
			}
			return nil
		},
	}
	var onConflict, trashFallback string
	resume := &cobra.Command{
		Use:   "resume [flags] <id>",
		Short: "Run a stopped job to completion",
		Long: `Resume an interrupted, failed, or waiting job in the foreground. --on-conflict and
--trash-fallback change how the rest of the job answers those questions.`,
		Args: exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			op := transfer.JobOp{Kind: transfer.OpResume}
			if cmd.Flags().Changed("on-conflict") {
				p, err := a.conflictPolicy(onConflict)
				if err != nil {
					return err
				}
				op.Conflict = &p
			}
			if cmd.Flags().Changed("trash-fallback") {
				f, err := a.trashFallback(true, trashFallback, "")
				if err != nil {
					return err
				}
				op.TrashFallback = &f
			}
			e, err := a.engine()
			if err != nil {
				return err
			}
			id := transfer.JobID(args[0])
			if err := e.Control(ctx, id, op); err != nil {
				return jobError(args[0], err)
			}
			st, err := a.wait(ctx, e, id)
			if err != nil {
				return err
			}
			if st.Spec.Sync != nil && st.Spec.Sync.DryRun && st.State == transfer.StateCompleted {
				return a.showPlan(st)
			}
			return a.report(st)
		},
	}
	resume.Flags().StringVar(&onConflict, "on-conflict", "", "when the destination exists: ask, overwrite, skip, skip-same, newer, rename, continue, or fail")
	resume.Flags().StringVar(&trashFallback, "trash-fallback", "", "where there is no trash: ask, permanent, or fail")
	cmd.AddCommand(list, cancel, resume)
	return cmd
}

// jobError explains a failed queue request.
func jobError(id string, err error) error {
	switch {
	case errors.Is(err, transfer.ErrUnknownJob):
		return fmt.Errorf("no job %s (jobs running in another process are not listed)", id)
	case errors.Is(err, transfer.ErrNeedsInput):
		return fmt.Errorf("%w; run the original command again instead", err)
	case errors.Is(err, vfs.ErrInvalid):
		return errors.New(strings.TrimSuffix(err.Error(), ": "+vfs.ErrInvalid.Error()))
	}
	return err
}

type queueJobJSON struct {
	jobJSON
	Sources []string  `json:"sources"`
	Dest    string    `json:"dest,omitempty"`
	Created time.Time `json:"created"`
}

func (a *app) listJobs(jobs []transfer.JobState) error {
	if a.opts.json {
		out := []queueJobJSON{}
		for _, st := range jobs {
			q := queueJobJSON{jobJSON: toJobJSON(st), Sources: []string{}, Created: st.Created.UTC()}
			for _, l := range st.Spec.Sources {
				q.Sources = append(q.Sources, show(l))
			}
			if st.Spec.Dest.Site != "" {
				q.Dest = show(st.Spec.Dest)
			}
			out = append(out, q)
		}
		return writeJSON(a.stdout, out)
	}
	if len(jobs) == 0 {
		fmt.Fprintln(a.stderr, "No jobs")
		return nil
	}
	rows := [][]string{{"ID", "STATE", "KIND", "FILES", "CREATED", "WHAT"}}
	for _, st := range jobs {
		rows = append(rows, []string{
			string(st.ID), st.State.String(), st.Spec.Kind.String(),
			fmt.Sprintf("%d/%d", st.Progress.Files, st.Progress.FilesTotal),
			st.Created.In(a.tz).Format("2006-01-02 15:04"), display(describeJob(st.Spec)),
		})
	}
	table(a.stdout, rows, nil)
	return nil
}

// describeJob summarizes what a job works on.
func describeJob(spec transfer.Spec) string {
	var srcs []string
	for _, l := range spec.Sources {
		srcs = append(srcs, show(l))
	}
	if spec.Download != nil {
		srcs = append(srcs, spec.Download.Name)
	}
	s := strings.Join(srcs, " ")
	if len(spec.Sources) > 3 {
		s = fmt.Sprintf("%s and %d more", strings.Join(srcs[:3], " "), len(srcs)-3)
	}
	if spec.Dest.Site != "" {
		d := show(spec.Dest)
		if spec.DestName != "" {
			d = show(vfs.Location{Site: spec.Dest.Site, Path: vfs.Join(spec.Dest.Path, spec.DestName)})
		}
		s += " -> " + d
	}
	return s
}
