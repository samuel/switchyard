package vfs

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"samuelks.com/switchyard/internal/secret"
)

// ParamKind is the type of a ParamSpec value. Every value is carried as a string and
// parsed by kind.
type ParamKind int

// Parameter kinds.
const (
	ParamString   ParamKind = iota // any string
	ParamBool                      // strconv.ParseBool
	ParamInt                       // strconv.ParseInt, base 10
	ParamEnum                      // one of ParamSpec.Choices
	ParamSecret                    // any string, carried as a secret.Value
	ParamDuration                  // time.ParseDuration
)

func (k ParamKind) String() string {
	switch k {
	case ParamString:
		return "string"
	case ParamBool:
		return "bool"
	case ParamInt:
		return "int"
	case ParamEnum:
		return "enum"
	case ParamSecret:
		return "secret"
	case ParamDuration:
		return "duration"
	default:
		return "ParamKind(" + strconv.Itoa(int(k)) + ")"
	}
}

// ParamSpec describes a backend option or action parameter. Frontends render one generic
// form from it.
type ParamSpec struct {
	Key      string // "sse", "storage_class", "acl"
	Label    string
	Kind     ParamKind
	Choices  []string // for ParamEnum
	Default  string   // used when no value is given; never set for ParamSecret
	Required bool
	Help     string
}

// Check reports whether the spec itself is well formed.
func (s ParamSpec) Check() error {
	if s.Key == "" {
		return errors.New("param spec has an empty key")
	}
	if s.Kind < ParamString || s.Kind > ParamDuration {
		return fmt.Errorf("param %s: unknown kind %d", s.Key, s.Kind)
	}
	if s.Kind == ParamEnum && len(s.Choices) == 0 {
		return fmt.Errorf("param %s: enum without choices", s.Key)
	}
	if s.Kind == ParamSecret && s.Default != "" {
		return fmt.Errorf("param %s: secret with a default", s.Key)
	}
	if s.Default != "" {
		if err := s.Validate(s.Default); err != nil {
			return fmt.Errorf("param %s: invalid default: %w", s.Key, err)
		}
	}
	return nil
}

// Validate checks value against the spec's kind. Errors name the key, never the value of a
// secret.
func (s ParamSpec) Validate(value string) error {
	var err error
	switch s.Kind {
	case ParamBool:
		_, err = strconv.ParseBool(value)
	case ParamInt:
		_, err = strconv.ParseInt(value, 10, 64)
	case ParamDuration:
		_, err = time.ParseDuration(value)
	case ParamEnum:
		if !slices.Contains(s.Choices, value) {
			return fmt.Errorf("param %s: %q is not one of %q", s.Key, value, s.Choices)
		}
	case ParamString, ParamSecret:
	default:
		return fmt.Errorf("param %s: unknown kind %d", s.Key, s.Kind)
	}
	if err != nil {
		return fmt.Errorf("param %s: %q is not a valid %s", s.Key, value, s.Kind)
	}
	return nil
}

// ResolveParams validates values and secrets against specs and returns the values with
// defaults filled in. Secret params must be in secrets and others in values; unknown keys
// and missing required params are errors.
func ResolveParams(specs []ParamSpec, values map[string]string, secrets map[string]secret.Value) (map[string]string, error) {
	byKey := make(map[string]ParamSpec, len(specs))
	for _, s := range specs {
		byKey[s.Key] = s
	}
	for k := range values {
		s, ok := byKey[k]
		if !ok {
			return nil, fmt.Errorf("unknown param %s", k)
		}
		if s.Kind == ParamSecret {
			return nil, fmt.Errorf("param %s is secret and must not be passed as a plain value", k)
		}
	}
	for k := range secrets {
		s, ok := byKey[k]
		if !ok {
			return nil, fmt.Errorf("unknown param %s", k)
		}
		if s.Kind != ParamSecret {
			return nil, fmt.Errorf("param %s is not secret", k)
		}
	}
	out := make(map[string]string, len(specs))
	for _, s := range specs {
		if s.Kind == ParamSecret {
			if s.Required && secrets[s.Key].IsZero() {
				return nil, fmt.Errorf("missing required param %s", s.Key)
			}
			continue
		}
		v, ok := values[s.Key]
		if !ok {
			v = s.Default
		}
		if v == "" && !ok {
			if s.Required {
				return nil, fmt.Errorf("missing required param %s", s.Key)
			}
			continue
		}
		if err := s.Validate(v); err != nil {
			return nil, err
		}
		out[s.Key] = v
	}
	return out, nil
}
