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
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"samuelks.com/switchyard/internal/backend/local"
	"samuelks.com/switchyard/internal/backend/sftp"
	"samuelks.com/switchyard/internal/config"
	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/logging"
	"samuelks.com/switchyard/internal/paths"
	"samuelks.com/switchyard/internal/rpc/client"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/transfer"
	"samuelks.com/switchyard/internal/transfer/jobdb"
	"samuelks.com/switchyard/internal/ui/tui"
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

// exitError ends a command with an exit code and no message; the command already
// explained the outcome.
type exitError int

func (e exitError) Error() string { return "exit " + strconv.Itoa(int(e)) }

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
	stdoutTTY bool
	stderrTTY bool
	// readSecret reads a line from the terminal without echoing it.
	readSecret func() (string, error)
	getenv     func(string) string
	cwd        string
	configDir  func() (string, error)
	stateDir   func() (string, error) // holds the job database
	logDir     func() (string, error) // holds the daemon's and TUI's logs
	cacheDir   func() (string, error) // holds the TUI's viewer and editor copies
	runDir     func() (string, error) // holds the daemon's socket; "" if the platform has none
	tempDir    string                 // holds the fallback socket directory; default /tmp
	// spawnDaemon starts "<program> args..." in the background, detached from this
	// process.
	spawnDaemon func(args []string) error
	protoMajor  int32 // protocol major version, if not this build's; for tests
	secrets     secret.Store
	registry    func() *registry.Registry
	tz          *time.Location
	transfer    transfer.Options // base options; config fills in the rest
	tui         func(ctx context.Context, opts tui.Options) error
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
	e := &env{
		stdin:     os.Stdin,
		stdout:    stdout,
		stderr:    stderr,
		stdinTTY:  isTTY(os.Stdin),
		stdoutTTY: isTTY(stdout),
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
		logDir: func() (string, error) {
			d, err := paths.Resolve()
			return d.Log, err
		},
		runDir: func() (string, error) {
			d, err := paths.Resolve()
			return d.Run, err
		},
		cacheDir: func() (string, error) {
			d, err := paths.Resolve()
			return d.Cache, err
		},
		spawnDaemon: spawnProcess,
		secrets:     secret.System{Getenv: os.Getenv},
		tz:          time.Local,
		tui: func(ctx context.Context, opts tui.Options) error {
			return tui.Run(ctx, opts)
		},
	}
	e.registry = func() *registry.Registry {
		r := registry.New()
		r.Register("file", local.Factory)
		r.Register("sftp", sftp.NewFactory(sftp.Options{Secrets: e.secrets, Getenv: os.Getenv}))
		return r
	}
	return e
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
	if code, ok := errors.AsType[exitError](err); ok {
		return int(code)
	}
	fmt.Fprintf(e.stderr, "%s: %v\n", name, err)
	if errors.Is(err, registry.ErrNoAnswer) && !a.interactive() {
		fmt.Fprintf(e.stderr, "Run with --interactive to answer on the terminal.\n")
	}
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
	daemon      string
	waitTimeout time.Duration
	detach      bool // for the command, where it has --detach
}

// app holds one invocation's state.
type app struct {
	*env
	name      string
	opts      globalOptions
	level     slog.Level
	cfg       *config.Config
	eng       engine.API     // local or rpc
	local     *engine.Engine // the in-process engine, if used
	rpc       *client.Client // the daemon connection, if used
	prompts   func()         // stops answering the daemon's prompts outside jobs
	spawnOK   bool           // the command may start the daemon
	tuiMode   bool           // the TUI owns the terminal: log to a file, prompt in the TUI
	jobs      *jobdb.DB
	status    statusLine
	lines     chan lineResult // stdin lines, once a prompt has read any
	linesOnce sync.Once
}

func (a *app) rootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   a.name,
		Short: "Multi-backend file manager",
		Long: a.name + " is a multi-backend file manager. Run it without a command on a terminal " +
			"for the full-screen interface.",
		Version:       version(),
		SilenceErrors: true,
		SilenceUsage:  true,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usagef("unknown command %q", args[0])
			}
			return nil
		},
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			a.spawnOK = cmd.Annotations["jobs"] == "true"
			level, err := logging.ParseLevel(a.opts.logLevel)
			if err != nil {
				return usageError{err}
			}
			a.level = level
			slog.SetDefault(logging.New(a.stderr, level))
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runTUI(cmd)
		},
	}
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageError{err} })
	f := cmd.PersistentFlags()
	f.StringVar(&a.opts.logLevel, "log-level", "warn", "log level: debug, info, warn, or error")
	f.BoolVar(&a.opts.json, "json", false, "write machine-readable JSON to stdout")
	f.BoolVar(&a.opts.interactive, "interactive", false, "ask questions on the terminal when stdin is one")
	f.StringVar(&a.opts.config, "config", "", "config file (default "+filepath.Join("<config dir>", config.FileName)+")")
	f.StringVar(&a.opts.daemon, "daemon", "", "run jobs in the daemon: auto, off, or required (default $"+daemonEnv+" or daemon.mode)")
	f.DurationVar(&a.opts.waitTimeout, "wait-timeout", 0, "how long to wait for the daemon to start (default daemon.wait_timeout)")
	a.status.w = a.stderr
	a.status.enabled = a.stderrTTY

	cmd.AddGroup(&cobra.Group{ID: "files", Title: "File commands:"}, &cobra.Group{ID: "jobs", Title: "Jobs:"},
		&cobra.Group{ID: "config", Title: "Configuration:"})
	for _, c := range []*cobra.Command{
		a.lsCmd(), a.statCmd(), a.catCmd(), a.mkdirCmd(),
		a.cpCmd("cp"), a.mvCmd(), a.cpCmd("put"), a.cpCmd("get"), a.rmCmd(), a.syncCmd(),
		a.actionsCmd(), a.actionCmd(),
	} {
		c.GroupID = "files"
		cmd.AddCommand(c)
	}
	for _, c := range []*cobra.Command{a.queueCmd(), a.daemonCmd()} {
		c.GroupID = "jobs"
		cmd.AddCommand(c)
	}
	for _, c := range []*cobra.Command{a.sitesCmd(), a.keysCmd()} {
		c.GroupID = "config"
		cmd.AddCommand(c)
	}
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

// runsJobs marks a command that runs jobs, which starts the daemon when the mode allows;
// other commands use it only if it is running.
func runsJobs(cmd *cobra.Command) {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations["jobs"] = "true"
}

// engine returns the engine on first use: the daemon if it is running or the command
// runs jobs and the mode allows starting it, or else an in-process engine. Later calls
// return the same one.
func (a *app) engine(ctx context.Context) (engine.API, error) {
	if a.eng != nil {
		return a.eng, nil
	}
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	c, err := a.connect(ctx, cfg, a.spawnOK)
	if err != nil {
		return nil, err
	}
	if c != nil {
		a.rpc, a.eng = c, c
		if a.interactive() && !a.tuiMode {
			a.answerPrompts(c)
		}
		return c, nil
	}
	topts := a.transfer
	topts.Workers = cfg.Transfer.Concurrency
	topts.PerSite = cfg.Transfer.PerSiteConcurrency
	topts.PartialSuffix = cfg.Transfer.PartialSuffix
	if a.interactive() && !a.tuiMode {
		topts.Prompter = termPrompter{a}
	}
	// The command reports task failures itself; the engine's own reports would repeat
	// them unless the user asked for detail.
	topts.Logger = logging.New(a.stderr, max(a.level, slog.LevelError))
	if a.level < slog.LevelWarn || a.tuiMode {
		topts.Logger = slog.Default()
	}
	path, err := a.configPath()
	if err != nil {
		return nil, err
	}
	topts.Store = a.openJobs()
	a.local = engine.New(engine.Options{
		Registry:     a.registry(),
		Resolve:      newConfigResolver(path, cfg).resolve,
		ConnsPerSite: cfg.Transfer.PerSiteConcurrency,
		Transfer:     topts,
		Cache:        cacheOptions(cfg),
	})
	a.eng = a.local
	return a.eng, nil
}

// cacheOptions is the listing cache's configuration; a poll interval of 0 turns polling
// off.
func cacheOptions(cfg *config.Config) engine.CacheOptions {
	off := func(d config.Duration) time.Duration {
		if d == 0 {
			return -1
		}
		return time.Duration(d)
	}
	return engine.CacheOptions{
		MaxEntries:             cfg.Cache.MaxEntries,
		PollInterval:           off(cfg.Cache.PollInterval),
		PollIntervalAggressive: max(time.Duration(cfg.Cache.PollIntervalAggressive), 0),
	}
}

func (a *app) close() {
	if a.prompts != nil {
		a.prompts()
	}
	if a.local != nil {
		if err := a.local.Close(); err != nil {
			slog.Warn("closing engine", "err", err)
		}
	}
	if a.rpc != nil {
		if err := a.rpc.Close(); err != nil {
			slog.Debug("closing daemon connection", "err", err)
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

// fs returns the backend for l's site, through the daemon if one is running.
func (a *app) fs(ctx context.Context, l vfs.Location) (vfs.FS, error) {
	e, err := a.engine(ctx)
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
