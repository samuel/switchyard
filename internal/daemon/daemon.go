// Package daemon runs the background daemon: the socket and its lock, the engine behind
// the RPC server, idle exit, and resuming interrupted jobs.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/rpc/pb"
	"samuelks.com/switchyard/internal/rpc/server"
	"samuelks.com/switchyard/internal/transfer"
)

// Errors.
var (
	ErrRunning     = errors.New("a daemon is already running") // another daemon holds the lock
	ErrUnsupported = errors.New("the daemon is not supported on this platform")
)

// Options configure Run.
type Options struct {
	// Socket is the socket path, from SocketPath.
	Socket string
	// IdleTimeout is how long the daemon waits with no clients and no active jobs before
	// exiting; 0 means never.
	IdleTimeout time.Duration
	// CheckInterval is how often the daemon checks that its socket is still there,
	// recreating it if not; default one minute.
	CheckInterval time.Duration
	// Engine configures the engine. Prompts go to clients, so its Prompter is ignored.
	Engine  engine.Options
	Version string
	Logger  *slog.Logger // default slog.Default()
	// Ready is called once the daemon accepts connections.
	Ready func()
	// ProtocolMajor overrides the protocol major version announced, for tests.
	ProtocolMajor int32
}

type daemon struct {
	opts   Options
	log    *slog.Logger
	engine *engine.Engine
	srv    *server.Server
	stops  chan pb.StopMode
	wg     sync.WaitGroup // Serve calls

	mu       sync.Mutex
	listener net.Listener
	sockFile os.FileInfo // the socket, to notice when it is removed or replaced
}

// Run runs the daemon until ctx ends, a client stops it, or it has been idle for
// IdleTimeout. Active jobs are interrupted when it exits, and resume when a daemon
// starts again.
func Run(ctx context.Context, opts Options) error {
	if !Supported {
		return ErrUnsupported
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.CheckInterval <= 0 {
		opts.CheckInterval = time.Minute
	}
	lk, err := lock(lockPath(opts.Socket))
	if err != nil {
		return err
	}
	defer lk.release() //nolint:errcheck // closing the lock file only drops the lock

	d := &daemon{opts: opts, log: opts.Logger, stops: make(chan pb.StopMode, 1)}
	l, err := d.listen()
	if err != nil {
		return err
	}
	opts.Engine.Transfer.Prompter = nil
	opts.Engine.Transfer.ResumeForPrompts = true
	if opts.Engine.Transfer.Logger == nil {
		opts.Engine.Transfer.Logger = opts.Logger
	}
	d.engine = engine.New(opts.Engine)
	d.srv = server.New(server.Options{
		Engine: d.engine, Version: opts.Version, Socket: opts.Socket, IdleTimeout: opts.IdleTimeout,
		Logger: opts.Logger, Stop: d.stop, ProtocolMajor: opts.ProtocolMajor,
	})
	d.serve(l)
	d.log.Info("daemon started", "socket", opts.Socket, "pid", os.Getpid(), "version", opts.Version)
	d.resumeInterrupted(ctx)
	if opts.Ready != nil {
		opts.Ready()
	}

	mode := d.loop(ctx)
	d.log.Info("daemon stopping", "mode", mode)
	if mode == pb.StopMode_STOP_MODE_CANCEL {
		d.cancelActive()
	}
	// Closing the engine interrupts what is still running and ends subscriptions, so
	// attached clients hear the final job states before the server goes.
	cerr := d.engine.Close()
	stopped := make(chan struct{})
	go func() {
		d.srv.GracefulStop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		d.srv.Stop()
	}
	d.wg.Wait()
	d.mu.Lock()
	if fi, err := os.Lstat(opts.Socket); err == nil && os.SameFile(fi, d.sockFile) {
		os.Remove(opts.Socket)
	}
	d.mu.Unlock()
	d.log.Info("daemon stopped")
	return cerr
}

// listen creates the socket, replacing a stale one; the lock says no daemon uses it.
func (d *daemon) listen() (net.Listener, error) {
	dir := filepath.Dir(d.opts.Socket)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("socket directory: %w", err)
	}
	if err := checkDir(dir, false); err != nil {
		return nil, err
	}
	if err := os.Remove(d.opts.Socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove stale socket: %w", err)
	}
	l, err := net.Listen("unix", d.opts.Socket)
	if err != nil {
		return nil, err
	}
	if ul, ok := l.(*net.UnixListener); ok {
		// The path may hold a newer socket by the time this one closes; Run removes its
		// own.
		ul.SetUnlinkOnClose(false)
	}
	if err := os.Chmod(d.opts.Socket, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	fi, err := os.Lstat(d.opts.Socket)
	if err != nil {
		l.Close()
		return nil, err
	}
	d.mu.Lock()
	d.listener, d.sockFile = l, fi
	d.mu.Unlock()
	return peerListener{Listener: l, log: d.log}, nil
}

func (d *daemon) serve(l net.Listener) {
	d.wg.Go(func() {
		if err := d.srv.Serve(l); err != nil {
			d.log.Debug("listener ended", "err", err)
		}
	})
}

// active counts jobs that keep the daemon running.
func (d *daemon) active(ctx context.Context) int {
	jobs, err := d.engine.Jobs(ctx)
	if err != nil {
		return 0
	}
	var n int
	for _, j := range jobs {
		if j.Active() {
			n++
		}
	}
	return n
}

// resumeInterrupted restarts jobs that were interrupted, such as by the last daemon
// exiting. Jobs waiting for an answer resume when a client that answers attaches.
func (d *daemon) resumeInterrupted(ctx context.Context) {
	jobs, err := d.engine.Jobs(ctx)
	if err != nil {
		return
	}
	for _, j := range jobs {
		if j.State != transfer.StateInterrupted || !j.Resumable {
			continue
		}
		if err := d.engine.Control(ctx, j.ID, engine.JobOp{Kind: transfer.OpResume}); err != nil {
			d.log.Info("can't resume job", "job", j.ID, "err", err)
		}
	}
}

// stop handles a client's stop request.
func (d *daemon) stop(ctx context.Context, mode pb.StopMode) error {
	if mode == pb.StopMode_STOP_MODE_UNSPECIFIED {
		mode = pb.StopMode_STOP_MODE_IDLE
	}
	if n := d.active(ctx); mode == pb.StopMode_STOP_MODE_IDLE && n > 0 {
		return status.Errorf(codes.FailedPrecondition, "%d active jobs", n)
	}
	select {
	case d.stops <- mode:
	default: // a stop is already pending
	}
	return nil
}

// cancelActive cancels active jobs and waits briefly for them to end.
func (d *daemon) cancelActive() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	jobs, err := d.engine.Jobs(ctx)
	if err != nil {
		return
	}
	for _, j := range jobs {
		if !j.State.Done() {
			d.engine.Control(ctx, j.ID, engine.JobOp{Kind: transfer.OpCancel}) //nolint:errcheck // best effort on the way out
		}
	}
	for d.active(ctx) > 0 && ctx.Err() == nil {
		time.Sleep(50 * time.Millisecond)
	}
}

// loop waits for a reason to exit and returns how to stop.
func (d *daemon) loop(ctx context.Context) pb.StopMode {
	tick := min(time.Second, d.opts.CheckInterval)
	if t := d.opts.IdleTimeout / 4; t > 0 {
		tick = min(max(t, 10*time.Millisecond), tick)
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	nextCheck := time.Now().Add(d.opts.CheckInterval)
	var idleSince time.Time
	draining := false
	for {
		select {
		case <-ctx.Done():
			return pb.StopMode_STOP_MODE_INTERRUPT
		case mode := <-d.stops:
			if mode != pb.StopMode_STOP_MODE_DRAIN {
				return mode
			}
			draining = true
		case now := <-ticker.C:
			if now.After(nextCheck) {
				d.checkSocket()
				nextCheck = now.Add(d.opts.CheckInterval)
			}
			active := d.active(ctx)
			if draining && active == 0 {
				return pb.StopMode_STOP_MODE_IDLE
			}
			if d.opts.IdleTimeout <= 0 || active > 0 || d.srv.ClientCount() > 0 {
				idleSince = time.Time{}
				continue
			}
			if idleSince.IsZero() {
				idleSince = now
			} else if now.Sub(idleSince) >= d.opts.IdleTimeout {
				d.log.Info("idle; exiting", "timeout", d.opts.IdleTimeout)
				return pb.StopMode_STOP_MODE_IDLE
			}
		}
	}
}

// checkSocket recreates the socket if it was removed or replaced, such as by a cleaner
// of temporary files.
func (d *daemon) checkSocket() {
	d.mu.Lock()
	want, old := d.sockFile, d.listener
	d.mu.Unlock()
	if fi, err := os.Lstat(d.opts.Socket); err == nil && os.SameFile(fi, want) {
		return
	}
	d.log.Warn("socket missing or replaced; recreating", "socket", d.opts.Socket)
	l, err := d.listen()
	if err != nil {
		d.log.Error("recreating socket", "err", err)
		return
	}
	// Connections already accepted stay open.
	old.Close()
	d.serve(l)
}
