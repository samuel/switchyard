package cli

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func run(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var out, errOut bytes.Buffer
	code = Run("yard", args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestHelp(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"-h"}, {}} {
		code, out, errOut := run(t, args...)
		if code != exitOK {
			t.Errorf("%v: exit %d, stderr %q", args, code, errOut)
		}
		if !strings.Contains(out, "Usage:\n  yard") || !strings.Contains(out, "--log-level") {
			t.Errorf("%v: unexpected help output:\n%s", args, out)
		}
	}
}

func TestVersion(t *testing.T) {
	code, out, _ := run(t, "--version")
	if code != exitOK {
		t.Fatalf("exit %d", code)
	}
	if !strings.HasPrefix(out, "yard version ") {
		t.Errorf("unexpected version output %q", out)
	}
}

func TestUsageErrors(t *testing.T) {
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"--bogus"}, "unknown flag: --bogus"},
		{[]string{"nosuch"}, `unknown command "nosuch"`},
		{[]string{"--log-level=loud"}, `invalid log level "loud"`},
	}
	for _, tt := range tests {
		code, _, errOut := run(t, tt.args...)
		if code != exitUsage {
			t.Errorf("%v: exit %d, want %d", tt.args, code, exitUsage)
		}
		if !strings.Contains(errOut, tt.want) || !strings.Contains(errOut, "yard --help") {
			t.Errorf("%v: unexpected stderr %q", tt.args, errOut)
		}
	}
}
