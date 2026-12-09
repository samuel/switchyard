package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"samuelks.com/switchyard/internal/vfs"
)

type lsOptions struct {
	long, all, recursive bool
}

func (a *app) lsCmd() *cobra.Command {
	var o lsOptions
	cmd := &cobra.Command{
		Use:   "ls [flags] [location...]",
		Short: "List directories",
		Long: `List directory contents, or the entries named when they are not directories.
Hidden entries (names starting with '.') are left out unless -a is given.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				args = []string{"."}
			}
			return a.ls(cmd.Context(), args, o)
		},
	}
	cmd.Flags().BoolVarP(&o.long, "long", "l", false, "show type, permissions, owner, size, and modification time")
	cmd.Flags().BoolVarP(&o.all, "all", "a", false, "include hidden entries")
	cmd.Flags().BoolVarP(&o.recursive, "recursive", "R", false, "list subdirectories recursively")
	return cmd
}

// listing is the entries of one ls argument.
type listing struct {
	header  string // location shown above the entries when several are listed
	entries []vfs.Entry
	rel     []string // names relative to the listed directory
}

func (a *app) ls(ctx context.Context, args []string, o lsOptions) error {
	var listings []listing
	var files listing
	var failed error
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
			a.status.clear()
			fmt.Fprintf(a.stderr, "%s: %v\n", a.name, err)
			failed = errors.New("some locations could not be listed")
			continue
		}
		if !e.IsDir() {
			files.entries = append(files.entries, e)
			files.rel = append(files.rel, display(arg))
			continue
		}
		ls, err := a.list(ctx, fsys, l.Path, o)
		if err != nil {
			fmt.Fprintf(a.stderr, "%s: %v\n", a.name, err)
			failed = errors.New("some locations could not be listed")
		}
		ls.header = display(arg)
		listings = append(listings, ls)
	}
	if a.opts.json {
		out := []entryJSON{}
		for _, ls := range append([]listing{files}, listings...) {
			for _, e := range ls.entries {
				out = append(out, toEntryJSON(e))
			}
		}
		if err := writeJSON(a.stdout, out); err != nil {
			return err
		}
		return failed
	}
	first := true
	if len(files.entries) > 0 {
		a.printEntries(files, o)
		first = false
	}
	for _, ls := range listings {
		if len(args) > 1 {
			if !first {
				fmt.Fprintln(a.stdout)
			}
			fmt.Fprintf(a.stdout, "%s:\n", ls.header)
		}
		first = false
		a.printEntries(ls, o)
	}
	return failed
}

// list lists dir, recursively with -R. Entries come back sorted, directories' contents
// after the directory.
func (a *app) list(ctx context.Context, fsys vfs.FS, dir string, o lsOptions) (listing, error) {
	var out listing
	var visit func(dir, prefix string) error
	visit = func(dir, prefix string) error {
		var entries []vfs.Entry
		for e, err := range fsys.List(ctx, dir) {
			if err != nil {
				return err
			}
			if !o.all && strings.HasPrefix(e.Name, ".") {
				continue
			}
			entries = append(entries, e)
		}
		slices.SortFunc(entries, func(x, y vfs.Entry) int { return cmp.Compare(x.Name, y.Name) })
		for _, e := range entries {
			out.entries = append(out.entries, e)
			out.rel = append(out.rel, prefix+display(e.Name))
			if o.recursive && e.IsDir() {
				if err := visit(e.Path, prefix+display(e.Name)+"/"); err != nil {
					return err
				}
			}
		}
		return nil
	}
	err := visit(dir, "")
	return out, err
}

func (a *app) printEntries(ls listing, o lsOptions) {
	if !o.long {
		for _, name := range ls.rel {
			fmt.Fprintln(a.stdout, name)
		}
		return
	}
	rows := make([][]string, len(ls.entries))
	for i, e := range ls.entries {
		name := ls.rel[i]
		if e.Type == vfs.TypeSymlink {
			name += " -> " + display(e.Target)
		}
		rows[i] = []string{modeString(e), orDash(e.Owner), orDash(e.Group), sizeString(e), a.formatTime(e.ModTime), name}
	}
	table(a.stdout, rows, map[int]bool{3: true})
}

func (a *app) statCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stat <location>",
		Short: "Show an entry's details",
		Long:  "Show details of an entry. Symbolic links are described, not followed.",
		Args:  exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			l, err := a.location(args[0])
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
			if a.opts.json {
				return writeJSON(a.stdout, toEntryJSON(e))
			}
			rows := [][]string{
				{"Location:", display(l.String())},
				{"Type:", e.Type.String()},
				{"Size:", sizeString(e)},
				{"Mode:", modeString(e) + " (" + octalMode(e.Mode) + ")"},
				{"Owner:", orDash(e.Owner)},
				{"Group:", orDash(e.Group)},
				{"Modified:", a.formatTime(e.ModTime)},
			}
			if e.Type == vfs.TypeSymlink {
				rows = append(rows, []string{"Target:", display(e.Target)})
			}
			if e.ID != "" {
				rows = append(rows, []string{"ID:", display(e.ID)})
			}
			for _, k := range slices.Sorted(maps.Keys(e.Meta)) {
				rows = append(rows, []string{display(k) + ":", display(e.Meta[k])})
			}
			table(a.stdout, rows, nil)
			return nil
		},
	}
}

func (a *app) catCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "cat <location>...",
		Short: "Write files to stdout",
		Args:  minArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			for _, arg := range args {
				l, err := a.location(arg)
				if err != nil {
					return err
				}
				fsys, err := a.fs(ctx, l)
				if err != nil {
					return err
				}
				if err := a.cat(ctx, fsys, l.Path); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func (a *app) cat(ctx context.Context, fsys vfs.FS, p string) error {
	r, err := fsys.Open(ctx, p, vfs.OpenOptions{})
	if err != nil {
		return err
	}
	defer r.Close()
	if _, err := io.Copy(a.stdout, r); err != nil {
		return fmt.Errorf("cat %s: %w", p, err)
	}
	return nil
}

func (a *app) mkdirCmd() *cobra.Command {
	var parents bool
	cmd := &cobra.Command{
		Use:   "mkdir [-p] <location>...",
		Short: "Create directories",
		Args:  minArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			for _, arg := range args {
				l, err := a.location(arg)
				if err != nil {
					return err
				}
				fsys, err := a.fs(ctx, l)
				if err != nil {
					return err
				}
				if parents {
					err = mkdirAll(ctx, fsys, l.Path)
				} else {
					err = fsys.Mkdir(ctx, l.Path)
				}
				if err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&parents, "parents", "p", false, "create missing parents; existing directories are not an error")
	return cmd
}

// mkdirAll creates p and any missing parents.
func mkdirAll(ctx context.Context, fsys vfs.FS, p string) error {
	e, err := fsys.Stat(ctx, p)
	switch {
	case err == nil && e.IsDir():
		return nil
	case err == nil:
		return vfs.PathError("mkdir", p, vfs.ErrNotDir)
	case !errors.Is(err, vfs.ErrNotExist):
		return err
	}
	if p != "/" {
		if err := mkdirAll(ctx, fsys, vfs.Dir(p)); err != nil {
			return err
		}
	}
	if err := fsys.Mkdir(ctx, p); err != nil && !errors.Is(err, vfs.ErrExist) {
		return err
	}
	return nil
}

func exactArgs(n int) cobra.PositionalArgs {
	return func(_ *cobra.Command, args []string) error {
		if len(args) != n {
			return usagef("expected %d argument(s), got %d", n, len(args))
		}
		return nil
	}
}

func minArgs(n int) cobra.PositionalArgs {
	return func(_ *cobra.Command, args []string) error {
		if len(args) < n {
			return usagef("expected at least %d argument(s), got %d", n, len(args))
		}
		return nil
	}
}
