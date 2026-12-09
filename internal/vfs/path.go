package vfs

import (
	"io/fs"
	"path"
	"strings"
)

// Backend paths are slash-separated, absolute, and cleaned ("/a/b"), whatever the host OS.
// A name may hold any bytes except '/' and NUL.

// Clean returns the shortest absolute path equivalent to p. A relative p is treated as
// relative to "/".
func Clean(p string) string {
	if p == "" || p[0] != '/' {
		p = "/" + p
	}
	return path.Clean(p)
}

// Join joins elements into a cleaned absolute path.
func Join(elem ...string) string {
	return Clean(path.Join(elem...))
}

// Split splits a cleaned path into its parent directory and final name. Split("/") returns
// ("/", "").
func Split(p string) (dir, name string) {
	if p == "/" {
		return "/", ""
	}
	i := strings.LastIndexByte(p, '/')
	dir = p[:i]
	if dir == "" {
		dir = "/"
	}
	return dir, p[i+1:]
}

// Base returns the final name of a cleaned path, or "/" for the root.
func Base(p string) string {
	if p == "/" {
		return "/"
	}
	_, name := Split(p)
	return name
}

// Dir returns the parent directory of a cleaned path. Dir("/") is "/".
func Dir(p string) string {
	dir, _ := Split(p)
	return dir
}

// IsWithin reports whether p is dir or a path inside it. Both must be clean.
func IsWithin(p, dir string) bool {
	if dir == "/" || p == dir {
		return true
	}
	return strings.HasPrefix(p, dir) && len(p) > len(dir) && p[len(dir)] == '/'
}

// CheckPath returns an error wrapping fs.ErrInvalid unless p is absolute, clean, and free of
// NUL bytes. Backends call it on every path argument.
func CheckPath(op, p string) error {
	if p == "" || p[0] != '/' || path.Clean(p) != p || strings.IndexByte(p, 0) >= 0 {
		return &fs.PathError{Op: op, Path: p, Err: ErrInvalid}
	}
	return nil
}

// CheckName returns an error wrapping fs.ErrInvalid unless name is a valid single path
// element: non-empty, not "." or "..", and free of '/' and NUL.
func CheckName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return &fs.PathError{Op: "name", Path: name, Err: ErrInvalid}
	}
	return nil
}
