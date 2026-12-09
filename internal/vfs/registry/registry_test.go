package registry

import (
	"context"
	"errors"
	"slices"
	"testing"

	"samuelks.com/switchyard/internal/vfs"
)

func TestRegistry(t *testing.T) {
	r := New()
	var gotCfg SiteConfig
	r.Register("test", func(_ context.Context, cfg SiteConfig, _ Prompter) (vfs.FS, error) {
		gotCfg = cfg
		return nil, nil
	})
	r.Register("other", func(context.Context, SiteConfig, Prompter) (vfs.FS, error) { return nil, nil })

	if got := r.Schemes(); !slices.Equal(got, []string{"other", "test"}) {
		t.Errorf("Schemes = %v", got)
	}
	cfg := SiteConfig{Scheme: "test", Host: "h"}
	if _, err := r.Open(context.Background(), cfg, NoPrompter{}); err != nil {
		t.Fatal(err)
	}
	if gotCfg.Host != "h" {
		t.Errorf("factory got %+v", gotCfg)
	}
	if _, err := r.Open(context.Background(), SiteConfig{Scheme: "nope"}, nil); !errors.Is(err, vfs.ErrNotSupported) {
		t.Errorf("unknown scheme: %v", err)
	}

	defer func() {
		if recover() == nil {
			t.Error("double registration did not panic")
		}
	}()
	r.Register("test", nil)
}

func TestNoPrompter(t *testing.T) {
	if _, err := (NoPrompter{}).Prompt(context.Background(), Prompt{}); !errors.Is(err, ErrNoAnswer) {
		t.Errorf("got %v", err)
	}
}
