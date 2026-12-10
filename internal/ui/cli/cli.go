// Package cli implements the switchyard command line: subcommands, global flags, and output
// formatting.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"samuelks.com/switchyard/internal/backend/local"
	"samuelks.com/switchyard/internal/config"
	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/logging"
	"samuelks.com/switchyard/internal/paths"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/transfer/jobdb"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// Exit codes.
const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
	exitPartial = 3
)

// usageError marks an error caused by invalid arguments or flags.
type usageError struct{ err error }

func (e usageError) Error() string { return e.err.Error() }
func (e usageError) Unwrap() error { return e.err }

func usagef(format string, args ...any) error {
	return usageError{fmt.Errorf(format, args...)}
}

// partialError marks a job in which some items failed and others succeeded.
type partialError struct{ err error }

func (e partialError) Error() string { return e.err.Error() }
func (e partialError) Unwrap() error { return e.err }

// env is everything the command line takes from its process, so tests can supply it.
type env struct {
	stdin     io.Reader
	stdout    io.Writer
	stderr    io.Writer
	stdinTTY  bool
	stderrTTY bool
	// readSecret reads a line from the terminal without echoing it.
	readSecret func() (string, error)
	getenv     func(string) string
	cwd        string
	configDir  func() (string, error)
	stateDir   func() (string, error) // holds the job database
	secrets    secret.Store
	registry   func() *registry.Registry
	tz         *time.Location
	transfer   transfer.Options // base options; config fills in the rest
}

// Main runs the command line with the process arguments and exits. An interrupt cancels
// the running command.
func Main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := runEnv(ctx, filepath.Base(os.Args[0]), os.Args[1:], processEnv(os.Stdout, os.Stderr))
	stop()
	os.Exit(code)
}

// Run runs the command line as program name with args (excluding the program name) and
// returns the exit code.
func Run(name string, args []string, stdout, stderr io.Writer) int {
	return runEnv(context.Background(), name, args, processEnv(stdout, stderr))
}

func processEnv(stdout, stderr io.Writer) *env {
	cwd, _ := os.Getwd() // relative local paths report the missing directory
	isTTY := func(w any) bool {
		f, ok := w.(*os.File)
		return ok && term.IsTerminal(int(f.Fd())) //nolint:gosec // file descriptors fit in an int
	}
	return &env{
		stdin:     os.Stdin,
		stdout:    stdout,
		stderr:    stderr,
		stdinTTY:  isTTY(os.Stdin),
		stderrTTY: isTTY(stderr),
		readSecret: func() (string, error) {
			b, err := term.ReadPassword(int(os.Stdin.Fd())) //nolint:gosec // file descriptors fit in an int
			return string(b), err
		},
		getenv: os.Getenv,
		cwd:    cwd,
		configDir: func() (string, error) {
			d, err := paths.Resolve()
			return d.Config, err
		},
		stateDir: func() (string, error) {
			d, err := paths.Resolve()
			return d.State, err
		},
		secrets: secret.System{Getenv: os.Getenv},
		registry: func() *registry.Registry {
			r := registry.New()
			r.Register("file", local.Factory)
			return r
		},
		tz: time.Local,
	}
}

func runEnv(ctx context.Context, name string, args []string, e *env) int {
	a := &app{env: e, name: name}
	defer a.close()
	cmd := a.rootCmd()
	if args == nil {
		args = []string{} // cobra reads os.Args when given nil
	}
	cmd.SetArgs(args)
	cmd.SetIn(e.stdin)
	cmd.SetOut(e.stdout)
	cmd.SetErr(e.stderr)
	err := cmd.ExecuteContext(ctx)
	if err == nil {
		return exitOK
	}
	a.status.clear()
	fmt.Fprintf(e.stderr, "%s: %v\n", name, err)
	switch {
	case errors.As(err, new(usageError)):
		fmt.Fprintf(e.stderr, "Run '%s --help' for usage.\n", name)
		return exitUsage
	case errors.As(err, new(partialError)):
		return exitPartial
	}
	return exitFailure
}

type globalOptions struct {
	logLevel    string
	json        bool
	interactive bool
	config      string
}

// app holds one invocation's state.
type app struct {
	*env
	name      string
	opts      globalOptions
	level     slog.Level
	cfg       *config.Config
	eng       *engine.Engine
	jobs      *jobdb.DB
	status    statusLine
	lines     chan lineResult // stdin lines, once a prompt has read any
	linesOnce sync.Once
}

func (a *app) rootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:           a.name,
		Short:         "Multi-backend file manager",
		Long:          a.name + " is a multi-backend file manager.",
		Version:       version(),
		SilenceErrors: true,
		SilenceUsage:  true,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usagef("unknown command %q", args[0])
			}
			return nil
		},
		PersistentPreRunE: func(*cobra.Command, []string) error {
			level, err := logging.ParseLevel(a.opts.logLevel)
			if err != nil {
				return usageError{err}
			}
			a.level = level
			slog.SetDefault(logging.New(a.stderr, level))
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			// The TUI is not built yet.
			return cmd.Help()
		},
	}
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageError{err} })
	f := cmd.PersistentFlags()
	f.StringVar(&a.opts.logLevel, "log-level", "warn", "log level: debug, info, warn, or error")
	f.BoolVar(&a.opts.json, "json", false, "write machine-readable JSON to stdout")
	f.BoolVar(&a.opts.interactive, "interactive", false, "ask questions on the terminal when stdin is one")
	f.StringVar(&a.opts.config, "config", "", "config file (default "+filepath.Join("<config dir>", config.FileName)+")")
	a.status.w = a.stderr
	a.status.enabled = a.stderrTTY

	cmd.AddGroup(&cobra.Group{ID: "files", Title: "File commands:"}, &cobra.Group{ID: "config", Title: "Configuration:"})
	for _, c := range []*cobra.Command{
		a.lsCmd(), a.statCmd(), a.catCmd(), a.mkdirCmd(),
		a.cpCmd("cp"), a.mvCmd(), a.cpCmd("put"), a.cpCmd("get"), a.rmCmd(), a.syncCmd(),
		a.actionsCmd(), a.actionCmd(), a.queueCmd(),
	} {
		c.GroupID = "files"
		cmd.AddCommand(c)
	}
	sites := a.sitesCmd()
	sites.GroupID = "config"
	cmd.AddCommand(sites)
	return cmd
}

// interactive reports whether questions may be asked: --interactive with a terminal on
// stdin.
func (a *app) interactive() bool {
	return a.opts.interactive && a.stdinTTY
}

func (a *app) configPath() (string, error) {
	if a.opts.config != "" {
		return a.opts.config, nil
	}
	dir, err := a.configDir()
	if err != nil {
		return "", fmt.Errorf("config directory: %w", err)
	}
	return filepath.Join(dir, config.FileName), nil
}

func (a *app) config() (*config.Config, error) {
	if a.cfg != nil {
		return a.cfg, nil
	}
	path, err := a.configPath()
	if err != nil {
		return nil, err
	}
	if a.cfg, err = config.Load(path); err != nil {
		return nil, err
	}
	return a.cfg, nil
}

// engine starts the in-process engine on first use.
func (a *app) engine() (*engine.Engine, error) {
	if a.eng != nil {
		return a.eng, nil
	}
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	topts := a.transfer
	topts.Workers = cfg.Transfer.Concurrency
	topts.PerSite = cfg.Transfer.PerSiteConcurrency
	topts.PartialSuffix = cfg.Transfer.PartialSuffix
	if a.interactive() {
		topts.Prompter = termPrompter{a}
	}
	// The command reports task failures itself; the engine's own reports would repeat
	// them unless the user asked for detail.
	topts.Logger = logging.New(a.stderr, max(a.level, slog.LevelError))
	if a.level < slog.LevelWarn {
		topts.Logger = slog.Default()
	}
	topts.Store = a.openJobs()
	a.eng = engine.New(engine.Options{
		Registry:     a.registry(),
		Resolve:      engine.Sites(cfg.SiteConfigs()),
		ConnsPerSite: cfg.Transfer.PerSiteConcurrency,
		Transfer:     topts,
	})
	return a.eng, nil
}

func (a *app) close() {
	if a.eng != nil {
		if err := a.eng.Close(); err != nil {
			slog.Warn("closing engine", "err", err)
		}
	}
	if a.jobs != nil {
		if err := a.jobs.Close(); err != nil {
			slog.Warn("closing job database", "err", err)
		}
	}
}

// openJobs opens the job database. Without one, jobs run but can't resume.
func (a *app) openJobs() transfer.Store {
	dir, err := a.stateDir()
	if err == nil {
		err = os.MkdirAll(dir, 0o700)
	}
	if err == nil {
		a.jobs, err = jobdb.Open(filepath.Join(dir, "jobs.db"), jobdb.Options{})
	}
	if err != nil {
		fmt.Fprintf(a.stderr, "%s: warning: jobs won't be resumable: %v\n", a.name, err)
		return nil
	}
	return a.jobs
}

// location parses user input into a Location.
func (a *app) location(s string) (vfs.Location, error) {
	cfg, err := a.config()
	if err != nil {
		return vfs.Location{}, err
	}
	l, err := vfs.ParseLocation(s, vfs.ParseOptions{Site: cfg.SiteBase, Cwd: a.cwd})
	if err != nil {
		return vfs.Location{}, usageError{err}
	}
	return l, nil
}

// fs returns the backend for l's site.
func (a *app) fs(ctx context.Context, l vfs.Location) (vfs.FS, error) {
	e, err := a.engine()
	if err != nil {
		return nil, err
	}
	return e.FS(ctx, l.Site)
}

// version reports the module version stamped by the go command, or "(devel)".
func version() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(devel)"
}
