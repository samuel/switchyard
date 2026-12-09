package vfs

import (
	"errors"
	"testing"
)

func TestClean(t *testing.T) {
	tests := map[string]string{
		"":         "/",
		"/":        "/",
		"a":        "/a",
		"/a/b/":    "/a/b",
		"/a/../..": "/",
		"//a//b":   "/a/b",
		"/a/./b":   "/a/b",
		`/a\b`:     `/a\b`,
	}
	for in, want := range tests {
		if got := Clean(in); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestJoin(t *testing.T) {
	if got := Join("/a", "b/", "../c"); got != "/a/c" {
		t.Errorf("Join = %q", got)
	}
	if got := Join(); got != "/" {
		t.Errorf("Join() = %q", got)
	}
}

func TestSplitBaseDir(t *testing.T) {
	tests := []struct{ p, dir, name, base string }{
		{"/", "/", "", "/"},
		{"/a", "/", "a", "a"},
		{"/a/b", "/a", "b", "b"},
		{"/a/b c/d", "/a/b c", "d", "d"},
	}
	for _, tt := range tests {
		dir, name := Split(tt.p)
		if dir != tt.dir || name != tt.name {
			t.Errorf("Split(%q) = %q, %q", tt.p, dir, name)
		}
		if got := Base(tt.p); got != tt.base {
			t.Errorf("Base(%q) = %q", tt.p, got)
		}
		if got := Dir(tt.p); got != tt.dir {
			t.Errorf("Dir(%q) = %q", tt.p, got)
		}
	}
}

func TestIsWithin(t *testing.T) {
	tests := []struct {
		p, dir string
		want   bool
	}{
		{"/a", "/", true},
		{"/", "/", true},
		{"/a", "/a", true},
		{"/a/b", "/a", true},
		{"/ab", "/a", false},
		{"/a", "/a/b", false},
	}
	for _, tt := range tests {
		if got := IsWithin(tt.p, tt.dir); got != tt.want {
			t.Errorf("IsWithin(%q, %q) = %v", tt.p, tt.dir, got)
		}
	}
}

func TestCheckPath(t *testing.T) {
	for _, ok := range []string{"/", "/a", "/a b/c", "/bad\xff"} {
		if err := CheckPath("op", ok); err != nil {
			t.Errorf("CheckPath(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "a", "/a/", "/a/../b", "/a//b", "/a\x00b", "/."} {
		if err := CheckPath("op", bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("CheckPath(%q) = %v, want ErrInvalid", bad, err)
		}
	}
}

func TestCheckName(t *testing.T) {
	for _, ok := range []string{"a", "a b", "...", "bad\xff"} {
		if err := CheckName(ok); err != nil {
			t.Errorf("CheckName(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", ".", "..", "a/b", "a\x00"} {
		if err := CheckName(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("CheckName(%q) = %v, want ErrInvalid", bad, err)
		}
	}
}
