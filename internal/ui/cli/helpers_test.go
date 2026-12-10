package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/backend/local"
	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

var update = flag.Bool("update", false, "rewrite golden files")

func TestMain(m *testing.M) {
	time.Local = time.UTC // messages from the engine format times in the local zone
	os.Exit(m.Run())
}

// fixedTime is the modification time test files get.
var fixedTime = time.Date(2026, 3, 14, 15, 9, 26, 0, time.UTC)

// harness runs commands against a temporary directory, a mem store at site "m" (and
// "notrash", the same store without optional capabilities), and extra backends.
type harness struct {
	t       *testing.T
	dir     string
	store   *mem.Store
	secrets *secret.Memory
	extra   map[string]registry.Factory
	tweak   func(*env)
	latency atomic.Int64 // added to mem operations, in nanoseconds

	mu     sync.Mutex
	golden strings.Builder
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	for _, d := range []string{"work", "config", "trash"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h := &harness{t: t, dir: dir, store: mem.NewStore(), secrets: &secret.Memory{}, extra: map[string]registry.Factory{}}
	h.writeConfig(`
[sites.m]
type = "mem"

[sites.notrash]
type = "notrash"
`)
	return h
}

func (h *harness) writeConfig(s string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, "config", "config.toml"), []byte(s), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// coreOnly hides a backend's optional capabilities.
type coreOnly struct{ vfs.FS }

func (h *harness) env(stdin string, tty bool) *env {
	in := bufio.NewReader(strings.NewReader(stdin))
	e := &env{
		stdin:    in,
		stdout:   io.Discard,
		stderr:   io.Discard,
		stdinTTY: tty,
		readSecret: func() (string, error) {
			return "s3cret", nil
		},
		getenv: func(k string) string {
			if k == daemonEnv {
				return modeOff // tests that use the daemon say so
			}
			return ""
		},
		cwd: filepath.Join(h.dir, "work"),
		configDir: func() (string, error) {
			return filepath.Join(h.dir, "config"), nil
		},
		stateDir: func() (string, error) {
			return filepath.Join(h.dir, "state"), nil
		},
		secrets: h.secrets,
		registry: func() *registry.Registry {
			r := registry.New()
			r.Register("file", func(context.Context, registry.SiteConfig, registry.Prompter) (vfs.FS, error) {
				return local.New(local.Options{TrashDir: filepath.Join(h.dir, "trash")}), nil
			})
			r.Register("mem", func(context.Context, registry.SiteConfig, registry.Prompter) (vfs.FS, error) {
				fsys := h.store.NewFS()
				fsys.SetFaults(mem.Faults{Inject: func(string, string, int64) error {
					time.Sleep(time.Duration(h.latency.Load()))
					return nil
				}})
				return fsys, nil
			})
			r.Register("notrash", func(context.Context, registry.SiteConfig, registry.Prompter) (vfs.FS, error) {
				return coreOnly{h.store.NewFS()}, nil
			})
			for scheme, f := range h.extra {
				r.Register(scheme, f)
			}
			return r
		},
		tz:       time.UTC,
		transfer: transfer.Options{RetryDelay: time.Millisecond, ProgressInterval: 10 * time.Millisecond},
	}
	if h.tweak != nil {
		h.tweak(e)
	}
	return e
}

type result struct {
	code           int
	stdout, stderr string
}

// exec runs one command line.
func (h *harness) exec(ctx context.Context, stdin string, tty bool, args ...string) result {
	h.t.Helper()
	prev := slog.Default()
	defer slog.SetDefault(prev)
	var out, errOut strings.Builder
	e := h.env(stdin, tty)
	e.stdout, e.stderr = &out, &errOut
	code := runEnv(ctx, "yard", args, e)
	return result{code, out.String(), errOut.String()}
}

// run runs a command and records it for the golden file.
func (h *harness) run(args ...string) result {
	h.t.Helper()
	return h.record("", false, args...)
}

// runInput runs a command with --interactive, stdin as a terminal holding input.
func (h *harness) runInput(input string, args ...string) {
	h.t.Helper()
	h.record(input, true, append([]string{"--interactive"}, args...)...)
}

var durationRE = regexp.MustCompile(`"duration_seconds": [0-9.e+-]+`)

func (h *harness) normalize(s string) string {
	s = strings.ReplaceAll(s, h.dir, "$DIR")
	return durationRE.ReplaceAllString(s, `"duration_seconds": 0`)
}

func (h *harness) record(stdin string, tty bool, args ...string) result {
	h.t.Helper()
	r := h.exec(h.t.Context(), stdin, tty, args...)
	h.mu.Lock()
	defer h.mu.Unlock()
	fmt.Fprintf(&h.golden, "$ yard %s\n", h.normalize(strings.Join(quoteArgs(args), " ")))
	if stdin != "" {
		fmt.Fprintf(&h.golden, "< %q\n", stdin)
	}
	if r.stdout != "" {
		h.golden.WriteString(h.normalize(r.stdout))
	}
	if r.stderr != "" {
		for line := range strings.Lines(h.normalize(r.stderr)) {
			h.golden.WriteString("! " + line)
		}
		if !strings.HasSuffix(r.stderr, "\n") {
			h.golden.WriteString("\n")
		}
	}
	if r.code != 0 {
		fmt.Fprintf(&h.golden, "[exit %d]\n", r.code)
	}
	h.golden.WriteString("\n")
	return r
}

// note adds a line to the golden file.
func (h *harness) note(format string, args ...any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.golden.WriteString("# " + h.normalize(fmt.Sprintf(format, args...)) + "\n\n")
}

func quoteArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\"'$\\") {
			a = fmt.Sprintf("%q", a)
		}
		out[i] = a
	}
	return out
}

// check compares the recorded output with testdata/<name>.golden.
func (h *harness) check(name string) {
	h.t.Helper()
	path := filepath.Join("testdata", name+".golden")
	got := h.golden.String()
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			h.t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		h.t.Fatalf("%s missing; run go test -update", path)
	}
	if err != nil {
		h.t.Fatal(err)
	}
	if got != string(want) {
		h.t.Errorf("%s differs (run go test -update and review the diff):\n%s", path, diffLines(string(want), got))
	}
}

// diffLines shows the first differing line.
func diffLines(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := range max(len(w), len(g)) {
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		if wl != gl {
			return fmt.Sprintf("line %d:\n want %q\n  got %q", i+1, wl, gl)
		}
	}
	return ""
}

// local returns the OS path of rel under the work directory.
func (h *harness) local(rel string) string {
	return filepath.Join(h.dir, "work", filepath.FromSlash(rel))
}

// files creates local files under work: "dir/" makes a directory, "name=content" a file.
func (h *harness) files(specs ...string) {
	h.t.Helper()
	for _, s := range specs {
		name, content, isFile := strings.Cut(s, "=")
		p := h.local(name)
		if !isFile {
			if err := os.MkdirAll(p, 0o755); err != nil {
				h.t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			h.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			h.t.Fatal(err)
		}
		if err := os.Chtimes(p, fixedTime, fixedTime); err != nil {
			h.t.Fatal(err)
		}
	}
}

// memFiles creates entries in the mem store like files, all with fixedTime.
func (h *harness) memFiles(specs ...string) {
	h.t.Helper()
	ctx := h.t.Context()
	fsys := h.store.NewFS()
	var paths []string
	for _, s := range specs {
		name, content, isFile := strings.Cut(s, "=")
		p := vfs.Clean("/" + strings.TrimSuffix(name, "/"))
		if err := mkdirAll(ctx, fsys, vfs.Dir(p)); err != nil {
			h.t.Fatal(err)
		}
		if !isFile {
			if err := mkdirAll(ctx, fsys, p); err != nil {
				h.t.Fatal(err)
			}
		} else {
			w, err := fsys.Create(ctx, p, vfs.CreateOptions{})
			if err != nil {
				h.t.Fatal(err)
			}
			if _, err := io.WriteString(w, content); err != nil {
				h.t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				h.t.Fatal(err)
			}
		}
		for q := p; q != "/"; q = vfs.Dir(q) {
			paths = append(paths, q)
		}
	}
	for _, p := range paths {
		if err := fsys.Chtimes(ctx, p, fixedTime); err != nil {
			h.t.Fatal(err)
		}
	}
}

// readLocal returns a local file's content, or "<missing>".
func (h *harness) readLocal(rel string) string {
	b, err := os.ReadFile(h.local(rel))
	if err != nil {
		return "<missing>"
	}
	return string(b)
}
