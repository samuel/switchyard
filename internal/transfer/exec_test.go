package transfer

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"

	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

var (
	older = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	newer = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
)

func setMtime(t *testing.T, fsys vfs.FS, p string, mt time.Time) {
	t.Helper()
	if err := fsys.(vfs.Chtimeser).Chtimes(t.Context(), p, mt); err != nil {
		t.Fatal(err)
	}
}

func TestConflictPolicies(t *testing.T) {
	tests := []struct {
		policy   ConflictPolicy
		srcData  string
		srcTime  time.Time
		dstData  string
		dstTime  time.Time
		state    State
		want     []string // destination tree
		skipped  int64
		errorSub string
	}{
		{policy: ConflictFail, srcData: "new", dstData: "old", state: StateFailed, want: []string{"f=old"}, errorSub: "exists"},
		{policy: ConflictOverwrite, srcData: "new", dstData: "old", state: StateCompleted, want: []string{"f=new"}},
		{policy: ConflictSkip, srcData: "new", dstData: "old", state: StateCompleted, want: []string{"f=old"}, skipped: 1},
		{policy: ConflictSkipSame, srcData: "abc", srcTime: older, dstData: "xyz", dstTime: older, state: StateCompleted, want: []string{"f=xyz"}, skipped: 1},
		{policy: ConflictSkipSame, srcData: "abc", srcTime: newer, dstData: "xyz", dstTime: older, state: StateCompleted, want: []string{"f=abc"}},
		{policy: ConflictSkipSame, srcData: "abcd", srcTime: older, dstData: "xyz", dstTime: older, state: StateCompleted, want: []string{"f=abcd"}},
		{policy: ConflictNewer, srcData: "new", srcTime: newer, dstData: "old", dstTime: older, state: StateCompleted, want: []string{"f=new"}},
		{policy: ConflictNewer, srcData: "new", srcTime: older, dstData: "old", dstTime: newer, state: StateCompleted, want: []string{"f=old"}, skipped: 1},
		{policy: ConflictRename, srcData: "new", dstData: "old", state: StateCompleted, want: []string{"f (1)=new", "f=old"}},
		{policy: ConflictContinue, srcData: "hello world", dstData: "hello", state: StateCompleted, want: []string{"f=hello world"}},
		{policy: ConflictContinue, srcData: "hello", dstData: "hello", state: StateCompleted, want: []string{"f=hello"}, skipped: 1},
		{policy: ConflictContinue, srcData: "hello world", dstData: "jello", state: StateFailed, want: []string{"f=jello"}, errorSub: "not a prefix"},
		{policy: ConflictContinue, srcData: "hi", dstData: "hello", state: StateFailed, want: []string{"f=hello"}, errorSub: "larger"},
	}
	for _, tt := range tests {
		t.Run(tt.policy.String(), func(t *testing.T) {
			e := newEnv(t)
			mkdirs(t, e.src, "/s")
			mkdirs(t, e.dst, "/d")
			writeFile(t, e.src, "/s/f", tt.srcData)
			writeFile(t, e.dst, "/d/f", tt.dstData)
			if !tt.srcTime.IsZero() {
				setMtime(t, e.src, "/s/f", tt.srcTime)
				setMtime(t, e.dst, "/d/f", tt.dstTime)
			}
			st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/f")}, Dest: loc(dstSite, "/d"), Conflict: tt.policy})
			wantState(t, st, tt.state)
			wantTree(t, e.dst, "/d", tt.want...)
			if st.Progress.Skipped != tt.skipped {
				t.Errorf("skipped = %d, want %d", st.Progress.Skipped, tt.skipped)
			}
			if tt.errorSub != "" && (len(st.Errors) != 1 || !strings.Contains(st.Errors[0].Err, tt.errorSub)) {
				t.Errorf("errors = %+v, want one containing %q", st.Errors, tt.errorSub)
			}
		})
	}
}

// answerPrompts answers every prompt on r with answer until ctx ends, recording the
// prompts it saw. It returns once the subscription is registered.
func answerPrompts(ctx context.Context, t *testing.T, r *Runner, answer func(registry.Prompt) registry.Answer) func() []registry.Prompt {
	var mu sync.Mutex
	var prompts []registry.Prompt
	go func() {
		for ev, err := range r.Subscribe(ctx, EventFilter{Prompts: true}) {
			if err != nil {
				return
			}
			if ev.Prompt == nil {
				continue
			}
			mu.Lock()
			prompts = append(prompts, ev.Prompt.Prompt)
			mu.Unlock()
			if err := r.AnswerPrompt(ev.Prompt.ID, answer(ev.Prompt.Prompt)); err != nil {
				t.Errorf("answer: %v", err)
			}
		}
	}()
	for {
		r.mu.Lock()
		ok := r.hasPrompterLocked("")
		r.mu.Unlock()
		if ok {
			break
		}
		time.Sleep(time.Millisecond)
	}
	return func() []registry.Prompt {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(prompts)
	}
}

func TestConflictAsk(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	for _, n := range []string{"a", "b", "c"} {
		writeFile(t, e.src, "/s/"+n, "new")
		writeFile(t, e.dst, "/d/"+n, "old")
	}
	r := e.runner()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	seen := answerPrompts(ctx, t, r, func(registry.Prompt) registry.Answer {
		return registry.Answer{Choice: "rename", ApplyToAll: true}
	})
	st := wait(t, r, submit(t, r, Spec{
		Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/a"), loc(srcSite, "/s/b"), loc(srcSite, "/s/c")},
		Dest: loc(dstSite, "/d"), Conflict: ConflictAsk,
	}))
	wantState(t, st, StateCompleted)
	wantTree(t, e.dst, "/d", "a (1)=new", "a=old", "b (1)=new", "b=old", "c (1)=new", "c=old")
	prompts := seen()
	if len(prompts) != 1 {
		t.Fatalf("prompted %d times, want 1 (apply to all)", len(prompts))
	}
	if p := prompts[0]; p.Key != "transfer.conflict" || !slices.Contains(p.Choices, "overwrite") || !p.AllowApplyToAll {
		t.Errorf("prompt = %+v", p)
	}
}

func TestConflictAskWithoutPrompter(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	writeFile(t, e.src, "/s/f", "new")
	writeFile(t, e.dst, "/d/f", "old")
	st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/f")}, Dest: loc(dstSite, "/d"), Conflict: ConflictAsk})
	wantState(t, st, StateFailed)
	wantTree(t, e.dst, "/d", "f=old")
}

// funcPrompter answers prompts with a function.
type funcPrompter func(registry.Prompt) registry.Answer

func (f funcPrompter) Prompt(_ context.Context, q registry.Prompt) (registry.Answer, error) {
	return f(q), nil
}

func TestConflictAskLocalPrompter(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	for _, n := range []string{"a", "b", "c"} {
		writeFile(t, e.src, "/s/"+n, "new")
		writeFile(t, e.dst, "/d/"+n, "old")
	}
	var mu sync.Mutex
	asked := 0
	e.opts.Prompter = funcPrompter(func(q registry.Prompt) registry.Answer {
		mu.Lock()
		defer mu.Unlock()
		asked++
		if q.Key != "transfer.conflict" {
			t.Errorf("prompt key %q", q.Key)
		}
		return registry.Answer{Choice: ConflictOverwrite.String(), ApplyToAll: true}
	})
	st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s")}, Dest: loc(dstSite, "/"), DestName: "d", Conflict: ConflictAsk})
	wantState(t, st, StateCompleted)
	wantTree(t, e.dst, "/d", "a=new", "b=new", "c=new")
	if asked != 1 {
		t.Errorf("asked %d times; apply to all should stop further prompts", asked)
	}
}

// recordOps records the operations a mem backend sees.
func recordOps(fsys *mem.FS) func() []string {
	var mu sync.Mutex
	var ops []string
	fsys.SetFaults(mem.Faults{Inject: func(op, p string, _ int64) error {
		mu.Lock()
		defer mu.Unlock()
		ops = append(ops, op+" "+p)
		return nil
	}})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(ops)
	}
}

func TestServerSideCopy(t *testing.T) {
	e := newEnv(t)
	// Two instances on one store, as a pool would open them.
	store := mem.NewStore()
	src, dst := store.NewFS(), store.NewFS()
	e.conns.set(srcSite, src)
	e.conns.set(dstSite, dst)
	mkdirs(t, src, "/s", "/d")
	writeFile(t, src, "/s/f", "data")
	srcOps, dstOps := recordOps(src), recordOps(dst)
	st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/f")}, Dest: loc(dstSite, "/d")})
	wantState(t, st, StateCompleted)
	wantTree(t, dst, "/d", "f=data")
	if !slices.Contains(dstOps(), "copy /s/f") {
		t.Errorf("destination ops %q, want a server-side copy", dstOps())
	}
	if slices.ContainsFunc(srcOps(), func(s string) bool { return strings.HasPrefix(s, "open") }) {
		t.Errorf("source was opened: %q", srcOps())
	}
}

func TestStreamedCopyUsesPartial(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	writeFile(t, e.src, "/s/f", "data")
	setMtime(t, e.src, "/s/f", older)
	ops := recordOps(e.dst)
	st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/f")}, Dest: loc(dstSite, "/d")})
	wantState(t, st, StateCompleted)
	wantTree(t, e.dst, "/d", "f=data")
	got := ops()
	if !slices.Contains(got, "create /d/f.switchyard-partial") || !slices.Contains(got, "rename /d/f.switchyard-partial") {
		t.Errorf("destination ops %q, want a partial renamed into place", got)
	}
	de, err := e.dst.Stat(t.Context(), "/d/f")
	if err != nil {
		t.Fatal(err)
	}
	if !de.ModTime.Equal(older) {
		t.Errorf("mtime = %v, want %v", de.ModTime, older)
	}
}

func TestTrashFallback(t *testing.T) {
	tests := []struct {
		name     string
		fallback TrashFallback
		answer   *bool // nil: no prompter
		state    State
		gone     bool
	}{
		{name: "permanent", fallback: FallbackPermanent, state: StateCompleted, gone: true},
		{name: "fail", fallback: FallbackFail, state: StateFailed},
		{name: "ask yes", fallback: FallbackAsk, answer: new(true), state: StateCompleted, gone: true},
		{name: "ask no", fallback: FallbackAsk, answer: new(false), state: StateCompleted},
		{name: "ask nobody", fallback: FallbackAsk, state: StateFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			mkdirs(t, e.src, "/s", "/s/dir")
			writeFile(t, e.src, "/s/dir/f", "x")
			e.conns.set(srcSite, coreOnly{e.src}) // no trash
			r := e.runner()
			if tt.answer != nil {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				answerPrompts(ctx, t, r, func(p registry.Prompt) registry.Answer {
					if p.Key != "transfer.trash-fallback" {
						t.Errorf("prompt key %q", p.Key)
					}
					return registry.Answer{Yes: *tt.answer}
				})
			}
			st := wait(t, r, submit(t, r, Spec{Kind: KindDelete, Sources: []vfs.Location{loc(srcSite, "/s/dir")}, TrashFallback: tt.fallback}))
			wantState(t, st, tt.state)
			_, err := e.src.Stat(t.Context(), "/s/dir")
			if gone := errors.Is(err, vfs.ErrNotExist); gone != tt.gone {
				t.Errorf("removed = %v, want %v", gone, tt.gone)
			}
		})
	}
}

func TestCanTrashError(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	writeFile(t, e.src, "/s/f", "x")
	writeFile(t, e.src, "/s/g", "y")
	var mu sync.Mutex
	failed := map[string]bool{}
	e.src.SetFaults(mem.Faults{Inject: func(op, p string, _ int64) error {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case op == "cantrash" && p == "/s/f" && !failed[p]:
			failed[p] = true
			return vfs.ErrConnection // retried
		case op == "cantrash" && p == "/s/g":
			return vfs.ErrPermission // a task failure, never the fallback
		}
		return nil
	}})
	st := e.run(Spec{Kind: KindDelete, Sources: []vfs.Location{loc(srcSite, "/s/f"), loc(srcSite, "/s/g")}, TrashFallback: FallbackPermanent})
	wantState(t, st, StateFailed)
	wantTree(t, e.src, "/s", "g=y")
	if got := e.src.Store().Trashed(); !slices.Equal(got, []string{"/s/f"}) {
		t.Errorf("trashed %q", got)
	}
	if len(st.Errors) != 1 || st.Errors[0].Path != "/s/g" {
		t.Errorf("errors = %+v", st.Errors)
	}
}

func TestSymlinkModes(t *testing.T) {
	setup := func(t *testing.T, e *env) {
		mkdirs(t, e.src, "/s", "/s/dir", "/s/dir/inner")
		writeFile(t, e.src, "/s/dir/inner/f", "x")
		writeFile(t, e.src, "/s/file", "y")
		sl := e.src
		for target, link := range map[string]string{"file": "/s/dir/flink", "inner": "/s/dir/dlink", "..": "/s/dir/loop"} {
			if err := sl.Symlink(t.Context(), target, link); err != nil {
				t.Fatal(err)
			}
		}
		mkdirs(t, e.dst, "/d")
	}
	tests := []struct {
		mode  SymlinkMode
		want  []string
		state State
	}{
		{mode: SymlinksPreserve, state: StateCompleted, want: []string{"dir", "dir/dlink->inner", "dir/flink->file", "dir/inner", "dir/inner/f=x", "dir/loop->.."}},
		{mode: SymlinksSkip, state: StateCompleted, want: []string{"dir", "dir/inner", "dir/inner/f=x"}},
		// The loop link points at /s, which holds dir again; following stops there.
		{mode: SymlinksFollow, state: StateFailed},
	}
	for _, tt := range tests {
		t.Run(tt.mode.String(), func(t *testing.T) {
			e := newEnv(t)
			setup(t, e)
			st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/dir")}, Dest: loc(dstSite, "/d"), Symlinks: tt.mode})
			wantState(t, st, tt.state)
			if tt.want != nil {
				wantTree(t, e.dst, "/d", tt.want...)
			}
		})
	}
}

// Following links copies targets and stops at loops instead of recursing forever.
func TestSymlinkFollowLoop(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s", "/s/dir", "/s/dir/inner")
	writeFile(t, e.src, "/s/dir/inner/f", "x")
	writeFile(t, e.src, "/s/file", "y")
	for target, link := range map[string]string{"../file": "/s/dir/flink", "inner": "/s/dir/dlink", ".": "/s/dir/inner/self"} {
		if err := e.src.Symlink(t.Context(), target, link); err != nil {
			t.Fatal(err)
		}
	}
	mkdirs(t, e.dst, "/d")
	st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/dir")}, Dest: loc(dstSite, "/d"), Symlinks: SymlinksFollow})
	wantState(t, st, StateCompleted)
	// dlink and inner are the same directory: whichever comes first is copied, the
	// other is a loop. "dlink" sorts first.
	wantTree(t, e.dst, "/d", "dir", "dir/dlink", "dir/dlink/f=x", "dir/flink=y")
	var loops int
	for _, te := range st.Errors {
		if te.Skipped && strings.Contains(te.Err, "loop") {
			loops++
		}
	}
	if loops != 2 { // dir/inner, and dlink/self
		t.Errorf("errors = %+v, want 2 skipped loops", st.Errors)
	}
}

func TestNameCollisions(t *testing.T) {
	nfc, nfd := norm.NFC.String("café"), norm.NFD.String("café")
	if nfc == nfd {
		t.Fatal("test names are equal")
	}
	t.Run("normalization", func(t *testing.T) {
		e := newEnv(t)
		mkdirs(t, e.src, "/s", "/s/dir")
		writeFile(t, e.src, "/s/dir/"+nfc, "c")
		writeFile(t, e.src, "/s/dir/"+nfd, "d")
		mkdirs(t, e.dst, "/d")
		st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/dir")}, Dest: loc(dstSite, "/d")})
		wantState(t, st, StateFailed)
		if len(st.Errors) != 1 || !strings.Contains(st.Errors[0].Err, "collides") {
			t.Errorf("errors = %+v", st.Errors)
		}
		if got := tree(t, e.dst, "/d"); len(got) != 2 {
			t.Errorf("destination %q, want the directory and one file", got)
		}
	})
	t.Run("case on an insensitive destination", func(t *testing.T) {
		e := newEnv(t)
		mkdirs(t, e.src, "/s", "/s/dir")
		writeFile(t, e.src, "/s/dir/README", "1")
		writeFile(t, e.src, "/s/dir/readme", "2")
		e.conns.set(dstSite, withCaps{e.dst, vfs.Caps{CaseInsensitive: true}})
		// The root has no name to probe, so the reported caps hold.
		st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/dir")}, Dest: loc(dstSite, "/")})
		wantState(t, st, StateFailed)
		wantTree(t, e.dst, "/", "dir", "dir/README=1")
	})
	t.Run("case on a sensitive volume of an insensitive backend", func(t *testing.T) {
		e := newEnv(t)
		mkdirs(t, e.src, "/s", "/s/dir")
		writeFile(t, e.src, "/s/dir/README", "1")
		writeFile(t, e.src, "/s/dir/readme", "2")
		mkdirs(t, e.dst, "/d", "/d/1")
		e.conns.set(dstSite, withCaps{e.dst, vfs.Caps{CaseInsensitive: true}})
		st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/dir")}, Dest: loc(dstSite, "/d/1")})
		wantState(t, st, StateCompleted)
		wantTree(t, e.dst, "/d/1", "dir", "dir/README=1", "dir/readme=2")
	})
	t.Run("case on a sensitive destination", func(t *testing.T) {
		e := newEnv(t)
		mkdirs(t, e.src, "/s", "/s/dir")
		writeFile(t, e.src, "/s/dir/README", "1")
		writeFile(t, e.src, "/s/dir/readme", "2")
		mkdirs(t, e.dst, "/d")
		st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/dir")}, Dest: loc(dstSite, "/d")})
		wantState(t, st, StateCompleted)
		wantTree(t, e.dst, "/d", "dir", "dir/README=1", "dir/readme=2")
	})
	t.Run("existing name matches by NFC", func(t *testing.T) {
		e := newEnv(t)
		mkdirs(t, e.src, "/s")
		writeFile(t, e.src, "/s/"+nfd, "new")
		mkdirs(t, e.dst, "/d")
		writeFile(t, e.dst, "/d/"+nfc, "old")
		st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/"+nfd)}, Dest: loc(dstSite, "/d"), Conflict: ConflictOverwrite})
		wantState(t, st, StateCompleted)
		wantTree(t, e.dst, "/d", nfc+"=new")
	})
}

func TestCopyIntoItself(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s", "/s/a")
	st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s")}, Dest: loc(srcSite, "/s/a")})
	wantState(t, st, StateFailed)
	wantTree(t, e.src, "/s", "a")
}

func TestPreserveAttrs(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s", "/s/dir")
	writeFile(t, e.src, "/s/dir/f", "x")
	if err := e.src.Chmod(t.Context(), "/s/dir/f", 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.src.Chmod(t.Context(), "/s/dir", 0o700); err != nil {
		t.Fatal(err)
	}
	setMtime(t, e.src, "/s/dir/f", older)
	setMtime(t, e.src, "/s/dir", newer)
	mkdirs(t, e.dst, "/d")
	st := e.run(Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/dir")}, Dest: loc(dstSite, "/d")})
	wantState(t, st, StateCompleted)
	for p, want := range map[string]struct {
		mt   time.Time
		mode uint32
	}{"/d/dir": {newer, 0o700}, "/d/dir/f": {older, 0o600}} {
		got, err := e.dst.Stat(t.Context(), p)
		if err != nil {
			t.Fatal(err)
		}
		if !got.ModTime.Equal(want.mt) || uint32(got.Mode.Perm()) != want.mode {
			t.Errorf("%s: mtime %v mode %v, want %v %o", p, got.ModTime, got.Mode.Perm(), want.mt, want.mode)
		}
	}
}
