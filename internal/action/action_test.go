package action

import (
	"testing"

	"samuelks.com/switchyard/internal/vfs"
)

func TestSpecCheck(t *testing.T) {
	good := Spec{ID: "mem.fill", Label: "Fill", Params: []vfs.ParamSpec{{Key: "n", Kind: vfs.ParamInt}}}
	if err := good.Check("mem"); err != nil {
		t.Fatal(err)
	}
	bad := []Spec{
		{ID: "fill", Label: "x"},
		{ID: "s3.fill", Label: "x"},
		{ID: "mem.", Label: "x"},
		{ID: "mem.x"},
		{ID: "mem.x", Label: "x", MinEntries: 3, MaxEntries: 2},
		{ID: "mem.x", Label: "x", Params: []vfs.ParamSpec{{Key: "a"}, {Key: "a"}}},
		{ID: "mem.x", Label: "x", Params: []vfs.ParamSpec{{Key: "a", Kind: vfs.ParamEnum}}},
	}
	for _, s := range bad {
		if err := s.Check("mem"); err == nil {
			t.Errorf("Check(%+v): expected an error", s)
		}
	}
}

func TestSpecResolve(t *testing.T) {
	entries := Spec{
		ID: "mem.x", Label: "x", Scope: ScopeEntries, MaxEntries: 2,
		Params: []vfs.ParamSpec{{Key: "n", Kind: vfs.ParamInt, Default: "3"}},
	}
	req, err := entries.Resolve(Request{ID: "mem.x", Dir: "/d", Paths: []string{"/d/a"}})
	if err != nil {
		t.Fatal(err)
	}
	if req.Params["n"] != "3" {
		t.Errorf("default not applied: %v", req.Params)
	}

	dir := Spec{ID: "mem.y", Label: "y", Scope: ScopeDirectory}
	cases := []struct {
		spec Spec
		req  Request
	}{
		{entries, Request{ID: "mem.other", Dir: "/d", Paths: []string{"/d/a"}}},
		{entries, Request{ID: "mem.x", Dir: "/d"}},
		{entries, Request{ID: "mem.x", Dir: "/d", Paths: []string{"/a", "/b", "/c"}}},
		{entries, Request{ID: "mem.x", Dir: "rel", Paths: []string{"/a"}}},
		{entries, Request{ID: "mem.x", Dir: "/d", Paths: []string{"a"}}},
		{entries, Request{ID: "mem.x", Dir: "/d", Paths: []string{"/a"}, Params: map[string]string{"n": "x"}}},
		{dir, Request{ID: "mem.y", Dir: "/d", Paths: []string{"/a"}}},
	}
	for i, c := range cases {
		if _, err := c.spec.Resolve(c.req); err == nil {
			t.Errorf("case %d: expected an error", i)
		}
	}
}

func TestProgressReportNil(t *testing.T) {
	var f ProgressFunc
	f.Report(Progress{Message: "no panic"})
	var got Progress
	f = func(p Progress) { got = p }
	f.Report(Progress{Message: "hi", Done: 1, Total: 2})
	if got.Message != "hi" {
		t.Errorf("got %+v", got)
	}
}
