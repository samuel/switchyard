package vfs

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"samuelks.com/switchyard/internal/secret"
)

func TestParamValidate(t *testing.T) {
	tests := []struct {
		spec ParamSpec
		ok   []string
		bad  []string
	}{
		{ParamSpec{Key: "s", Kind: ParamString}, []string{"", "x"}, nil},
		{ParamSpec{Key: "b", Kind: ParamBool}, []string{"true", "0", "F"}, []string{"", "yes"}},
		{ParamSpec{Key: "i", Kind: ParamInt}, []string{"0", "-12"}, []string{"1.5", "x", ""}},
		{ParamSpec{Key: "d", Kind: ParamDuration}, []string{"5m", "1h30m"}, []string{"5", ""}},
		{ParamSpec{Key: "e", Kind: ParamEnum, Choices: []string{"a", "b"}}, []string{"a"}, []string{"c", ""}},
		{ParamSpec{Key: "k", Kind: ParamSecret}, []string{"anything"}, nil},
	}
	for _, tt := range tests {
		for _, v := range tt.ok {
			if err := tt.spec.Validate(v); err != nil {
				t.Errorf("%s: Validate(%q): %v", tt.spec.Kind, v, err)
			}
		}
		for _, v := range tt.bad {
			err := tt.spec.Validate(v)
			if err == nil {
				t.Errorf("%s: Validate(%q): expected an error", tt.spec.Kind, v)
			} else if !strings.Contains(err.Error(), tt.spec.Key) {
				t.Errorf("%s: error %q does not name the key", tt.spec.Kind, err)
			}
		}
	}
}

func TestParamCheck(t *testing.T) {
	bad := []ParamSpec{
		{},
		{Key: "x", Kind: ParamKind(99)},
		{Key: "x", Kind: ParamEnum},
		{Key: "x", Kind: ParamSecret, Default: "s"},
		{Key: "x", Kind: ParamInt, Default: "one"},
	}
	for _, s := range bad {
		if err := s.Check(); err == nil {
			t.Errorf("Check(%+v): expected an error", s)
		}
	}
	if err := (ParamSpec{Key: "x", Kind: ParamEnum, Choices: []string{"a"}, Default: "a"}).Check(); err != nil {
		t.Error(err)
	}
}

func TestResolveParams(t *testing.T) {
	specs := []ParamSpec{
		{Key: "size", Kind: ParamInt, Default: "10"},
		{Key: "name", Kind: ParamString, Required: true},
		{Key: "note", Kind: ParamString},
		{Key: "key", Kind: ParamSecret, Required: true},
	}
	secrets := map[string]secret.Value{"key": secret.New("hunter2")}

	got, err := ResolveParams(specs, map[string]string{"name": "x"}, secrets)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"size": "10", "name": "x"}; !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	errCases := []struct {
		values  map[string]string
		secrets map[string]secret.Value
	}{
		{map[string]string{}, secrets},                                                     // missing name
		{map[string]string{"name": "x"}, nil},                                              // missing secret
		{map[string]string{"name": "x", "bogus": "1"}, secrets},                            // unknown key
		{map[string]string{"name": "x", "size": "big"}, secrets},                           // invalid int
		{map[string]string{"name": "x", "key": "hunter2"}, secrets},                        // secret as plain value
		{map[string]string{"name": "x"}, map[string]secret.Value{"name": secret.New("s")}}, // plain as secret
	}
	for i, c := range errCases {
		_, err := ResolveParams(specs, c.values, c.secrets)
		if err == nil {
			t.Errorf("case %d: expected an error", i)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("case %d: error leaks the secret: %v", i, err)
		}
	}
}

func TestMark(t *testing.T) {
	native := errors.New("ECONNRESET")
	err := Mark(PathError("read", "/x", native), ErrConnection)
	if !errors.Is(err, ErrConnection) || !errors.Is(err, native) || !IsRetryable(err) {
		t.Errorf("Mark lost a match: %v", err)
	}
	if err.Error() != "read /x: ECONNRESET" {
		t.Errorf("message = %q", err.Error())
	}
	if Mark(nil, ErrConnection) != nil {
		t.Error("Mark(nil) != nil")
	}
	already := fmt.Errorf("x: %w", ErrConnection)
	if Mark(already, ErrConnection) != already { //nolint:errorlint // checking identity, not matching
		t.Error("Mark re-wrapped an error that already matched")
	}
}

func TestValidMetaKey(t *testing.T) {
	ok := []string{MetaETag, MetaLinkCount, "hash.md5", "hash.sha256", "s3.owner"}
	bad := []string{"", "owner", "hash.", "hash.xxh3", "putio.id", "s3.", "S3.owner"}
	for _, k := range ok {
		if !ValidMetaKey("s3", k) {
			t.Errorf("ValidMetaKey(s3, %q) = false", k)
		}
	}
	for _, k := range bad {
		if ValidMetaKey("s3", k) {
			t.Errorf("ValidMetaKey(s3, %q) = true", k)
		}
	}
}
