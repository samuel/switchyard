package vfs

import (
	"io/fs"
	"strings"
	"time"
)

// EntryType is the kind of a directory entry.
type EntryType int

// Entry types.
const (
	TypeFile EntryType = iota
	TypeDir
	TypeSymlink
	TypeDevice
	TypeOther
)

func (t EntryType) String() string {
	switch t {
	case TypeFile:
		return "file"
	case TypeDir:
		return "dir"
	case TypeSymlink:
		return "symlink"
	case TypeDevice:
		return "device"
	default:
		return "other"
	}
}

// Entry describes a file, directory, or other object. Stat and List never follow symlinks:
// a link is reported with Type TypeSymlink and its Target.
type Entry struct {
	Name    string // final path element; "/" for the root
	Path    string // full clean path
	Type    EntryType
	Size    int64     // bytes; -1 when unknown
	ModTime time.Time // zero when unknown
	Mode    fs.FileMode
	Target  string // symlink target as stored, possibly relative
	Owner   string
	Group   string
	// ID identifies the same object across renames and paths within one backend
	// ("dev:ino" on local disk, the file id on put.io), or "" when the backend has none.
	ID string
	// Meta holds extra attributes keyed by the Meta* constants, or "<scheme>." prefixed
	// keys for backend-specific values.
	Meta map[string]string
}

// IsDir reports whether e is a directory.
func (e Entry) IsDir() bool { return e.Type == TypeDir }

// Entry.Meta keys shared across backends.
const (
	MetaETag         = "etag"          // opaque version tag (S3 ETag, WebDAV getetag)
	MetaVersionID    = "version_id"    // object version (S3 versioned buckets)
	MetaContentType  = "content_type"  // MIME type the backend stores
	MetaStorageClass = "storage_class" // storage tier (S3)
	MetaLinkCount    = "link_count"    // hard link count, decimal
	MetaDeleted      = "deleted"       // "true" for entries in a "show deleted" view
	// MetaHashPrefix starts keys for checksums the backend already has, as lowercase hex;
	// see MetaHash.
	MetaHashPrefix = "hash."
)

// MetaHash returns the Meta key for a stored checksum, such as "hash.md5".
func MetaHash(algo HashAlgo) string {
	return MetaHashPrefix + string(algo)
}

var metaKeys = map[string]bool{
	MetaETag:         true,
	MetaVersionID:    true,
	MetaContentType:  true,
	MetaStorageClass: true,
	MetaLinkCount:    true,
	MetaDeleted:      true,
}

// ValidMetaKey reports whether key is a registered key, a "hash.<algo>" key for a known
// algorithm, or prefixed with "<scheme>." for the given backend scheme.
func ValidMetaKey(scheme, key string) bool {
	if metaKeys[key] {
		return true
	}
	if algo, ok := strings.CutPrefix(key, MetaHashPrefix); ok {
		return HashAlgo(algo).Valid()
	}
	rest, ok := strings.CutPrefix(key, scheme+".")
	return ok && scheme != "" && rest != ""
}
