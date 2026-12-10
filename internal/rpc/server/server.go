// Package server exposes an engine.Engine as gRPC services.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/stats"
	"google.golang.org/protobuf/types/known/durationpb"

	"samuelks.com/switchyard/internal/action"
	"samuelks.com/switchyard/internal/engine"
	_ "samuelks.com/switchyard/internal/rpc/conv" // registers engine errors
	"samuelks.com/switchyard/internal/rpc/pb"
)

// Options configure a Server.
type Options struct {
	Engine      *engine.Engine
	Version     string // release version
	Socket      string // for Status
	IdleTimeout time.Duration
	Logger      *slog.Logger // default slog.Default()
	// ProtocolMajor overrides the protocol major version announced, for tests.
	ProtocolMajor int32
	// Stop handles DaemonService.Stop. Without it Stop is unsupported.
	Stop func(ctx context.Context, mode pb.StopMode) error
	// Clients is called with the number of connected clients whenever it changes.
	Clients func(n int)
	// ServerOptions are added to the gRPC server's.
	ServerOptions []grpc.ServerOption
}

// Server serves the daemon, engine, and file system services.
type Server struct {
	opts    Options
	engine  *engine.Engine
	log     *slog.Logger
	grpc    *grpc.Server
	started time.Time
	clients atomic.Int64

	mu        sync.Mutex
	downloads map[string]download
}

// download is a download source an action returned, kept so its URL never leaves the
// daemon.
type download struct {
	src   action.DownloadSource
	added time.Time
}

// downloadTTL is how long a download handle stays valid.
const downloadTTL = 24 * time.Hour

// New returns a server for opts.Engine.
func New(opts Options) *Server {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.ProtocolMajor == 0 {
		opts.ProtocolMajor = pb.ProtocolMajor
	}
	s := &Server{
		opts: opts, engine: opts.Engine, log: opts.Logger, started: time.Now(),
		downloads: make(map[string]download),
	}
	gopts := append([]grpc.ServerOption{grpc.StatsHandler(connCounter{s})}, opts.ServerOptions...)
	s.grpc = grpc.NewServer(gopts...)
	pb.RegisterDaemonServiceServer(s.grpc, daemonService{s: s})
	pb.RegisterEngineServiceServer(s.grpc, engineService{s: s})
	pb.RegisterFileSystemServiceServer(s.grpc, fsService{s: s})
	return s
}

// Serve accepts connections on l until Stop.
func (s *Server) Serve(l net.Listener) error {
	err := s.grpc.Serve(l)
	if errors.Is(err, grpc.ErrServerStopped) {
		return nil
	}
	return err
}

// Stop closes every connection and stops serving.
func (s *Server) Stop() { s.grpc.Stop() }

// GracefulStop stops accepting connections and waits for open calls to end.
func (s *Server) GracefulStop() { s.grpc.GracefulStop() }

// ClientCount returns how many clients are connected.
func (s *Server) ClientCount() int { return int(s.clients.Load()) }

// connCounter tracks connected clients.
type connCounter struct{ s *Server }

func (c connCounter) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context   { return ctx }
func (c connCounter) HandleRPC(context.Context, stats.RPCStats)                         {}
func (c connCounter) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context { return ctx }

func (c connCounter) HandleConn(_ context.Context, st stats.ConnStats) {
	var n int64
	switch st.(type) {
	case *stats.ConnBegin:
		n = c.s.clients.Add(1)
	case *stats.ConnEnd:
		n = c.s.clients.Add(-1)
	default:
		return
	}
	if c.s.opts.Clients != nil {
		c.s.opts.Clients(int(n))
	}
}

// activeJobs counts jobs that keep the daemon busy.
func (s *Server) activeJobs(ctx context.Context) int {
	jobs, err := s.engine.Jobs(ctx)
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

type daemonService struct {
	pb.UnimplementedDaemonServiceServer
	s *Server
}

func (d daemonService) Hello(ctx context.Context, req *pb.HelloRequest) (*pb.HelloResponse, error) {
	s := d.s
	s.log.Debug("client hello", "client", req.GetClient(), "protocol", req.GetProtocolMajor(), "minor", req.GetProtocolMinor())
	return &pb.HelloResponse{
		ProtocolMajor: s.opts.ProtocolMajor, ProtocolMinor: pb.ProtocolMinor, Features: pb.Features(),
		Version: s.opts.Version, Pid: int32(os.Getpid()), ActiveJobs: int32(s.activeJobs(ctx)), //nolint:gosec // pids and counts fit
	}, nil
}

func (d daemonService) Status(ctx context.Context, _ *pb.StatusRequest) (*pb.StatusResponse, error) {
	s := d.s
	return &pb.StatusResponse{
		Pid: int32(os.Getpid()), Version: s.opts.Version, //nolint:gosec // pids fit
		ProtocolMajor: s.opts.ProtocolMajor, ProtocolMinor: pb.ProtocolMinor, Started: pb.Time(s.started),
		Clients: int32(s.ClientCount()), ActiveJobs: int32(s.activeJobs(ctx)), Socket: s.opts.Socket, //nolint:gosec // counts fit
		IdleTimeout: durationpb.New(s.opts.IdleTimeout),
	}, nil
}

func (d daemonService) Stop(ctx context.Context, req *pb.StopRequest) (*pb.StopResponse, error) {
	if d.s.opts.Stop == nil {
		return d.UnimplementedDaemonServiceServer.Stop(ctx, req)
	}
	if err := d.s.opts.Stop(ctx, req.GetMode()); err != nil {
		return nil, pb.ToStatus(err)
	}
	return &pb.StopResponse{}, nil
}

// addDownload keeps src and returns its handle.
func (s *Server) addDownload(src action.DownloadSource) string {
	b := make([]byte, 16)
	rand.Read(b)
	h := hex.EncodeToString(b)
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, d := range s.downloads {
		if now.Sub(d.added) > downloadTTL {
			delete(s.downloads, k)
		}
	}
	s.downloads[h] = download{src: src, added: now}
	return h
}

func (s *Server) lookupDownload(h string) (action.DownloadSource, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.downloads[h]
	return d.src, ok
}
