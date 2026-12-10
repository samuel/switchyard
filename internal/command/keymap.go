package command

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// KeymapFileName is the name of the keymap override file in the config directory.
const KeymapFileName = "keymap.toml"

// Keymap maps key sequences to command IDs per context.
type Keymap struct {
	reg      *Registry
	bindings map[Context]map[string]string // canonical sequence to command ID
}

// Binding is one key sequence bound to a command.
type Binding struct {
	Context Context
	Keys    string // canonical sequence
	Command string
}

// Presets lists the built-in keymap presets.
var Presets = []string{"mc"}

// Preset returns a built-in keymap for the commands in reg.
func Preset(name string, reg *Registry) (*Keymap, error) {
	var src map[Context]map[string]string
	switch name {
	case "", "mc":
		src = mcPreset()
	default:
		return nil, fmt.Errorf("unknown keymap preset %q (known: %s)", name, strings.Join(Presets, ", "))
	}
	k := &Keymap{reg: reg, bindings: make(map[Context]map[string]string)}
	for ctx, m := range src {
		for keys, id := range m {
			if err := k.bind(ctx, keys, id); err != nil {
				return nil, fmt.Errorf("preset %s: %w", name, err)
			}
		}
	}
	return k, nil
}

// mcPreset is Midnight Commander's layout. Every F-key command can also be reached with
// Esc and a digit (Esc 0 for F10), Alt and a digit (what a terminal sends for Esc and a
// digit typed quickly), or an Alt-letter.
func mcPreset() map[Context]map[string]string {
	fkeys := func(m map[string]string, n int, id string, alts ...string) {
		d := strconv.Itoa(n % 10)
		m[fmt.Sprintf("f%d", n)] = id
		m["esc "+d] = id
		m["alt+"+d] = id
		for _, a := range alts {
			m[a] = id
		}
	}
	global := map[string]string{
		"ctrl+p": AppPalette,
		":":      AppPalette,
		"alt+j":  AppQueue,
		"alt+o":  AppConnections,
		"alt+q":  AppQuit,
	}
	fkeys(global, 1, AppHelp, "alt+h")
	fkeys(global, 9, AppPalette)
	fkeys(global, 10, AppQuit)

	lists := func(m map[string]string) map[string]string {
		m["up"] = NavUp
		m["down"] = NavDown
		m["pgup"] = NavPgUp
		m["pgdown"] = NavPgDown
		m["home"] = NavHome
		m["end"] = NavEnd
		return m
	}
	panel := lists(map[string]string{
		"enter":       NavOpen,
		"backspace":   NavParent,
		"alt+left":    NavBack,
		"alt+right":   NavForward,
		"tab":         PanelSwitch,
		"insert":      PanelSelect,
		"space":       PanelSelect,
		"+":           PanelSelectPattern,
		"-":           PanelUnselectPattern,
		"*":           PanelInvert,
		"ctrl+r":      PanelRefresh,
		"alt+.":       PanelHidden,
		"alt+s":       PanelSortNext,
		"alt+shift+s": PanelSortReverse,
		"/":           PanelFilter,
		"ctrl+l":      PanelGoto,
		"alt+l":       PanelGoto,
		"shift+f6":    PanelRename,
		"alt+r":       PanelRename,
		"shift+f8":    PanelDeletePermanent,
		"alt+d":       PanelDeletePermanent,
		"delete":      PanelDelete,
		"alt+y":       PanelSync,
		"ctrl+\\":     PanelBookmarks,
		"alt+b":       PanelBookmarks,
		"ctrl+o":      PanelShell,
		"alt+i":       PanelSame,
	})
	fkeys(panel, 2, PanelActions, "alt+a")
	fkeys(panel, 3, PanelView, "alt+v")
	fkeys(panel, 4, PanelEdit, "alt+e")
	fkeys(panel, 5, PanelCopy, "alt+c")
	fkeys(panel, 6, PanelMove, "alt+m")
	fkeys(panel, 7, PanelMkdir, "alt+n")
	fkeys(panel, 8, PanelDelete, "alt+x")

	viewer := lists(map[string]string{"esc": ViewerClose, "q": ViewerClose, "h": ViewerHex, "w": ViewerWrap})
	fkeys(viewer, 2, ViewerWrap)
	fkeys(viewer, 3, ViewerClose)
	fkeys(viewer, 4, ViewerHex)
	fkeys(viewer, 10, ViewerClose)

	queue := lists(map[string]string{
		"esc": QueueClose, "q": QueueClose, "p": QueuePause, "r": QueueResume,
		"c": QueueCancel, "delete": QueueCancel, "enter": QueueDetails,
	})
	fkeys(queue, 10, QueueClose)

	return map[Context]map[string]string{
		Global: global,
		Panel:  panel,
		Viewer: viewer,
		Queue:  queue,
		Dialog: {
			"enter": DialogOK, "esc": DialogCancel, "tab": DialogNext, "shift+tab": DialogPrev,
			"up": NavUp, "down": NavDown, "pgup": NavPgUp, "pgdown": NavPgDown,
		},
		Palette: {"enter": PaletteRun, "esc": PaletteClose, "up": NavUp, "down": NavDown, "pgup": NavPgUp, "pgdown": NavPgDown},
	}
}

// bind adds a binding after checking it; id "" removes the binding.
func (k *Keymap) bind(ctx Context, keys, id string) error {
	if !ctx.Valid() {
		return fmt.Errorf("unknown context %q", ctx)
	}
	seq, err := ParseSeq(keys)
	if err != nil {
		return err
	}
	if id == "" {
		delete(k.bindings[ctx], seq)
		return nil
	}
	if err := k.check(ctx, id); err != nil {
		return fmt.Errorf("%s %q: %w", ctx, keys, err)
	}
	if k.bindings[ctx] == nil {
		k.bindings[ctx] = make(map[string]string)
	}
	k.bindings[ctx][seq] = id
	return nil
}

func (k *Keymap) check(ctx Context, id string) error {
	if _, ok := IsAction(id); ok {
		if ctx != Panel && ctx != Global {
			return fmt.Errorf("action %s can only be bound in panel or global", id)
		}
		return nil
	}
	c, ok := k.reg.Get(id)
	if !ok {
		return fmt.Errorf("unknown command %q", id)
	}
	if ctx != Global && !c.AppliesIn(ctx) {
		return fmt.Errorf("command %s doesn't apply in %s", id, ctx)
	}
	return nil
}

// Apply reads overrides from a keymap file: one table per context mapping key sequences
// to command IDs, "" to unbind. Keys that name the same sequence in one table conflict.
func (k *Keymap) Apply(path string, data []byte) error {
	var file map[string]map[string]string
	dec := toml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&file); err != nil {
		if de, ok := errors.AsType[*toml.DecodeError](err); ok {
			row, col := de.Position()
			return fmt.Errorf("%s:%d:%d: %s", path, row, col, de.Error())
		}
		return fmt.Errorf("%s: %w", path, err)
	}
	for _, name := range slices.Sorted(maps.Keys(file)) {
		ctx := Context(name)
		if !ctx.Valid() {
			return fmt.Errorf("%s: unknown context [%s] (known: %s)", path, name, contextList())
		}
		seen := make(map[string]string)
		for _, keys := range slices.Sorted(maps.Keys(file[name])) {
			seq, err := ParseSeq(keys)
			if err != nil {
				return fmt.Errorf("%s: [%s]: %w", path, name, err)
			}
			if prev, ok := seen[seq]; ok {
				return fmt.Errorf("%s: [%s]: %q and %q are the same keys", path, name, prev, keys)
			}
			seen[seq] = keys
			if err := k.bind(ctx, keys, file[name][keys]); err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
		}
	}
	return nil
}

func contextList() string {
	names := make([]string, len(Contexts))
	for i, c := range Contexts {
		names[i] = string(c)
	}
	return strings.Join(names, ", ")
}

// Load returns the preset with the overrides in the keymap file at path, if it exists.
func Load(preset, path string, reg *Registry) (*Keymap, error) {
	k, err := Preset(preset, reg)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return k, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read keymap: %w", err)
	}
	if err := k.Apply(path, data); err != nil {
		return nil, err
	}
	return k, nil
}

// Bindings returns the bindings of ctx alone, sorted by key.
func (k *Keymap) Bindings(ctx Context) []Binding {
	var out []Binding
	for _, seq := range slices.Sorted(maps.Keys(k.bindings[ctx])) {
		out = append(out, Binding{Context: ctx, Keys: seq, Command: k.bindings[ctx][seq]})
	}
	return out
}

// Lookup returns the command bound to seq in ctx's chain.
func (k *Keymap) Lookup(ctx Context, seq string) (string, bool) {
	for _, c := range ctx.Chain() {
		if id, ok := k.bindings[c][seq]; ok {
			return id, true
		}
	}
	return "", false
}

// KeysFor returns the sequences that run id in ctx, the context's own first.
func (k *Keymap) KeysFor(ctx Context, id string) []string {
	var out []string
	for _, c := range ctx.Chain() {
		for _, b := range k.Bindings(c) {
			if b.Command != id {
				continue
			}
			// A more specific context's binding of the same keys hides this one.
			if got, _ := k.Lookup(ctx, b.Keys); got == id && !slices.Contains(out, b.Keys) {
				out = append(out, b.Keys)
			}
		}
	}
	return out
}

// hasLonger reports whether any context in ctx's chain binds a sequence that starts
// with seq and is longer.
func (k *Keymap) hasLonger(ctx Context, seq string) bool {
	for _, c := range ctx.Chain() {
		for b := range k.bindings[c] {
			if strings.HasPrefix(b, seq+" ") {
				return true
			}
		}
	}
	return false
}

// Conflict is a binding that is hard or impossible to reach.
type Conflict struct {
	Context Context
	Keys    string
	Command string
	Reason  string
}

// Conflicts reports bindings that are hard to reach: a sequence that starts another one
// in the same context runs only after the chord timeout. Esc is exempt: waiting for a
// digit after it is the Esc-digit convention.
func (k *Keymap) Conflicts() []Conflict {
	var out []Conflict
	for _, ctx := range Contexts {
		for _, b := range k.Bindings(ctx) {
			if b.Keys == "esc" {
				continue
			}
			for _, other := range k.Bindings(ctx) {
				if strings.HasPrefix(other.Keys, b.Keys+" ") {
					out = append(out, Conflict{Context: ctx, Keys: b.Keys, Command: b.Command,
						Reason: fmt.Sprintf("also starts %q (%s), so it runs only after the chord timeout", Display(other.Keys), other.Command)})
					break
				}
			}
		}
	}
	return out
}
