package cli

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"samuelks.com/switchyard/internal/command"
)

func (a *app) keysCmd() *cobra.Command {
	var context string
	cmd := &cobra.Command{
		Use:   "keys",
		Short: "Show the TUI's key bindings and their conflicts",
		Long: `Show the key bindings of the TUI: the ui.keymap preset with the overrides in
keymap.toml next to the config file. Each table of keymap.toml is a context mapping keys
to command IDs, or to "" to unbind:

  [panel]
  "ctrl+r" = "panel.refresh"
  "f8" = ""
  "g g" = "nav.home"

Global bindings apply in every context except dialog and palette. --context shows the
bindings in effect in one context, global ones included.`,
		Args: exactArgs(0),
		RunE: func(*cobra.Command, []string) error {
			km, err := a.keymap()
			if err != nil {
				return err
			}
			var bindings []command.Binding
			if context != "" {
				ctx := command.Context(context)
				if !ctx.Valid() {
					return usagef("--context: unknown context %q", context)
				}
				for _, c := range ctx.Chain() {
					for _, b := range km.Bindings(c) {
						if id, _ := km.Lookup(ctx, b.Keys); id == b.Command {
							bindings = append(bindings, b)
						}
					}
				}
			} else {
				for _, c := range command.Contexts {
					bindings = append(bindings, km.Bindings(c)...)
				}
			}
			reg := command.Builtin()
			label := func(id string) string {
				if c, ok := reg.Get(id); ok {
					return c.Label
				}
				return ""
			}
			conflicts := km.Conflicts()
			if a.opts.json {
				type bindingJSON struct {
					Context string `json:"context"`
					Keys    string `json:"keys"`
					Command string `json:"command"`
					Label   string `json:"label,omitempty"`
				}
				type conflictJSON struct {
					Context string `json:"context"`
					Keys    string `json:"keys"`
					Command string `json:"command"`
					Reason  string `json:"reason"`
				}
				out := struct {
					Bindings  []bindingJSON  `json:"bindings"`
					Conflicts []conflictJSON `json:"conflicts"`
				}{Bindings: []bindingJSON{}, Conflicts: []conflictJSON{}}
				for _, b := range bindings {
					out.Bindings = append(out.Bindings, bindingJSON{string(b.Context), b.Keys, b.Command, label(b.Command)})
				}
				for _, c := range conflicts {
					out.Conflicts = append(out.Conflicts, conflictJSON{string(c.Context), c.Keys, c.Command, c.Reason})
				}
				return writeJSON(a.stdout, out)
			}
			rows := [][]string{{"CONTEXT", "KEYS", "COMMAND", "DOES"}}
			for _, b := range bindings {
				rows = append(rows, []string{string(b.Context), command.Display(b.Keys), b.Command, label(b.Command)})
			}
			table(a.stdout, rows, nil)
			for _, c := range conflicts {
				fmt.Fprintf(a.stderr, "Conflict: %s %s (%s) %s\n", c.Context, command.Display(c.Keys), c.Command, c.Reason)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&context, "context", "", "show the bindings in effect in one context: global, panel, viewer, dialog, queue, or palette")
	return cmd
}

// keymap loads the configured preset with the user's overrides.
func (a *app) keymap() (*command.Keymap, error) {
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	path, err := a.configPath()
	if err != nil {
		return nil, err
	}
	return command.Load(cfg.UI.Keymap, filepath.Join(filepath.Dir(path), command.KeymapFileName), command.Builtin())
}
