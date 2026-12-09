package secret

import (
	"errors"
	"fmt"
	"strings"
)

// Stores that a Ref can name.
const (
	StoreKeychain = "keychain"
	StoreEnv      = "env"
)

// Ref names a secret without holding it, such as "keychain:site:media/sse_c_key". Job
// records persist Refs and resolve them when a task runs.
type Ref struct {
	Store string // StoreKeychain or StoreEnv
	Key   string // keychain account or environment variable name
}

// ParseRef parses "<store>:<key>".
func ParseRef(s string) (Ref, error) {
	store, key, ok := strings.Cut(s, ":")
	if !ok || key == "" {
		return Ref{}, fmt.Errorf("invalid secret reference %q: want <store>:<key>", s)
	}
	switch store {
	case StoreKeychain, StoreEnv:
	default:
		return Ref{}, fmt.Errorf("invalid secret reference %q: unknown store %q", s, store)
	}
	return Ref{Store: store, Key: key}, nil
}

// String returns the "<store>:<key>" form.
func (r Ref) String() string {
	return r.Store + ":" + r.Key
}

// IsZero reports whether r is the zero Ref.
func (r Ref) IsZero() bool {
	return r == Ref{}
}

// ErrNotFound is returned when a referenced secret does not exist.
var ErrNotFound = errors.New("secret not found")
