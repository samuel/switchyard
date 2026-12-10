package secret

import (
	"errors"
	"fmt"
	"log/slog"
)

const redacted = "[REDACTED]"

// Value holds a sensitive string. Every way of printing, logging, or marshaling it shows
// "[REDACTED]" (or "" when empty); only Reveal returns the contents.
type Value struct {
	s string
}

// New returns a Value holding s.
func New(s string) Value {
	return Value{s: s}
}

// Reveal returns the secret contents. Call it only where the value is used, never to log or
// display it.
func (v Value) Reveal() string {
	return v.s
}

// IsZero reports whether the value is empty.
func (v Value) IsZero() bool {
	return v.s == ""
}

func (v Value) display() string {
	if v.s == "" {
		return ""
	}
	return redacted
}

// String returns "[REDACTED]", or "" when empty.
func (v Value) String() string {
	return v.display()
}

// GoString implements fmt.GoStringer for %#v.
func (v Value) GoString() string {
	return fmt.Sprintf("secret.Value(%q)", v.display())
}

// Format implements fmt.Formatter so every verb prints the redacted form.
func (v Value) Format(f fmt.State, verb rune) {
	switch verb {
	case 'v':
		if f.Flag('#') {
			fmt.Fprint(f, v.GoString())
			return
		}
		fmt.Fprint(f, v.display())
	case 'q':
		fmt.Fprintf(f, "%q", v.display())
	default:
		fmt.Fprint(f, v.display())
	}
}

// LogValue implements slog.LogValuer.
func (v Value) LogValue() slog.Value {
	return slog.StringValue(v.display())
}

// UnmarshalText implements encoding.TextUnmarshaler for the empty value only, so structs
// holding a zero Value can be decoded. Secrets are never encoded, so there is nothing else
// to decode.
func (v *Value) UnmarshalText(b []byte) error {
	if len(b) != 0 {
		return errors.New("secret values can't be decoded")
	}
	*v = Value{}
	return nil
}

// MarshalText implements encoding.TextMarshaler with the redacted form, so a Value never
// leaks through JSON or TOML encoding. Code that must transmit the secret calls Reveal.
func (v Value) MarshalText() ([]byte, error) {
	return []byte(v.display()), nil
}
