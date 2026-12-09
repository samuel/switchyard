package secret

import (
	"errors"
	"testing"

	"github.com/zalando/go-keyring"
)

func TestEnvName(t *testing.T) {
	for key, want := range map[string]string{
		"site:web":             "SWITCHYARD_SECRET_WEB",
		"site:media/sse_c_key": "SWITCHYARD_SECRET_MEDIA_SSE_C_KEY",
		"token-1":              "SWITCHYARD_SECRET_TOKEN_1",
	} {
		if got := EnvName(key); got != want {
			t.Errorf("EnvName(%q) = %q, want %q", key, got, want)
		}
	}
}

func TestSystem(t *testing.T) {
	keyring.MockInit()
	env := map[string]string{"SWITCHYARD_SECRET_CI": "from-env", "PLAIN": "plain"}
	s := System{Getenv: func(k string) string { return env[k] }}

	ref := SiteRef("web")
	if _, err := s.Get(ref); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	if err := s.Set(ref, New("pw")); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Get(ref); err != nil || v.Reveal() != "pw" {
		t.Errorf("get = %v, %v", v, err)
	}
	if err := s.Delete(ref); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ref); !errors.Is(err, ErrNotFound) {
		t.Errorf("second delete: %v", err)
	}

	if v, err := s.Get(SiteRef("ci")); err != nil || v.Reveal() != "from-env" {
		t.Errorf("env override = %v, %v", v, err)
	}
	if v, err := s.Get(Ref{Store: StoreEnv, Key: "PLAIN"}); err != nil || v.Reveal() != "plain" {
		t.Errorf("env ref = %v, %v", v, err)
	}
	if _, err := s.Get(Ref{Store: StoreEnv, Key: "UNSET"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unset env: %v", err)
	}
	if err := s.Set(Ref{Store: StoreEnv, Key: "X"}, New("v")); err == nil {
		t.Error("set on env store succeeded")
	}
}

func TestSystemKeychainError(t *testing.T) {
	keyring.MockInitWithError(errors.New("locked"))
	s := System{Getenv: func(string) string { return "" }}
	if _, err := s.Get(SiteRef("web")); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("get: %v", err)
	}
}

func TestMemory(t *testing.T) {
	var m Memory
	ref := SiteRef("a")
	if _, err := m.Get(ref); !errors.Is(err, ErrNotFound) {
		t.Errorf("get: %v", err)
	}
	if err := m.Set(ref, New("x")); err != nil {
		t.Fatal(err)
	}
	if v, _ := m.Get(ref); v.Reveal() != "x" {
		t.Errorf("got %v", v)
	}
	if err := m.Delete(ref); err != nil {
		t.Fatal(err)
	}
}
