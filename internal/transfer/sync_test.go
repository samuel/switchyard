package transfer

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/vfs"
)

func syncSpec(opts SyncOptions) Spec {
	return Spec{Kind: KindSync, Sources: []vfs.Location{loc(srcSite, "/s")}, Dest: loc(dstSite, "/d"), Sync: &opts, DeleteMode: DeletePermanent}
}

// seedSync makes a source tree, syncs it to /d, then changes both sides.
func seedSync(t *testing.T, e *env) {
	t.Helper()
	mkdirs(t, e.src, "/s", "/s/sub")
	writeFile(t, e.src, "/s/same", "same")
	writeFile(t, e.src, "/s/changed", "v1")
	writeFile(t, e.src, "/s/sub/f", "f")
	wantState(t, e.run(syncSpec(SyncOptions{})), StateCompleted)
	writeFile(t, e.src, "/s/changed", "v22")
	writeFile(t, e.src, "/s/new", "new")
	mkdirs(t, e.dst, "/d/extra", "/d/sub/extradir")
	writeFile(t, e.dst, "/d/extra/x", "x")
	writeFile(t, e.dst, "/d/sub/extradir/y", "y")
	writeFile(t, e.dst, "/d/sub/old", "old")
}

func TestSyncUpdate(t *testing.T) {
	e := newEnv(t)
	seedSync(t, e)
	var mu sync.Mutex
	var writes []string
	e.dst.SetFaults(mem.Faults{Inject: func(op, p string, _ int64) error {
		if op == "create" {
			mu.Lock()
			writes = append(writes, p)
			mu.Unlock()
		}
		return nil
	}})
	st := e.run(syncSpec(SyncOptions{}))
	wantState(t, st, StateCompleted)
	wantTree(t, e.dst, "/d", "changed=v22", "extra", "extra/x=x", "new=new", "same=same", "sub", "sub/extradir", "sub/extradir/y=y", "sub/f=f", "sub/old=old")
	slices.Sort(writes)
	if want := []string{"/d/changed.switchyard-partial", "/d/new.switchyard-partial"}; !slices.Equal(writes, want) {
		t.Errorf("wrote %v, want %v", writes, want)
	}
	if st.Progress.Files != 2 {
		t.Errorf("files %d, want 2", st.Progress.Files)
	}
}

func TestSyncMirror(t *testing.T) {
	e := newEnv(t)
	seedSync(t, e)
	st := e.run(syncSpec(SyncOptions{Mirror: true}))
	wantState(t, st, StateCompleted)
	wantTree(t, e.dst, "/d", "changed=v22", "new=new", "same=same", "sub", "sub/f=f")
	// Extraneous directories go as one item each.
	var deletes []string
	for _, p := range e.plan() {
		if strings.HasPrefix(p, "remove") {
			deletes = append(deletes, p)
		}
	}
	slices.Sort(deletes)
	want := []string{"remove /d/sub/old", "removeall /d/extra", "removeall /d/sub/extradir"}
	if !slices.Equal(deletes, want) {
		t.Errorf("deletes %v, want %v", deletes, want)
	}
}

func TestSyncMirrorTrash(t *testing.T) {
	e := newEnv(t)
	seedSync(t, e)
	spec := syncSpec(SyncOptions{Mirror: true})
	spec.DeleteMode = DeleteTrash
	wantState(t, e.run(spec), StateCompleted)
	got := e.dst.Store().Trashed()
	slices.Sort(got)
	if want := []string{"/d/extra", "/d/sub/extradir", "/d/sub/old"}; !slices.Equal(got, want) {
		t.Errorf("trashed %v, want %v", got, want)
	}
}

func TestSyncDryRun(t *testing.T) {
	e := newEnv(t)
	seedSync(t, e)
	before := tree(t, e.dst, "/d")
	st := e.run(syncSpec(SyncOptions{Mirror: true, DryRun: true}))
	wantState(t, st, StateCompleted)
	wantTree(t, e.dst, "/d", before...)
	var got []string
	for _, p := range st.Plan {
		got = append(got, p.Op+" "+p.Path)
	}
	slices.Sort(got)
	want := []string{"copy /d/new", "delete /d/extra", "delete /d/sub/extradir", "delete /d/sub/old", "update /d/changed"}
	if !slices.Equal(got, want) || st.PlanTotal != len(want) {
		t.Errorf("plan %v (%d), want %v", got, st.PlanTotal, want)
	}
}

func TestSyncCompare(t *testing.T) {
	tests := []struct {
		mode CompareMode
		want string // content of /d/f after syncing
	}{
		// Same size, different content, different times.
		{CompareSizeMtime, "aaa"},
		{CompareSize, "bbb"},
		{CompareHash, "aaa"},
	}
	for _, tc := range tests {
		t.Run(tc.mode.String(), func(t *testing.T) {
			e := newEnv(t)
			mkdirs(t, e.src, "/s")
			mkdirs(t, e.dst, "/d")
			writeFile(t, e.src, "/s/f", "aaa")
			writeFile(t, e.dst, "/d/f", "bbb")
			old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
			if err := e.dst.Chtimes(t.Context(), "/d/f", old); err != nil {
				t.Fatal(err)
			}
			wantState(t, e.run(syncSpec(SyncOptions{Compare: tc.mode})), StateCompleted)
			if got := readFile(t, e.dst, "/d/f"); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}

	// Hash mode skips identical files even when their times differ.
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	writeFile(t, e.src, "/s/f", "same")
	writeFile(t, e.dst, "/d/f", "same")
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := e.dst.Chtimes(t.Context(), "/d/f", old); err != nil {
		t.Fatal(err)
	}
	st := e.run(syncSpec(SyncOptions{Compare: CompareHash}))
	wantState(t, st, StateCompleted)
	if de, _ := e.dst.Stat(t.Context(), "/d/f"); !de.ModTime.Equal(old) {
		t.Error("identical file was rewritten")
	}
}

func TestSyncCreatesDest(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s", "/s/a")
	writeFile(t, e.src, "/s/a/f", "1")
	wantState(t, e.run(syncSpec(SyncOptions{Mirror: true})), StateCompleted)
	wantTree(t, e.dst, "/d", "a", "a/f=1")
}

func TestSyncMirrorGuards(t *testing.T) {
	t.Run("empty source", func(t *testing.T) {
		e := newEnv(t)
		mkdirs(t, e.src, "/s")
		mkdirs(t, e.dst, "/d")
		writeFile(t, e.dst, "/d/keep", "k")
		st := e.run(syncSpec(SyncOptions{Mirror: true}))
		wantState(t, st, StateFailed)
		if !strings.Contains(st.Err, "allow-empty-source") {
			t.Errorf("err %q", st.Err)
		}
		wantTree(t, e.dst, "/d", "keep=k")
		wantState(t, e.run(syncSpec(SyncOptions{Mirror: true, AllowEmptySource: true})), StateCompleted)
		wantTree(t, e.dst, "/d")
	})
	t.Run("missing source", func(t *testing.T) {
		e := newEnv(t)
		mkdirs(t, e.dst, "/d")
		writeFile(t, e.dst, "/d/keep", "k")
		wantState(t, e.run(syncSpec(SyncOptions{Mirror: true})), StateFailed)
		wantTree(t, e.dst, "/d", "keep=k")
	})
	t.Run("max delete", func(t *testing.T) {
		e := newEnv(t)
		seedSync(t, e)
		st := e.run(syncSpec(SyncOptions{Mirror: true, MaxDelete: 2}))
		wantState(t, st, StateFailed)
		if !strings.Contains(st.Err, "delete 3 entries") {
			t.Errorf("err %q", st.Err)
		}
		if _, err := e.dst.Stat(t.Context(), "/d/sub/old"); err != nil {
			t.Error("deleted despite the limit")
		}
	})
	t.Run("listing error", func(t *testing.T) {
		e := newEnv(t)
		seedSync(t, e)
		e.src.SetFaults(mem.Faults{Inject: func(op, p string, _ int64) error {
			if op == "list" && p == "/s/sub" {
				return vfs.ErrPermission
			}
			return nil
		}})
		st := e.run(syncSpec(SyncOptions{Mirror: true}))
		wantState(t, st, StateFailed)
		// Nothing under /d/sub is deleted; the rest is mirrored.
		wantTree(t, e.dst, "/d", "changed=v22", "new=new", "same=same", "sub", "sub/extradir", "sub/extradir/y=y", "sub/f=f", "sub/old=old")
	})
}

// A file deleted from the destination by a mirror is checked against the source again
// when the deletion runs.
func TestSyncMirrorRecheck(t *testing.T) {
	e := newEnv(t)
	mkdirs(t, e.src, "/s")
	mkdirs(t, e.dst, "/d")
	writeFile(t, e.src, "/s/a", "a")
	writeFile(t, e.dst, "/d/late", "l")
	e.opts.hooks.exec = func(tk *task, run func() error) error {
		if tk.op == opRemove {
			writeFile(t, e.src, "/s/late", "l")
		}
		return run()
	}
	st := e.run(syncSpec(SyncOptions{Mirror: true}))
	wantState(t, st, StateCompleted)
	wantTree(t, e.dst, "/d", "a=a", "late=l")
}
