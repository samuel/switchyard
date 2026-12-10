package vfs

import (
	"context"
	"crypto/md5"  //nolint:gosec // md5 is a checksum here, matching what backends store
	"crypto/sha1" //nolint:gosec // sha1 is a checksum here, matching what backends store
	"crypto/sha256"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"slices"
)

// HashAlgo names a checksum algorithm.
type HashAlgo string

// Hash algorithms. crc32 is IEEE, encoded big-endian.
const (
	HashSHA256 HashAlgo = "sha256"
	HashSHA1   HashAlgo = "sha1"
	HashMD5    HashAlgo = "md5"
	HashCRC32  HashAlgo = "crc32"
)

// HashPreference is the global preference order used when two sides must agree on an
// algorithm.
var HashPreference = []HashAlgo{HashSHA256, HashSHA1, HashMD5, HashCRC32}

// Valid reports whether a is a known algorithm.
func (a HashAlgo) Valid() bool {
	return slices.Contains(HashPreference, a)
}

// NewHash returns a hash.Hash for algo.
func NewHash(algo HashAlgo) (hash.Hash, error) {
	switch algo {
	case HashSHA256:
		return sha256.New(), nil
	case HashSHA1:
		return sha1.New(), nil //nolint:gosec // checksum, not security
	case HashMD5:
		return md5.New(), nil //nolint:gosec // checksum, not security
	case HashCRC32:
		return crc32.NewIEEE(), nil
	default:
		return nil, fmt.Errorf("hash %q: %w", algo, ErrNotSupported)
	}
}

// Hash returns the checksum of file p, using the backend's Hasher when it supports algo and
// otherwise reading the file through the client.
func Hash(ctx context.Context, fsys FS, p string, algo HashAlgo) ([]byte, error) {
	if h, ok := As[Hasher](fsys); ok && slices.Contains(h.HashAlgos(), algo) {
		return h.Hash(ctx, p, algo)
	}
	return HashRead(ctx, fsys, p, algo)
}

// HashRead returns the checksum of file p by reading it through the client.
func HashRead(ctx context.Context, fsys FS, p string, algo HashAlgo) ([]byte, error) {
	h, err := NewHash(algo)
	if err != nil {
		return nil, err
	}
	r, err := fsys.Open(ctx, p, OpenOptions{})
	if err != nil {
		return nil, err
	}
	_, err = io.Copy(h, r)
	if cerr := r.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	return h.Sum(nil), nil
}
