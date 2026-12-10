package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
)

func (a *app) syncCmd() *cobra.Command {
	var (
		mirror        bool
		maxDelete     int
		allowEmpty    bool
		dryRun        bool
		compare       string
		permanent     bool
		trashFallback string
		symlinks      string
	)
	cmd := &cobra.Command{
		Use:   "sync [flags] <source> <destination>",
		Short: "Make a directory match another",
		Long: `Copy new and changed files from the source directory into the destination
directory, which is created if missing. Files are unchanged when their size and
modification time match (--compare=size-mtime), or by --compare=hash or size.

With --mirror, destination entries the source lacks are deleted too, following [delete]
in the config like rm (--permanent deletes for good). Nothing is deleted under a source
directory that couldn't be listed, nor when the source is empty or missing unless
--allow-empty-source is given. --max-delete stops a mirror that would delete more.
--dry-run lists what would change without changing anything.`,
		Args: exactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cmp, err := transfer.ParseCompareMode(compare)
			if err != nil {
				return usageError{fmt.Errorf("--compare: %w", err)}
			}
			if maxDelete < 0 {
				return usagef("--max-delete must not be negative")
			}
			if !mirror && (cmd.Flags().Changed("max-delete") || allowEmpty) {
				return usagef("--max-delete and --allow-empty-source apply only with --mirror")
			}
			sym := transfer.SymlinksDefault
			if symlinks != "" {
				if sym, err = transfer.ParseSymlinkMode(symlinks); err != nil || sym == transfer.SymlinksDefault {
					return usagef("--symlinks: want preserve, follow, or skip, got %q", symlinks)
				}
			}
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
			src, err := a.location(args[0])
			if err != nil {
				return err
			}
			dst, err := a.location(args[1])
			if err != nil {
				return err
			}
			spec := transfer.Spec{
				Kind: transfer.KindSync, Sources: []vfs.Location{src}, Dest: dst, Symlinks: sym,
				DeleteMode: mode, TrashFallback: fallback, NoModTime: !cfg.Transfer.PreserveMtime,
				Sync: &transfer.SyncOptions{Compare: cmp, Mirror: mirror, MaxDelete: maxDelete, AllowEmptySource: allowEmpty, DryRun: dryRun},
			}
			e, err := a.engine()
			if err != nil {
				return err
			}
			id, err := e.Submit(ctx, spec)
			if err != nil {
				return err
			}
			st, err := a.wait(ctx, e, id)
			if err != nil {
				return err
			}
			if dryRun && st.State == transfer.StateCompleted {
				return a.showPlan(st)
			}
			return a.report(st)
		},
	}
	f := cmd.Flags()
	f.BoolVar(&mirror, "mirror", false, "also delete destination entries the source lacks")
	f.IntVar(&maxDelete, "max-delete", 0, "with --mirror, fail without deleting anything if more entries would be deleted (0: no limit)")
	f.BoolVar(&allowEmpty, "allow-empty-source", false, "with --mirror, proceed when the source is empty or missing")
	f.BoolVar(&dryRun, "dry-run", false, "list what would change without changing anything")
	f.StringVar(&compare, "compare", "size-mtime", "how files are found unchanged: size-mtime, hash, or size")
	f.BoolVar(&permanent, "permanent", false, "with --mirror, delete permanently instead of moving to the trash")
	f.StringVar(&trashFallback, "trash-fallback", "", "where there is no trash: ask, permanent, or fail (default from the config)")
	f.StringVar(&symlinks, "symlinks", "", "symbolic links: preserve, follow, or skip (default preserve where the destination supports links)")
	return cmd
}

type planJSON struct {
	Op   string `json:"op"`
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// showPlan prints a dry run's plan.
func (a *app) showPlan(st transfer.JobState) error {
	if a.opts.json {
		out := struct {
			Plan  []planJSON `json:"plan"`
			Total int        `json:"total"`
		}{Plan: []planJSON{}, Total: st.PlanTotal}
		for _, p := range st.Plan {
			out.Plan = append(out.Plan, planJSON{Op: p.Op, Path: p.Path, Size: p.Size})
		}
		return writeJSON(a.stdout, out)
	}
	counts := map[string]int{}
	for _, p := range st.Plan {
		counts[p.Op]++
		fmt.Fprintf(a.stdout, "%-7s %s\n", p.Op, display(show(vfs.Location{Site: st.Spec.Dest.Site, Path: p.Path})))
	}
	if more := st.PlanTotal - len(st.Plan); more > 0 {
		fmt.Fprintf(a.stdout, "... and %d more\n", more)
	}
	if st.PlanTotal == 0 {
		fmt.Fprintln(a.stderr, "Nothing to do")
	}
	return nil
}
