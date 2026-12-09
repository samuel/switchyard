package vfs

// Info describes a backend instance.
type Info struct {
	Scheme string // "file", "sftp", "mem", ...
	Name   string // display name, such as "deploy@example.com"
	Home   string // initial directory: the site's path or the user's home
	Caps   Caps
}

// Caps describes backend behavior that is not expressed by a method, so the planner can
// decide without trial and error.
type Caps struct {
	// MaxConns is the most FS instances the engine should open per site; 0 means no
	// backend limit. Backends that serialize everything on one transport use 1.
	MaxConns int
	// ListCache is how aggressively the engine caches listings for this backend.
	ListCache ListCachePolicy
	// CaseInsensitive means names differing only in case refer to the same entry.
	CaseInsensitive bool
	// NormalizationInsensitive means names differing only in Unicode normalization (NFC
	// versus NFD) refer to the same entry.
	NormalizationInsensitive bool
	// PreservesModTime means CreateOptions.ModTime is stored.
	PreservesModTime bool
	// AtomicRename means Rename with Overwrite replaces the destination in one step.
	AtomicRename bool
	// OpenOffset means Open honors OpenOptions.Offset (needed to resume downloads).
	OpenOffset bool
	// CreateOffset means Create honors CreateOptions.Offset (needed to resume uploads).
	CreateOffset bool
	// MaxPathLen and MaxNameLen are limits in bytes; 0 means unknown or unlimited.
	MaxPathLen int
	MaxNameLen int
}

// ListCachePolicy selects the engine's listing cache behavior for a backend.
type ListCachePolicy int

// Listing cache policies. The zero value is ListCacheDefault.
const (
	ListCacheDefault    ListCachePolicy = iota // cache and revalidate (SFTP, SMB)
	ListCacheNone                              // never cache; listing is cheap (local disk)
	ListCacheAggressive                        // cache longer; listing is slow or rate-limited
)

func (p ListCachePolicy) String() string {
	switch p {
	case ListCacheNone:
		return "none"
	case ListCacheAggressive:
		return "aggressive"
	default:
		return "default"
	}
}
