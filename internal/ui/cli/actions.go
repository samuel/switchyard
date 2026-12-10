package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// actioner returns l's backend as an Actioner.
func (a *app) actioner(ctx context.Context, l vfs.Location) (vfs.FS, action.Actioner, error) {
	fsys, err := a.fs(ctx, l)
	if err != nil {
		return nil, nil, err
	}
	act, ok := vfs.As[action.Actioner](fsys)
	if !ok {
		return nil, nil, fmt.Errorf("%s has no actions", display(l.Site))
	}
	return fsys, act, nil
}

type paramJSON struct {
	Key      string   `json:"key"`
	Label    string   `json:"label"`
	Kind     string   `json:"kind"`
	Choices  []string `json:"choices,omitempty"`
	Default  string   `json:"default,omitempty"`
	Required bool     `json:"required,omitempty"`
	Help     string   `json:"help,omitempty"`
}

type actionJSON struct {
	ID          string      `json:"id"`
	Label       string      `json:"label"`
	Description string      `json:"description,omitempty"`
	Scope       string      `json:"scope"`
	MinEntries  int         `json:"min_entries,omitempty"`
	MaxEntries  int         `json:"max_entries,omitempty"`
	Destructive bool        `json:"destructive,omitempty"`
	Params      []paramJSON `json:"params"`
}

func (a *app) actionsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "actions <location>",
		Short: "List a site's custom actions",
		Args:  exactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			l, err := a.location(args[0])
			if err != nil {
				return err
			}
			_, act, err := a.actioner(cmd.Context(), l)
			if err != nil {
				return err
			}
			specs := act.Actions()
			if a.opts.json {
				out := []actionJSON{}
				for _, s := range specs {
					j := actionJSON{
						ID: s.ID, Label: s.Label, Description: s.Description, Scope: s.Scope.String(),
						MinEntries: s.MinEntries, MaxEntries: s.MaxEntries, Destructive: s.Destructive, Params: []paramJSON{},
					}
					for _, p := range s.Params {
						j.Params = append(j.Params, paramJSON{
							Key: p.Key, Label: p.Label, Kind: p.Kind.String(), Choices: p.Choices,
							Default: p.Default, Required: p.Required, Help: p.Help,
						})
					}
					out = append(out, j)
				}
				return writeJSON(a.stdout, out)
			}
			var rows [][]string
			for _, s := range specs {
				rows = append(rows, []string{s.ID, s.Scope.String(), s.Label})
			}
			table(a.stdout, rows, nil)
			for _, s := range specs {
				if len(s.Params) == 0 {
					continue
				}
				fmt.Fprintf(a.stdout, "\n%s parameters:\n", s.ID)
				var prows [][]string
				for _, p := range s.Params {
					var notes []string
					if p.Required {
						notes = append(notes, "required")
					}
					if len(p.Choices) > 0 {
						notes = append(notes, strings.Join(p.Choices, "|"))
					}
					if p.Default != "" {
						notes = append(notes, "default "+p.Default)
					}
					if p.Help != "" {
						notes = append(notes, p.Help)
					}
					prows = append(prows, []string{"  " + p.Key, p.Kind.String(), strings.Join(notes, ", ")})
				}
				table(a.stdout, prows, nil)
			}
			return nil
		},
	}
}

type actionResultJSON struct {
	Message  string   `json:"message,omitempty"`
	Refresh  []string `json:"refresh,omitempty"`
	Open     string   `json:"open,omitempty"`
	Download *jobJSON `json:"download,omitempty"`
}

func (a *app) actionCmd() *cobra.Command {
	var (
		params     []string
		yes        bool
		dest       string
		onConflict string
	)
	cmd := &cobra.Command{
		Use:   "action [flags] <location>... <action-id>",
		Short: "Run a site's custom action",
		Long: `Run a custom action. Entry actions take the entries as locations; directory and
backend actions take one location. Destructive actions ask first with --interactive,
and otherwise need --yes. A download the action produces is saved in --dest.`,
		Args: minArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			id := args[len(args)-1]
			var locs []vfs.Location
			for _, arg := range args[:len(args)-1] {
				l, err := a.location(arg)
				if err != nil {
					return err
				}
				if len(locs) > 0 && l.Site != locs[0].Site {
					return usagef("all locations must be on one site")
				}
				locs = append(locs, l)
			}
			fsys, act, err := a.actioner(ctx, locs[0])
			if err != nil {
				return err
			}
			spec, ok := action.Find(act, id)
			if !ok {
				return usagef("%s has no action %q (see '%s actions')", display(locs[0].Site), id, a.name)
			}
			req, err := a.actionRequest(ctx, fsys, act, spec, locs, params)
			if err != nil {
				return err
			}
			if spec.Destructive && !yes {
				if !a.interactive() {
					return usagef("%s is destructive: pass --yes, or --interactive to be asked", id)
				}
				ans, err := a.ask(ctx, registry.Prompt{
					Kind: registry.PromptConfirm, Title: spec.Label,
					Message: fmt.Sprintf("Run %s on %s?", id, show(locs[0])), Default: "no",
				})
				if err != nil {
					return err
				}
				if !ans.Yes {
					return errors.New("canceled")
				}
			}
			res, err := act.RunAction(ctx, req, func(p action.Progress) {
				line := spec.Label
				if p.Message != "" {
					line += ": " + p.Message
				}
				if p.Total > 0 {
					line += fmt.Sprintf(" (%d/%d)", p.Done, p.Total)
				}
				a.status.set(line, false)
			})
			a.status.clear()
			if err != nil {
				return err
			}
			return a.actionResult(ctx, locs[0].Site, res, dest, onConflict)
		},
	}
	cmd.Flags().StringArrayVar(&params, "param", nil, "parameter as key=value (repeatable)")
	cmd.Flags().BoolVar(&yes, "yes", false, "run a destructive action without asking")
	cmd.Flags().StringVar(&dest, "dest", ".", "local directory for a download the action produces")
	cmd.Flags().StringVar(&onConflict, "on-conflict", "", "when the download's file exists (see cp)")
	runsJobs(cmd) // an action may start a download
	return cmd
}

// actionRequest builds and validates the request for spec on locs.
func (a *app) actionRequest(ctx context.Context, fsys vfs.FS, act action.Actioner, spec action.Spec, locs []vfs.Location, params []string) (action.Request, error) {
	req := action.Request{ID: spec.ID, Params: map[string]string{}, Secrets: map[string]secret.Value{}}
	kinds := make(map[string]vfs.ParamKind, len(spec.Params))
	for _, p := range spec.Params {
		kinds[p.Key] = p.Kind
	}
	for _, kv := range params {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return action.Request{}, usagef("--param %q: want key=value", kv)
		}
		if kinds[k] == vfs.ParamSecret {
			req.Secrets[k] = secret.New(v)
		} else {
			req.Params[k] = v
		}
	}
	// Ask for missing required secrets rather than have them typed on the command line.
	for _, p := range spec.Params {
		if p.Kind != vfs.ParamSecret || !p.Required || !req.Secrets[p.Key].IsZero() || !a.interactive() {
			continue
		}
		label := p.Label
		if label == "" {
			label = p.Key
		}
		ans, err := a.ask(ctx, registry.Prompt{Kind: registry.PromptSecret, Title: label})
		if err != nil {
			return action.Request{}, err
		}
		req.Secrets[p.Key] = ans.Secret
	}
	if spec.Scope == action.ScopeEntries {
		var sel []vfs.Entry
		for _, l := range locs {
			e, err := fsys.Stat(ctx, l.Path)
			if err != nil {
				return action.Request{}, err
			}
			sel = append(sel, e)
			req.Paths = append(req.Paths, l.Path)
		}
		req.Dir = vfs.Dir(locs[0].Path)
		if !act.Applies(spec.ID, sel) {
			return action.Request{}, fmt.Errorf("%s does not apply to the selected entries", spec.ID)
		}
	} else {
		if len(locs) != 1 {
			return action.Request{}, usagef("%s takes one location", spec.ID)
		}
		req.Dir = locs[0].Path
		if spec.Scope == action.ScopeDirectory {
			e, err := vfs.StatFollow(ctx, fsys, req.Dir)
			if err != nil {
				return action.Request{}, err
			}
			if !e.IsDir() {
				return action.Request{}, fmt.Errorf("%s needs a directory", spec.ID)
			}
		}
	}
	req, err := spec.Resolve(req)
	if err != nil {
		return action.Request{}, usageError{err}
	}
	return req, nil
}

// actionResult reports an action's result and runs the download it produced.
func (a *app) actionResult(ctx context.Context, site string, res action.Result, dest, onConflict string) error {
	out := actionResultJSON{Message: res.Message, Refresh: res.Refresh}
	if res.Open != nil {
		out.Open = res.Open.String()
	}
	if !a.opts.json {
		if res.Message != "" {
			fmt.Fprintln(a.stdout, display(res.Message))
		}
		if res.Open != nil {
			fmt.Fprintf(a.stdout, "Open: %s\n", display(out.Open))
		}
	}
	if res.Download == nil {
		if a.opts.json {
			return writeJSON(a.stdout, out)
		}
		return nil
	}
	conflict, err := a.conflictPolicy(onConflict)
	if err != nil {
		return err
	}
	dst, err := a.location(dest)
	if err != nil {
		return err
	}
	if dst.Site != vfs.LocalSite {
		return usagef("--dest must be a local directory")
	}
	spec := transfer.Spec{Kind: transfer.KindDownload, Dest: dst, Download: res.Download, DownloadSite: site, Conflict: conflict}
	e, err := a.engine(ctx)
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
	if a.opts.json {
		j := toJobJSON(st)
		out.Download = &j
		if err := writeJSON(a.stdout, out); err != nil {
			return err
		}
	}
	return a.result(st)
}
