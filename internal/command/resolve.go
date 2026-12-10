package command

import "strings"

// Resolver turns key presses into commands, following chords. It is not safe for
// concurrent use.
type Resolver struct {
	km      *Keymap
	ctx     Context
	pending []string
}

// NewResolver returns a resolver for km.
func NewResolver(km *Keymap) *Resolver { return &Resolver{km: km} }

// Result is what a key press resolved to.
type Result struct {
	// Commands to run, in order: usually one; two when a key that didn't continue a
	// chord ran the chord's prefix and then its own binding.
	Commands []string
	// Pending means the key started or continued a chord; call Timeout if no key follows.
	Pending bool
	// Unbound means the key did nothing; a frontend may use it as text, such as a quick
	// search. Commands may still hold an earlier chord's prefix command.
	Unbound bool
}

// Pending returns the keys typed so far of an unfinished chord.
func (r *Resolver) Pending() string { return strings.Join(r.pending, " ") }

// Reset drops an unfinished chord.
func (r *Resolver) Reset() { r.pending = nil }

// Key resolves key (canonical, such as tea.KeyPressMsg.String()) in ctx.
func (r *Resolver) Key(ctx Context, key string) Result {
	if ctx != r.ctx {
		r.pending = nil
		r.ctx = ctx
	}
	seq := strings.Join(append(r.pending, key), " ")
	if r.km.hasLonger(ctx, seq) {
		r.pending = append(r.pending, key)
		return Result{Pending: true}
	}
	if id, ok := r.km.Lookup(ctx, seq); ok {
		r.pending = nil
		return Result{Commands: []string{id}}
	}
	if len(r.pending) == 0 {
		return Result{Unbound: true}
	}
	// The key doesn't continue the chord: run what the keys so far are bound to, then
	// the key on its own.
	prefix := r.Timeout()
	next := r.Key(ctx, key)
	next.Commands = append(prefix.Commands, next.Commands...)
	return next
}

// Timeout ends an unfinished chord, running the command its keys so far are bound to.
func (r *Resolver) Timeout() Result {
	if len(r.pending) == 0 {
		return Result{}
	}
	seq := strings.Join(r.pending, " ")
	r.pending = nil
	if id, ok := r.km.Lookup(r.ctx, seq); ok {
		return Result{Commands: []string{id}}
	}
	return Result{Unbound: true}
}
