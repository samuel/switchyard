package secret

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

const plain = "hunter2"

func TestValueRedaction(t *testing.T) {
	v := New(plain)
	if v.Reveal() != plain {
		t.Fatalf("Reveal = %q", v.Reveal())
	}

	outputs := map[string]string{
		"String": v.String(),
		"%v":     fmt.Sprintf("%v", v),
		"%+v":    fmt.Sprintf("%+v", v),
		"%#v":    fmt.Sprintf("%#v", v),
		"%s":     fmt.Sprintf("%s", v),
		"%q":     fmt.Sprintf("%q", v),
		"%x":     fmt.Sprintf("%x", v),
		"struct": fmt.Sprintf("%+v", struct{ Key Value }{v}),
		"error":  fmt.Errorf("bad key %v", v).Error(),
	}
	b, err := json.Marshal(map[string]Value{"k": v})
	if err != nil {
		t.Fatal(err)
	}
	outputs["json"] = string(b)

	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("msg", "key", v)
	outputs["slog"] = buf.String()
	buf.Reset()
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("msg", "key", v)
	outputs["slog json"] = buf.String()

	for name, out := range outputs {
		if strings.Contains(out, plain) {
			t.Errorf("%s leaks the secret: %q", name, out)
		}
		if !strings.Contains(out, redacted) {
			t.Errorf("%s missing redaction marker: %q", name, out)
		}
	}
}

func TestValueUnmarshal(t *testing.T) {
	var v Value
	if err := v.UnmarshalText(nil); err != nil || !v.IsZero() {
		t.Errorf("empty: %v", err)
	}
	if err := v.UnmarshalText([]byte("[REDACTED]")); err == nil {
		t.Error("decoded a non-empty value")
	}
}

func TestValueEmpty(t *testing.T) {
	var v Value
	if !v.IsZero() || v.String() != "" || fmt.Sprint(v) != "" {
		t.Errorf("empty value printed as %q", fmt.Sprint(v))
	}
}

func TestParseRef(t *testing.T) {
	r, err := ParseRef("keychain:site:media/sse_c_key")
	if err != nil {
		t.Fatal(err)
	}
	if r.Store != StoreKeychain || r.Key != "site:media/sse_c_key" {
		t.Errorf("got %+v", r)
	}
	if r.String() != "keychain:site:media/sse_c_key" {
		t.Errorf("String = %q", r.String())
	}
	for _, bad := range []string{"", "keychain", "keychain:", "vault:x"} {
		if _, err := ParseRef(bad); err == nil {
			t.Errorf("ParseRef(%q): expected an error", bad)
		}
	}
}
