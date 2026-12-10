package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"samuelks.com/switchyard/internal/vfs"
)

// Bookmark is a named location.
type Bookmark struct {
	Name     string       `json:"name"`
	Location vfs.Location `json:"location"`
}

const (
	marksFile  = "bookmarks.json"
	maxRecent  = 50
	marksPerms = 0o600
)

// marks holds bookmarks and recent locations, saved as one JSON file in the state
// directory.
type marks struct {
	path string // "" keeps them in memory

	mu        sync.Mutex
	Bookmarks []Bookmark     `json:"bookmarks"`
	Recent    []vfs.Location `json:"recent"`
}

func loadMarks(dir string) (*marks, error) {
	m := &marks{}
	if dir == "" {
		return m, nil
	}
	m.path = filepath.Join(dir, marksFile)
	data, err := os.ReadFile(m.path)
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, m); err != nil {
		return m, fmt.Errorf("%s: %w", m.path, err)
	}
	return m, nil
}

// saveLocked writes the file atomically.
func (m *marks) saveLocked() error {
	if m.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.path), 0o700); err != nil {
		return err
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), marksPerms); err != nil {
		return err
	}
	return os.Rename(tmp, m.path)
}

// visit moves loc to the front of the recent locations.
func (m *marks) visit(loc vfs.Location) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.Recent) > 0 && m.Recent[0] == loc {
		return nil
	}
	m.Recent = slices.DeleteFunc(m.Recent, func(l vfs.Location) bool { return l == loc })
	m.Recent = slices.Insert(m.Recent, 0, loc)
	if len(m.Recent) > maxRecent {
		m.Recent = m.Recent[:maxRecent]
	}
	return m.saveLocked()
}

// Bookmarks returns the bookmarks sorted by name.
func (s *Session) Bookmarks() []Bookmark {
	s.marks.mu.Lock()
	defer s.marks.mu.Unlock()
	out := slices.Clone(s.marks.Bookmarks)
	slices.SortFunc(out, func(a, b Bookmark) int { return strings.Compare(fold(a.Name), fold(b.Name)) })
	return out
}

// AddBookmark names loc, replacing a bookmark of the same name.
func (s *Session) AddBookmark(name string, loc vfs.Location) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("bookmark name: %w", vfs.ErrInvalid)
	}
	m := s.marks
	m.mu.Lock()
	defer m.mu.Unlock()
	prev := slices.Clone(m.Bookmarks)
	m.Bookmarks = slices.DeleteFunc(m.Bookmarks, func(b Bookmark) bool { return b.Name == name })
	m.Bookmarks = append(m.Bookmarks, Bookmark{Name: name, Location: loc})
	if err := m.saveLocked(); err != nil {
		m.Bookmarks = prev
		return fmt.Errorf("saving bookmarks: %w", err)
	}
	return nil
}

// RemoveBookmark deletes the bookmark named name.
func (s *Session) RemoveBookmark(name string) error {
	m := s.marks
	m.mu.Lock()
	defer m.mu.Unlock()
	prev := slices.Clone(m.Bookmarks)
	m.Bookmarks = slices.DeleteFunc(m.Bookmarks, func(b Bookmark) bool { return b.Name == name })
	if len(m.Bookmarks) == len(prev) {
		return fmt.Errorf("bookmark %q: %w", name, vfs.ErrNotExist)
	}
	if err := m.saveLocked(); err != nil {
		m.Bookmarks = prev
		return fmt.Errorf("saving bookmarks: %w", err)
	}
	return nil
}

// Recent returns recently visited locations, most recent first.
func (s *Session) Recent() []vfs.Location {
	s.marks.mu.Lock()
	defer s.marks.mu.Unlock()
	return slices.Clone(s.marks.Recent)
}
