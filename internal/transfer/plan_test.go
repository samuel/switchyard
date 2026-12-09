package transfer

import (
	"slices"
	"strings"
	"testing"

	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/vfs"
)

// seedTree builds /s with a small tree on fsys:
//
//	/s/a/f1, /s/a/sub/f2, /s/a/.hidden, /s/a/x.tmp, /s/top
func seedTree(t *testing.T, fsys vfs.FS) {
	t.Helper()
	mkdirs(t, fsys, "/s", "/s/a", "/s/a/sub")
	writeFile(t, fsys, "/s/a/f1", "1")
	writeFile(t, fsys, "/s/a/sub/f2", "2")
	writeFile(t, fsys, "/s/a/.hidden", "h")
	writeFile(t, fsys, "/s/a/x.tmp", "x")
	writeFile(t, fsys, "/s/top", "t")
}

func TestGoldenPlans(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, e *env)
		spec  Spec
		plan  []string
		src   []string // tree of e.src below /s afterward; nil to skip the check
		dst   []string // tree of the destination below /d afterward; nil to skip
	}{
		{
			name: "copy tree",
			spec: Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/a"), loc(srcSite, "/s/top")}, Dest: loc(dstSite, "/d")},
			plan: []string{
				"mkdir /s/a -> /d/a",
				"post setattrs /d/a",
				"copy /s/a/.hidden -> /d/a/.hidden",
				"copy /s/a/f1 -> /d/a/f1",
				"mkdir /s/a/sub -> /d/a/sub",
				"post setattrs /d/a/sub",
				"copy /s/a/sub/f2 -> /d/a/sub/f2",
				"copy /s/a/x.tmp -> /d/a/x.tmp",
				"copy /s/top -> /d/top",
			},
			dst: []string{"a", "a/.hidden=h", "a/f1=1", "a/sub", "a/sub/f2=2", "a/x.tmp=x", "top=t"},
		},
		{
			name: "copy with filters",
			spec: Spec{
				Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/a")}, Dest: loc(dstSite, "/d"),
				Filters: Filters{Exclude: []string{"*.tmp"}, SkipHidden: true, MaxDepth: 1},
			},
			plan: []string{
				"mkdir /s/a -> /d/a",
				"post setattrs /d/a",
				"copy /s/a/f1 -> /d/a/f1",
				"mkdir /s/a/sub -> /d/a/sub",
				"post setattrs /d/a/sub",
			},
			dst: []string{"a", "a/f1=1", "a/sub"},
		},
		{
			name: "copy with include",
			spec: Spec{
				Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/a")}, Dest: loc(dstSite, "/d"),
				Filters: Filters{Include: []string{"f*"}}, NoModTime: true, NoMode: true,
			},
			plan: []string{
				"mkdir /s/a -> /d/a",
				"copy /s/a/f1 -> /d/a/f1",
				"mkdir /s/a/sub -> /d/a/sub",
				"copy /s/a/sub/f2 -> /d/a/sub/f2",
			},
			dst: []string{"a", "a/f1=1", "a/sub", "a/sub/f2=2"},
		},
		{
			name:  "copy into existing directory",
			setup: func(t *testing.T, e *env) { mkdirs(t, e.dst, "/d/a"); writeFile(t, e.dst, "/d/a/keep", "k") },
			spec:  Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/a/sub")}, Dest: loc(dstSite, "/d/a")},
			plan: []string{
				"mkdir /s/a/sub -> /d/a/sub",
				"post setattrs /d/a/sub",
				"copy /s/a/sub/f2 -> /d/a/sub/f2",
			},
			dst: []string{"a", "a/keep=k", "a/sub", "a/sub/f2=2"},
		},
		{
			name: "copy with a new name",
			spec: Spec{Kind: KindCopy, Sources: []vfs.Location{loc(srcSite, "/s/top")}, Dest: loc(dstSite, "/d"), DestName: "renamed"},
			plan: []string{"copy /s/top -> /d/renamed"},
			dst:  []string{"renamed=t"},
		},
		{
			name: "move across sites",
			spec: Spec{Kind: KindMove, Sources: []vfs.Location{loc(srcSite, "/s/a/sub"), loc(srcSite, "/s/top")}, Dest: loc(dstSite, "/d")},
			plan: []string{
				"mkdir /s/a/sub -> /d/sub",
				"post setattrs /d/sub",
				"post remove /s/a/sub",
				"copy /s/a/sub/f2 -> /d/sub/f2",
				"copy /s/top -> /d/top",
			},
			src: []string{"a", "a/.hidden=h", "a/f1=1", "a/x.tmp=x"},
			dst: []string{"sub", "sub/f2=2", "top=t"},
		},
		{
			name: "move with filters keeps the rest",
			spec: Spec{
				Kind: KindMove, Sources: []vfs.Location{loc(srcSite, "/s/a")}, Dest: loc(dstSite, "/d"),
				Filters: Filters{Exclude: []string{"*.tmp", "sub"}}, NoModTime: true, NoMode: true,
			},
			plan: []string{
				"mkdir /s/a -> /d/a",
				"post remove /s/a",
				"copy /s/a/.hidden -> /d/a/.hidden",
				"copy /s/a/f1 -> /d/a/f1",
			},
			src: []string{"a", "a/sub", "a/sub/f2=2", "a/x.tmp=x", "top=t"},
			dst: []string{"a", "a/.hidden=h", "a/f1=1"},
		},
		{
			name: "delete to trash",
			spec: Spec{Kind: KindDelete, Sources: []vfs.Location{loc(srcSite, "/s/a"), loc(srcSite, "/s/top")}},
			plan: []string{"trash /s/a", "trash /s/top"},
			src:  []string{},
		},
		{
			name: "delete permanently",
			spec: Spec{Kind: KindDelete, DeleteMode: DeletePermanent, Sources: []vfs.Location{loc(srcSite, "/s/a"), loc(srcSite, "/s/top")}},
			plan: []string{"removeall /s/a", "remove /s/top"},
			src:  []string{},
		},
		{
			name: "delete with filters",
			spec: Spec{
				Kind: KindDelete, DeleteMode: DeletePermanent, Sources: []vfs.Location{loc(srcSite, "/s/a")},
				Filters: Filters{Exclude: []string{"*.tmp"}},
			},
			plan: []string{
				"post remove /s/a",
				"remove /s/a/.hidden",
				"remove /s/a/f1",
				"post remove /s/a/sub",
				"remove /s/a/sub/f2",
			},
			src: []string{"a", "a/x.tmp=x", "top=t"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			seedTree(t, e.src)
			mkdirs(t, e.dst, "/d")
			if tt.setup != nil {
				tt.setup(t, e)
			}
			st := e.run(tt.spec)
			wantState(t, st, StateCompleted)
			if got := e.plan(); !slices.Equal(got, tt.plan) {
				t.Errorf("plan:\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(tt.plan, "\n     "))
			}
			if tt.src != nil {
				wantTree(t, e.src, "/s", tt.src...)
			}
			if tt.dst != nil {
				wantTree(t, e.dst, "/d", tt.dst...)
			}
		})
	}
}

func TestMoveWithinSite(t *testing.T) {
	e := newEnv(t)
	seedTree(t, e.src)
	mkdirs(t, e.src, "/d", "/d/a")
	writeFile(t, e.src, "/d/a/keep", "k")
	st := e.run(Spec{Kind: KindMove, Sources: []vfs.Location{loc(srcSite, "/s/a"), loc(srcSite, "/s/top")}, Dest: loc(srcSite, "/d")})
	wantState(t, st, StateCompleted)
	// /d/a exists, so the directory merges and its children are renamed one by one.
	want := []string{
		"post remove /s/a",
		"rename /s/a/.hidden -> /d/a/.hidden",
		"rename /s/a/f1 -> /d/a/f1",
		"rename /s/a/sub -> /d/a/sub",
		"rename /s/a/x.tmp -> /d/a/x.tmp",
		"rename /s/top -> /d/top",
	}
	if got := e.plan(); !slices.Equal(got, want) {
		t.Errorf("plan:\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
	}
	wantTree(t, e.src, "/s")
	wantTree(t, e.src, "/d", "a", "a/.hidden=h", "a/f1=1", "a/keep=k", "a/sub", "a/sub/f2=2", "a/x.tmp=x", "top=t")
	if st.Progress.Files != 5 || st.Progress.FilesTotal != 5 {
		t.Errorf("files %d of %d, want 5 of 5", st.Progress.Files, st.Progress.FilesTotal)
	}
}

// When Rename isn't supported (across devices), a move falls back to copy and delete.
func TestMoveRenameFallback(t *testing.T) {
	e := newEnv(t)
	seedTree(t, e.src)
	mkdirs(t, e.src, "/d")
	e.src.SetFaults(mem.Faults{Inject: func(op, p string, _ int64) error {
		if op == "rename" && strings.HasPrefix(p, "/s/") {
			return vfs.ErrNotSupported
		}
		return nil
	}})
	st := e.run(Spec{Kind: KindMove, Sources: []vfs.Location{loc(srcSite, "/s/a")}, Dest: loc(srcSite, "/d"), NoModTime: true, NoMode: true})
	wantState(t, st, StateCompleted)
	wantTree(t, e.src, "/s", "top=t")
	wantTree(t, e.src, "/d", "a", "a/.hidden=h", "a/f1=1", "a/sub", "a/sub/f2=2", "a/x.tmp=x")
	if st.Progress.Files != st.Progress.FilesTotal {
		t.Errorf("files %d of %d", st.Progress.Files, st.Progress.FilesTotal)
	}
}
