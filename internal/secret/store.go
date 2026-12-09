package secret

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/zalando/go-keyring"
)

// Service is the keychain service name secrets are stored under.
const Service = "switchyard"

// EnvPrefix starts the environment variables that supply secrets; see EnvName.
const EnvPrefix = "SWITCHYARD_SECRET_"

// Store looks up, saves, and deletes secrets by reference.
type Store interface {
	// Get returns the secret, or an error wrapping ErrNotFound.
	Get(ref Ref) (Value, error)
	// Set saves the secret. Only keychain references can be set.
	Set(ref Ref, v Value) error
	// Delete removes the secret, or returns an error wrapping ErrNotFound.
	Delete(ref Ref) error
}

// SiteRef names the password or passphrase of a configured site.
func SiteRef(site string) Ref {
	return Ref{Store: StoreKeychain, Key: "site:" + site}
}

// EnvName returns the environment variable that overrides keychain key: "site:web" is
// SWITCHYARD_SECRET_WEB and "site:media/sse_c_key" is SWITCHYARD_SECRET_MEDIA_SSE_C_KEY.
func EnvName(key string) string {
	key = strings.TrimPrefix(key, "site:")
	return EnvPrefix + strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		}
		return '_'
	}, key)
}

// System is the OS keychain (macOS Keychain, Secret Service on Linux). For keychain
// references the environment variable named by EnvName wins, so headless systems and CI
// can supply secrets without a keychain.
type System struct {
	Getenv func(string) string
}

var _ Store = System{}

// Get implements Store.
func (s System) Get(ref Ref) (Value, error) {
	switch ref.Store {
	case StoreEnv:
		if v := s.Getenv(ref.Key); v != "" {
			return New(v), nil
		}
		return Value{}, fmt.Errorf("%s: environment variable %s is not set: %w", ref, ref.Key, ErrNotFound)
	case StoreKeychain:
		if v := s.Getenv(EnvName(ref.Key)); v != "" {
			return New(v), nil
		}
		v, err := keyring.Get(Service, ref.Key)
		if errors.Is(err, keyring.ErrNotFound) {
			return Value{}, fmt.Errorf("%s: %w", ref, ErrNotFound)
		}
		if err != nil {
			return Value{}, fmt.Errorf("%s: keychain: %w", ref, err)
		}
		return New(v), nil
	}
	return Value{}, fmt.Errorf("%s: unknown store", ref)
}

// Set implements Store.
func (s System) Set(ref Ref, v Value) error {
	if ref.Store != StoreKeychain {
		return fmt.Errorf("%s: only keychain secrets can be saved", ref)
	}
	if err := keyring.Set(Service, ref.Key, v.Reveal()); err != nil {
		return fmt.Errorf("%s: keychain: %w", ref, err)
	}
	return nil
}

// Delete implements Store.
func (s System) Delete(ref Ref) error {
	if ref.Store != StoreKeychain {
		return fmt.Errorf("%s: only keychain secrets can be deleted", ref)
	}
	err := keyring.Delete(Service, ref.Key)
	if errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("%s: keychain: %w", ref, err)
	}
	return nil
}

// Memory is a Store held in memory, for tests.
type Memory struct {
	mu sync.Mutex
	m  map[Ref]Value
}

var _ Store = (*Memory)(nil)

// Get implements Store.
func (m *Memory) Get(ref Ref) (Value, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.m[ref]
	if !ok {
		return Value{}, fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	return v, nil
}

// Set implements Store.
func (m *Memory) Set(ref Ref, v Value) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.m == nil {
		m.m = make(map[Ref]Value)
	}
	m.m[ref] = v
	return nil
}

// Delete implements Store.
func (m *Memory) Delete(ref Ref) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.m[ref]; !ok {
		return fmt.Errorf("%s: %w", ref, ErrNotFound)
	}
	delete(m.m, ref)
	return nil
}
