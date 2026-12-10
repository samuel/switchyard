package command

import (
	"fmt"
	"slices"
	"strings"
)

// Context is where a command or binding applies.
type Context string

// Contexts. Global bindings apply in every context that doesn't take text input.
const (
	Global  Context = "global"
	Panel   Context = "panel"
	Viewer  Context = "viewer"
	Dialog  Context = "dialog"
	Queue   Context = "queue"
	Palette Context = "palette"
)

// Contexts lists every context.
var Contexts = []Context{Global, Panel, Viewer, Dialog, Queue, Palette}

// Valid reports whether c is a known context.
func (c Context) Valid() bool { return slices.Contains(Contexts, c) }

// Chain lists the contexts whose bindings apply in c, most specific first. Dialog and
// Palette take text input, so global bindings don't reach them.
func (c Context) Chain() []Context {
	switch c {
	case Global, Dialog, Palette:
		return []Context{c}
	}
	return []Context{c, Global}
}

// Command is an operation a frontend can bind to a key, menu, or palette entry.
type Command struct {
	ID       string
	Label    string
	Contexts []Context
	// Hidden keeps the command out of the palette (cursor movement and the like).
	Hidden bool
}

// AppliesIn reports whether the command can run in ctx.
func (c Command) AppliesIn(ctx Context) bool {
	return slices.Contains(c.Contexts, ctx) || slices.Contains(c.Contexts, Global)
}

// ActionPrefix starts the IDs of dynamic commands that run a backend action:
// "action:putio.zip_download".
const ActionPrefix = "action:"

// ActionID returns the command ID for a backend action.
func ActionID(actionID string) string { return ActionPrefix + actionID }

// IsAction returns the action ID of an action command.
func IsAction(id string) (string, bool) {
	a, ok := strings.CutPrefix(id, ActionPrefix)
	return a, ok && a != ""
}

// Registry holds the static commands, in registration order.
type Registry struct {
	cmds  map[string]Command
	order []string
}

// NewRegistry returns a registry holding cmds; it panics on a duplicate or malformed
// command, which is a programming error.
func NewRegistry(cmds ...Command) *Registry {
	r := &Registry{cmds: make(map[string]Command)}
	for _, c := range cmds {
		if err := r.Add(c); err != nil {
			panic(err)
		}
	}
	return r
}

// Add registers c.
func (r *Registry) Add(c Command) error {
	if c.ID == "" || strings.HasPrefix(c.ID, ActionPrefix) || strings.ContainsAny(c.ID, " \t") {
		return fmt.Errorf("invalid command ID %q", c.ID)
	}
	if _, ok := r.cmds[c.ID]; ok {
		return fmt.Errorf("command %s registered twice", c.ID)
	}
	if len(c.Contexts) == 0 {
		return fmt.Errorf("command %s has no contexts", c.ID)
	}
	for _, ctx := range c.Contexts {
		if !ctx.Valid() {
			return fmt.Errorf("command %s: unknown context %q", c.ID, ctx)
		}
	}
	r.cmds[c.ID] = c
	r.order = append(r.order, c.ID)
	return nil
}

// Get returns the command with id.
func (r *Registry) Get(id string) (Command, bool) {
	c, ok := r.cmds[id]
	return c, ok
}

// All returns the commands in registration order.
func (r *Registry) All() []Command {
	out := make([]Command, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, r.cmds[id])
	}
	return out
}
