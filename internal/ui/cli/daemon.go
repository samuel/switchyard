package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"samuelks.com/switchyard/internal/config"
	"samuelks.com/switchyard/internal/daemon"
	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/logging"
	"samuelks.com/switchyard/internal/rpc/client"
	"samuelks.com/switchyard/internal/rpc/pb"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// Daemon modes.
const (
	modeAuto     = "auto"     // use the daemon, starting it if needed; else run in-process
	modeOff      = "off"      // always run in-process
	modeRequired = "required" // use the daemon or fail
)

// daemonEnv is the environment variable that sets the daemon mode.
const daemonEnv = "SWITCHYARD_DAEMON"

// daemonMode returns the mode from --daemon, $SWITCHYARD_DAEMON, or the config.
func (a *app) daemonMode(cfg *config.Config) (string, error) {
	mode, from := a.opts.daemon, "--daemon"
	if mode == "" {
		mode, from = a.getenv(daemonEnv), "$"+daemonEnv
	}
	if mode == "" {
		mode, from = cfg.Daemon.Mode, "daemon.mode"
	}
	switch mode {
	case modeAuto, modeOff, modeRequired:
		return mode, nil
	}
	return "", usagef("%s: invalid daemon mode %q (want auto, off, or required)", from, mode)
}

// answerPrompts asks on the terminal the daemon's questions that belong to no job, such
// as a host key or password for a connection this command opens, until the command
// ends. It returns once the daemon routes such questions here.
func (a *app) answerPrompts(c *client.Client) {
	if !c.HasFeature(pb.FeatureSubscribeReady) {
		return // no way to know when the subscription is in place
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev, err := range c.Subscribe(ctx, engine.EventFilter{Prompts: true, NoJobs: true, NoJobPrompts: true}) {
			if err != nil {
				return
			}
			if ev.Ready {
				close(ready)
			}
			if p := ev.Prompt; p != nil {
				ans, err := termPrompter{a}.Prompt(ctx, p.Prompt)
				if err != nil {
					continue
				}
				if err := c.AnswerPrompt(ctx, p.ID, ans); err != nil {
					slog.Debug("answering prompt", "err", err)
				}
			}
		}
	}()
	select {
	case <-ready:
	case <-done:
	case <-time.After(5 * time.Second):
	}
	a.prompts = func() {
		cancel()
		<-done
	}
}

func (a *app) waitTimeout(cfg *config.Config) time.Duration {
	if a.opts.waitTimeout > 0 {
		return a.opts.waitTimeout
	}
	return time.Duration(cfg.Daemon.WaitTimeout)
}

func (a *app) protocolMajor() int32 {
	if a.protoMajor != 0 {
		return a.protoMajor
	}
	return pb.ProtocolMajor
}

func (a *app) socketPath(cfg *config.Config) (string, error) {
	var run string
	if a.runDir != nil {
		var err error
		if run, err = a.runDir(); err != nil {
			run = ""
		}
	}
	return daemon.SocketPath(daemon.SocketOptions{Override: cfg.Daemon.Socket, RunDir: run, TempDir: a.tempDir})
}

// errNoDaemon means no daemon answered on the socket.
var errNoDaemon = errors.New("the daemon is not running")

// dial connects to a running daemon. It fails fast with errNoDaemon when nothing
// listens on the socket.
func (a *app) dial(ctx context.Context, socket string) (*client.Client, *pb.HelloResponse, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, nil, errNoDaemon
	}
	conn.Close()
	c, err := client.Dial(socket)
	if err != nil {
		return nil, nil, err
	}
	hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	hello, err := c.Hello(hctx, a.name+" "+version())
	if err != nil {
		c.Close()
		return nil, nil, fmt.Errorf("daemon hello: %w", err)
	}
	return c, hello, nil
}

// spawn starts a daemon and waits up to timeout for it to answer.
func (a *app) spawn(ctx context.Context, socket string, timeout time.Duration) (*client.Client, *pb.HelloResponse, error) {
	if a.spawnDaemon == nil || !daemon.Supported {
		return nil, nil, daemon.ErrUnsupported
	}
	args := []string{"daemon", "run"}
	if a.opts.config != "" {
		args = append(args, "--config", a.opts.config)
	}
	if err := a.spawnDaemon(args); err != nil {
		return nil, nil, fmt.Errorf("start daemon: %w", err)
	}
	return a.waitForDaemon(ctx, socket, timeout)
}

// waitForDaemon polls the socket until a daemon answers.
func (a *app) waitForDaemon(ctx context.Context, socket string, timeout time.Duration) (*client.Client, *pb.HelloResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		c, hello, err := a.dial(ctx, socket)
		if !errors.Is(err, errNoDaemon) {
			return c, hello, err
		}
		select {
		case <-ctx.Done():
			return nil, nil, fmt.Errorf("the daemon didn't start within %s", timeout)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// waitGone waits until nothing listens on the socket.
func waitGone(ctx context.Context, socket string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "unix", socket)
		if err != nil {
			return nil
		}
		conn.Close()
		select {
		case <-ctx.Done():
			return fmt.Errorf("the daemon didn't exit within %s", timeout)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// connect returns a client for a compatible daemon, starting one if spawn is set. A nil
// client with a nil error means to run in-process.
func (a *app) connect(ctx context.Context, cfg *config.Config, spawn bool) (*client.Client, error) {
	mode, err := a.daemonMode(cfg)
	if err != nil || mode == modeOff {
		return nil, err
	}
	required := mode == modeRequired
	fallback := func(why error) (*client.Client, error) {
		if required {
			return nil, why
		}
		fmt.Fprintf(a.stderr, "%s: warning: %v; running in-process\n", a.name, why)
		return nil, nil
	}
	if !daemon.Supported {
		if required {
			return nil, daemon.ErrUnsupported
		}
		return nil, nil
	}
	socket, err := a.socketPath(cfg)
	if err != nil {
		return fallback(err)
	}
	timeout := a.waitTimeout(cfg)
	c, hello, err := a.dial(ctx, socket)
	if errors.Is(err, errNoDaemon) {
		if !spawn && !required {
			return nil, nil
		}
		c, hello, err = a.spawn(ctx, socket, timeout)
	}
	if err != nil {
		return fallback(err)
	}
	ours, theirs := a.protocolMajor(), hello.GetProtocolMajor()
	switch {
	case theirs == ours:
		return c, nil
	case theirs > ours:
		c.Close()
		return fallback(fmt.Errorf("the running daemon (%s, protocol %d) is newer than this client (protocol %d)",
			hello.GetVersion(), theirs, ours))
	}
	// The daemon is older: replace it once it has nothing to do.
	defer c.Close()
	if hello.GetActiveJobs() > 0 {
		old := fmt.Errorf("the running daemon (%s, protocol %d) is older than this client (protocol %d) and has %d active jobs",
			hello.GetVersion(), theirs, ours, hello.GetActiveJobs())
		if !required {
			return fallback(old)
		}
		fmt.Fprintf(a.stderr, "%s: %v; waiting up to %s for them to finish\n", a.name, old, timeout)
		if err := waitIdle(ctx, c, timeout); err != nil {
			return nil, err
		}
	}
	if err := c.Stop(ctx, pb.StopMode_STOP_MODE_IDLE); err != nil {
		return fallback(fmt.Errorf("stop the older daemon: %w", err))
	}
	if err := waitGone(ctx, socket, timeout); err != nil {
		return fallback(err)
	}
	c, hello, err = a.spawn(ctx, socket, timeout)
	if err != nil {
		return fallback(err)
	}
	if hello.GetProtocolMajor() != ours {
		c.Close()
		return fallback(fmt.Errorf("the started daemon speaks protocol %d, not %d", hello.GetProtocolMajor(), ours))
	}
	return c, nil
}

// waitIdle waits until the daemon has no active jobs.
func waitIdle(ctx context.Context, c *client.Client, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		st, err := c.Status(ctx)
		if err == nil && st.GetActiveJobs() == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the older daemon still has active jobs after %s", timeout)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (a *app) daemonCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run, start, stop, or check the background daemon",
		Long: `The daemon runs transfers in the background, so they continue after the command that
started them exits and other commands can follow them. Commands start it when needed
(see --daemon); it exits once idle for daemon.idle_timeout.`,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return usagef("unknown command %q", args[0])
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(a.daemonRunCmd(), a.daemonStartCmd(), a.daemonStopCmd(), a.daemonStatusCmd())
	return cmd
}

func (a *app) daemonRunCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "run",
		Short: "Run the daemon in the foreground",
		Args:  exactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := a.config()
			if err != nil {
				return err
			}
			socket, err := a.socketPath(cfg)
			if err != nil {
				return err
			}
			if a.logDir != nil {
				if dir, err := a.logDir(); err == nil {
					closer, err := logging.SetupFile(dir, "daemon", min(a.level, slog.LevelInfo))
					if err != nil {
						return err
					}
					defer closer.Close()
				}
			}
			path, err := a.configPath()
			if err != nil {
				return err
			}
			topts := a.transfer
			topts.Workers = cfg.Transfer.Concurrency
			topts.PerSite = cfg.Transfer.PerSiteConcurrency
			topts.PartialSuffix = cfg.Transfer.PartialSuffix
			topts.Logger = slog.Default()
			topts.Store = a.openJobs()
			err = daemon.Run(cmd.Context(), daemon.Options{
				Socket:      socket,
				IdleTimeout: time.Duration(cfg.Daemon.IdleTimeout),
				Engine: engine.Options{
					Registry:     a.registry(),
					Resolve:      newConfigResolver(path, cfg).resolve,
					ConnsPerSite: cfg.Transfer.PerSiteConcurrency,
					Transfer:     topts,
					Cache:        cacheOptions(cfg),
				},
				Version:       version(),
				Logger:        slog.Default(),
				ProtocolMajor: a.protoMajor,
			})
			if errors.Is(err, daemon.ErrRunning) {
				return fmt.Errorf("%w (socket %s)", err, display(socket))
			}
			return err
		},
	}
}

func (a *app) daemonStartCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Start the daemon in the background if it isn't running",
		Args:  exactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := a.config()
			if err != nil {
				return err
			}
			socket, err := a.socketPath(cfg)
			if err != nil {
				return err
			}
			c, hello, err := a.dial(cmd.Context(), socket)
			if errors.Is(err, errNoDaemon) {
				c, hello, err = a.spawn(cmd.Context(), socket, a.waitTimeout(cfg))
			}
			if err != nil {
				return err
			}
			defer c.Close()
			fmt.Fprintf(a.stderr, "Daemon running (pid %d, %s)\n", hello.GetPid(), hello.GetVersion())
			return nil
		},
	}
}

func (a *app) daemonStopCmd() *cobra.Command {
	var jobs string
	cmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop the daemon",
		Long: `Stop the daemon. --jobs says what happens to active jobs: interrupt them (they resume
when the daemon starts again), wait for them to finish, cancel them, or refuse to stop
while there are any.`,
		Args: exactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			modes := map[string]pb.StopMode{
				"interrupt": pb.StopMode_STOP_MODE_INTERRUPT, "wait": pb.StopMode_STOP_MODE_DRAIN,
				"cancel": pb.StopMode_STOP_MODE_CANCEL, "refuse": pb.StopMode_STOP_MODE_IDLE,
			}
			mode, ok := modes[jobs]
			if !ok {
				return usagef("--jobs: invalid value %q (want interrupt, wait, cancel, or refuse)", jobs)
			}
			ctx := cmd.Context()
			cfg, err := a.config()
			if err != nil {
				return err
			}
			socket, err := a.socketPath(cfg)
			if err != nil {
				return err
			}
			c, _, err := a.dial(ctx, socket)
			if errors.Is(err, errNoDaemon) {
				fmt.Fprintln(a.stderr, "The daemon is not running")
				return nil
			}
			if err != nil {
				return err
			}
			defer c.Close()
			if err := c.Stop(ctx, mode); err != nil {
				return fmt.Errorf("stop: %w", err)
			}
			timeout := a.waitTimeout(cfg)
			if mode == pb.StopMode_STOP_MODE_DRAIN {
				timeout = 365 * 24 * time.Hour // as long as the jobs take
			}
			return waitGone(ctx, socket, timeout)
		},
	}
	cmd.Flags().StringVar(&jobs, "jobs", "interrupt", "active jobs: interrupt, wait, cancel, or refuse")
	return cmd
}

type daemonStatusJSON struct {
	Running       bool      `json:"running"`
	Pid           int32     `json:"pid,omitempty"`
	Version       string    `json:"version,omitempty"`
	Protocol      string    `json:"protocol,omitempty"`
	Started       time.Time `json:"started,omitzero"`
	Clients       int32     `json:"clients"`
	ActiveJobs    int32     `json:"active_jobs"`
	Socket        string    `json:"socket"`
	IdleTimeout   float64   `json:"idle_timeout_seconds,omitempty"`
	ClientVersion string    `json:"client_version"`
}

func (a *app) daemonStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether the daemon is running",
		Args:  exactArgs(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := a.config()
			if err != nil {
				return err
			}
			socket, err := a.socketPath(cfg)
			if err != nil {
				return err
			}
			out := daemonStatusJSON{Socket: socket, ClientVersion: version()}
			c, _, err := a.dial(cmd.Context(), socket)
			if err != nil && !errors.Is(err, errNoDaemon) {
				return err
			}
			if c != nil {
				defer c.Close()
				st, err := c.Status(cmd.Context())
				if err != nil {
					return err
				}
				out = daemonStatusJSON{
					Running: true, Pid: st.GetPid(), Version: st.GetVersion(),
					Protocol: fmt.Sprintf("%d.%d", st.GetProtocolMajor(), st.GetProtocolMinor()),
					Started:  pb.GoTime(st.GetStarted()).UTC(), Clients: st.GetClients() - 1, // not counting this one
					ActiveJobs: st.GetActiveJobs(), Socket: st.GetSocket(),
					IdleTimeout: st.GetIdleTimeout().AsDuration().Seconds(), ClientVersion: version(),
				}
			}
			switch {
			case a.opts.json:
				if err := writeJSON(a.stdout, out); err != nil {
					return err
				}
			case !out.Running:
				fmt.Fprintf(a.stdout, "Not running\nSocket: %s\n", display(socket))
			default:
				fmt.Fprintf(a.stdout, "Running (pid %d)\nVersion: %s (protocol %s)\nStarted: %s\nClients: %d\nActive jobs: %d\nIdle timeout: %s\nSocket: %s\n",
					out.Pid, out.Version, out.Protocol, out.Started.In(a.tz).Format(time.DateTime), out.Clients,
					out.ActiveJobs, time.Duration(out.IdleTimeout*float64(time.Second)), display(out.Socket))
			}
			if !out.Running {
				return exitError(exitFailure)
			}
			return nil
		},
	}
}

// configResolver resolves sites from the config file, reloading it when it changes so a
// long-running daemon sees sites added after it started.
type configResolver struct {
	path string

	mu      sync.Mutex
	cfg     *config.Config
	modTime time.Time
	size    int64
}

func newConfigResolver(path string, cfg *config.Config) *configResolver {
	r := &configResolver{path: path, cfg: cfg}
	if fi, err := os.Stat(path); err == nil {
		r.modTime, r.size = fi.ModTime(), fi.Size()
	}
	return r
}

func (r *configResolver) resolve(site string) (registry.SiteConfig, error) {
	r.mu.Lock()
	if fi, err := os.Stat(r.path); err == nil && (!fi.ModTime().Equal(r.modTime) || fi.Size() != r.size) {
		if cfg, err := config.Load(r.path); err == nil {
			r.cfg = cfg
		} else {
			slog.Warn("config changed but doesn't load; keeping the previous one", "err", strings.TrimSpace(err.Error()))
		}
		r.modTime, r.size = fi.ModTime(), fi.Size()
	}
	sites := r.cfg.SiteConfigs()
	r.mu.Unlock()
	return engine.Sites(sites)(site)
}
