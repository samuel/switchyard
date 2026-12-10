// Package transfer plans and runs transfer jobs: the queue, workers, conflict handling,
// partial files, server-side copy, and deletes.
package transfer

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/vfs"
)

// JobKind is what a job does.
type JobKind int

// Job kinds.
const (
	KindCopy     JobKind = iota // copy Sources into Dest
	KindMove                    // move Sources into Dest
	KindDelete                  // delete Sources
	KindDownload                // fetch an action's DownloadSource into Dest
	KindSync                    // make Dest match the source directory's contents
)

var kindNames = []string{"copy", "move", "delete", "download", "sync"}

func (k JobKind) String() string { return enumName(kindNames, k) }

// ParseJobKind parses a kind name.
func ParseJobKind(s string) (JobKind, error) { return parseEnum[JobKind](kindNames, "job kind", s) }

// ConflictPolicy decides what happens when a file already exists at the destination.
// Existing directories are always merged.
type ConflictPolicy int

// Conflict policies.
const (
	ConflictFail      ConflictPolicy = iota // fail the file
	ConflictAsk                             // ask through the prompter; fail when no one can answer
	ConflictOverwrite                       // replace the destination
	ConflictSkip                            // keep the destination
	ConflictSkipSame                        // skip when size and mtime match, else overwrite
	ConflictNewer                           // overwrite when the source is newer, else skip
	ConflictRename                          // write to "name (1).ext"
	ConflictContinue                        // append to a smaller destination as if it were a prefix
)

var conflictNames = []string{"fail", "ask", "overwrite", "skip", "skip-same", "newer", "rename", "continue"}

func (c ConflictPolicy) String() string { return enumName(conflictNames, c) }

// ParseConflictPolicy parses a policy name such as "skip-same".
func ParseConflictPolicy(s string) (ConflictPolicy, error) {
	return parseEnum[ConflictPolicy](conflictNames, "conflict policy", s)
}

// SymlinkMode is how copies and moves treat symlinks.
type SymlinkMode int

// Symlink modes.
const (
	SymlinksDefault  SymlinkMode = iota // Preserve when the destination supports symlinks, else Follow
	SymlinksPreserve                    // recreate the link
	SymlinksFollow                      // copy what the link points to
	SymlinksSkip                        // leave links out
)

var symlinkNames = []string{"default", "preserve", "follow", "skip"}

func (m SymlinkMode) String() string { return enumName(symlinkNames, m) }

// ParseSymlinkMode parses a mode name.
func ParseSymlinkMode(s string) (SymlinkMode, error) {
	return parseEnum[SymlinkMode](symlinkNames, "symlink mode", s)
}

// DeleteMode is how delete jobs remove entries.
type DeleteMode int

// Delete modes.
const (
	DeleteTrash     DeleteMode = iota // move each selected item to the trash
	DeletePermanent                   // remove for good
)

var deleteModeNames = []string{"trash", "permanent"}

func (m DeleteMode) String() string { return enumName(deleteModeNames, m) }

// ParseDeleteMode parses a mode name.
func ParseDeleteMode(s string) (DeleteMode, error) {
	return parseEnum[DeleteMode](deleteModeNames, "delete mode", s)
}

// TrashFallback is what a trash delete does with an item that can't be trashed.
type TrashFallback int

// Trash fallbacks.
const (
	FallbackAsk       TrashFallback = iota // ask through the prompter; fail when no one can answer
	FallbackPermanent                      // delete it permanently
	FallbackFail                           // fail the item
)

var fallbackNames = []string{"ask", "permanent", "fail"}

func (f TrashFallback) String() string { return enumName(fallbackNames, f) }

// ParseTrashFallback parses a fallback name.
func ParseTrashFallback(s string) (TrashFallback, error) {
	return parseEnum[TrashFallback](fallbackNames, "trash fallback", s)
}

// CompareMode is how sync decides that a file is unchanged.
type CompareMode int

// Compare modes.
const (
	CompareSizeMtime CompareMode = iota // same size and modification time
	CompareHash                         // same size and checksum
	CompareSize                         // same size
)

var compareNames = []string{"size-mtime", "hash", "size"}

func (m CompareMode) String() string { return enumName(compareNames, m) }

// ParseCompareMode parses a mode name such as "size-mtime".
func ParseCompareMode(s string) (CompareMode, error) {
	return parseEnum[CompareMode](compareNames, "compare mode", s)
}

// SyncOptions configures a sync job.
type SyncOptions struct {
	Compare CompareMode
	// Mirror also deletes destination entries the source lacks, following the job's
	// DeleteMode and TrashFallback.
	Mirror bool
	// MaxDelete fails the job before deleting anything when a mirror would delete more
	// than this many entries; 0 means no limit.
	MaxDelete int
	// AllowEmptySource lets a mirror proceed when the source is missing or empty but the
	// destination is not.
	AllowEmptySource bool
	// DryRun plans without changing anything; JobState.Plan lists what would happen.
	DryRun bool
}

// Filters select which entries below the selected sources a job includes. The selected
// sources themselves are always included. Patterns are path.Match globs: one without a
// slash matches the entry's name, one with a slash its path relative to the selected
// source.
type Filters struct {
	// Include, when not empty, limits files to those matching a pattern. Directories are
	// still descended.
	Include []string
	// Exclude leaves out matching files and directories.
	Exclude []string
	// SkipHidden leaves out names starting with a dot.
	SkipHidden bool
	// MaxDepth limits how far below a selected directory the job goes: 1 is its direct
	// children. 0 means no limit.
	MaxDepth int
}

// IsZero reports whether f selects everything.
func (f Filters) IsZero() bool {
	return len(f.Include) == 0 && len(f.Exclude) == 0 && !f.SkipHidden && f.MaxDepth == 0
}

func (f Filters) validate() error {
	for _, p := range slices.Concat(f.Include, f.Exclude) {
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("filter %q: %w", p, err)
		}
	}
	if f.MaxDepth < 0 {
		return errors.New("negative max depth")
	}
	return nil
}

// Spec describes a job. It is plain data so it can cross the RPC boundary and be stored.
type Spec struct {
	Kind    JobKind
	Sources []vfs.Location // empty for KindDownload
	// Dest is the directory that receives the sources; zero for KindDelete.
	Dest vfs.Location
	// DestName renames the single source (or the download) inside Dest.
	DestName      string
	Conflict      ConflictPolicy
	Symlinks      SymlinkMode
	Filters       Filters
	DeleteMode    DeleteMode
	TrashFallback TrashFallback
	NoModTime     bool // don't copy modification times
	NoMode        bool // don't copy permission bits
	// Download is the data a KindDownload job fetches. DownloadSite is the site whose
	// backend issued it and can renew an expired URL; "" if none.
	Download     *action.DownloadSource
	DownloadSite string
	// Sync configures a KindSync job. Its single source directory's contents are made to
	// match into Dest, which is created if missing.
	Sync     *SyncOptions
	Options  map[string]string       // backend options for created files
	Secrets  map[string]secret.Value // secret backend options
	Priority int                     // higher runs first
}

// Validate checks the spec's shape. It does not touch any backend.
func (s *Spec) Validate() error {
	switch s.Kind {
	case KindCopy, KindMove:
		if len(s.Sources) == 0 {
			return errors.New("no sources")
		}
		if s.Dest.Site == "" {
			return errors.New("no destination")
		}
	case KindDelete:
		if len(s.Sources) == 0 {
			return errors.New("no sources")
		}
		if s.Dest != (vfs.Location{}) || s.DestName != "" {
			return errors.New("delete takes no destination")
		}
	case KindSync:
		if len(s.Sources) != 1 {
			return errors.New("sync takes one source")
		}
		if s.Dest.Site == "" {
			return errors.New("no destination")
		}
		if s.DestName != "" {
			return errors.New("sync takes no destination name")
		}
		if s.Sync == nil {
			return errors.New("no sync options")
		}
		if s.Sync.MaxDelete < 0 {
			return errors.New("negative max delete")
		}
	case KindDownload:
		if s.Download == nil {
			return errors.New("no download source")
		}
		if len(s.Sources) != 0 {
			return errors.New("download takes no sources")
		}
		if s.Dest.Site == "" {
			return errors.New("no destination")
		}
		if s.DestName == "" {
			if err := vfs.CheckName(s.Download.Name); err != nil {
				return fmt.Errorf("download name: %w", err)
			}
		}
	default:
		return fmt.Errorf("unknown job kind %d", s.Kind)
	}
	for _, l := range s.Sources {
		if l.Site == "" {
			return fmt.Errorf("source %q has no site", l.Path)
		}
		if err := vfs.CheckPath("source", l.Path); err != nil {
			return err
		}
	}
	if s.Dest.Site != "" {
		if err := vfs.CheckPath("destination", s.Dest.Path); err != nil {
			return err
		}
	}
	if s.DestName != "" {
		if len(s.Sources) > 1 {
			return errors.New("a destination name needs a single source")
		}
		if err := vfs.CheckName(s.DestName); err != nil {
			return fmt.Errorf("destination name: %w", err)
		}
	}
	return s.Filters.validate()
}

func enumName[T ~int](names []string, v T) string {
	if v >= 0 && int(v) < len(names) {
		return names[v]
	}
	return strconv.Itoa(int(v))
}

func parseEnum[T ~int](names []string, what, s string) (T, error) {
	if i := slices.Index(names, s); i >= 0 {
		return T(i), nil
	}
	return 0, fmt.Errorf("unknown %s %q (want one of %v)", what, s, names)
}
