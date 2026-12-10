// Package client implements engine.API over gRPC, for a frontend whose engine runs in
// the daemon.
package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"slices"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"samuelks.com/switchyard/internal/backend/remote"
	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/rpc/conv"
	"samuelks.com/switchyard/internal/rpc/pb"
	"samuelks.com/switchyard/internal/vfs"
)

// Client is a connection to the daemon.
type Client struct {
	cc     *grpc.ClientConn
	Daemon pb.DaemonServiceClient
	engine pb.EngineServiceClient
	hello  *pb.HelloResponse
}

var _ engine.API = (*Client)(nil)

// Dial connects to the daemon's socket. It doesn't wait for the connection; Hello does.
func Dial(socket string, opts ...grpc.DialOption) (*Client, error) {
	opts = append([]grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()), // a Unix socket the daemon guards
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", addr)
		}),
	}, opts...)
	cc, err := grpc.NewClient("passthrough:///"+socket, opts...)
	if err != nil {
		return nil, err
	}
	return New(cc), nil
}

// New returns a client on cc, which it closes on Close.
func New(cc *grpc.ClientConn) *Client {
	return &Client{cc: cc, Daemon: pb.NewDaemonServiceClient(cc), engine: pb.NewEngineServiceClient(cc)}
}

// Close closes the connection.
func (c *Client) Close() error { return c.cc.Close() }

// Conn returns the connection.
func (c *Client) Conn() *grpc.ClientConn { return c.cc }

// Hello exchanges versions with the daemon, waiting until it answers or ctx ends.
func (c *Client) Hello(ctx context.Context, client string) (*pb.HelloResponse, error) {
	resp, err := c.Daemon.Hello(ctx, &pb.HelloRequest{
		ProtocolMajor: pb.ProtocolMajor, ProtocolMinor: pb.ProtocolMinor, Features: pb.Features(), Client: client,
	}, grpc.WaitForReady(true))
	if err != nil {
		return nil, pb.FromStatus(err)
	}
	c.hello = resp
	return resp, nil
}

// HasFeature reports whether the daemon offered feature in Hello.
func (c *Client) HasFeature(feature string) bool {
	return slices.Contains(c.hello.GetFeatures(), feature)
}

// Status returns the daemon's status.
func (c *Client) Status(ctx context.Context) (*pb.StatusResponse, error) {
	resp, err := c.Daemon.Status(ctx, &pb.StatusRequest{})
	return resp, pb.FromStatus(err)
}

// Stop asks the daemon to exit.
func (c *Client) Stop(ctx context.Context, mode pb.StopMode) error {
	_, err := c.Daemon.Stop(ctx, &pb.StopRequest{Mode: mode})
	return pb.FromStatus(err)
}

// FS implements engine.API with a backend that forwards to the daemon.
func (c *Client) FS(ctx context.Context, site string) (vfs.FS, error) {
	fsys, err := remote.New(ctx, c.cc, site)
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", site, err)
	}
	return fsys, nil
}

// Submit implements engine.API.
func (c *Client) Submit(ctx context.Context, spec engine.JobSpec) (engine.JobID, error) {
	resp, err := c.engine.Submit(ctx, &pb.SubmitRequest{Spec: conv.FromSpec(spec, true)})
	if err != nil {
		return "", pb.FromStatus(err)
	}
	return engine.JobID(resp.GetId()), nil
}

// Jobs implements engine.API.
func (c *Client) Jobs(ctx context.Context) ([]engine.JobState, error) {
	resp, err := c.engine.Jobs(ctx, &pb.JobsRequest{})
	if err != nil {
		return nil, pb.FromStatus(err)
	}
	out := make([]engine.JobState, len(resp.GetJobs()))
	for i, j := range resp.GetJobs() {
		out[i] = conv.GoJobState(j)
	}
	return out, nil
}

// Job implements engine.API.
func (c *Client) Job(ctx context.Context, id engine.JobID) (engine.JobState, error) {
	resp, err := c.engine.Job(ctx, &pb.JobRequest{Id: string(id)})
	if err != nil {
		return engine.JobState{}, pb.FromStatus(err)
	}
	return conv.GoJobState(resp.GetJob()), nil
}

// Control implements engine.API.
func (c *Client) Control(ctx context.Context, id engine.JobID, op engine.JobOp) error {
	_, err := c.engine.Control(ctx, &pb.ControlRequest{Id: string(id), Op: conv.FromJobOp(op)})
	return pb.FromStatus(err)
}

// Subscribe implements engine.API.
func (c *Client) Subscribe(ctx context.Context, filter engine.EventFilter) iter.Seq2[engine.Event, error] {
	return func(yield func(engine.Event, error) bool) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stream, err := c.engine.Subscribe(ctx, &pb.SubscribeRequest{Filter: conv.FromFilter(filter)})
		for err == nil {
			var resp *pb.SubscribeResponse
			if resp, err = stream.Recv(); err == nil {
				if !yield(conv.GoEvent(resp.GetEvent()), nil) {
					return
				}
			}
		}
		if cerr := ctx.Err(); cerr != nil {
			err = cerr
		} else if errors.Is(err, io.EOF) {
			err = fmt.Errorf("daemon ended the subscription: %w", vfs.ErrConnection)
		} else {
			err = pb.FromStatus(err)
		}
		yield(engine.Event{}, err)
	}
}

// List implements engine.API. A daemon without the listing cache gets a plain listing.
func (c *Client) List(ctx context.Context, loc vfs.Location, opts engine.ListOptions) (engine.Listing, error) {
	if !c.HasFeature(pb.FeatureListCache) {
		return c.listDirect(ctx, loc)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.engine.ListDir(ctx, &pb.ListDirRequest{
		Dir: pb.FromLocation(loc), Trigger: pb.ListTrigger(opts.Trigger + 1), Since: opts.Since,
	})
	if err != nil {
		return engine.Listing{}, pb.FromStatus(err)
	}
	var l engine.Listing
	for first := true; ; first = false {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return l, nil
		}
		if err != nil {
			return engine.Listing{}, pb.FromStatus(err)
		}
		if first {
			l.Version, l.Fetched, l.Cached = resp.GetVersion(), pb.GoTime(resp.GetFetched()), resp.GetCached()
			l.Revalidating, l.Unchanged = resp.GetRevalidating(), resp.GetUnchanged()
		}
		for _, e := range resp.GetEntries() {
			l.Entries = append(l.Entries, pb.GoEntry(e))
		}
	}
}

// listDirect lists loc through the daemon's backend, without a cache.
func (c *Client) listDirect(ctx context.Context, loc vfs.Location) (engine.Listing, error) {
	fsys, err := c.FS(ctx, loc.Site)
	if err != nil {
		return engine.Listing{}, err
	}
	e, err := vfs.StatFollow(ctx, fsys, loc.Path)
	if err != nil {
		return engine.Listing{}, err
	}
	if !e.IsDir() {
		return engine.Listing{}, vfs.PathError("list", loc.Path, vfs.ErrNotDir)
	}
	l := engine.Listing{Fetched: time.Now()}
	for e, err := range fsys.List(ctx, loc.Path) {
		if err != nil {
			return engine.Listing{}, err
		}
		l.Entries = append(l.Entries, e)
	}
	return l, nil
}

// AnswerPrompt implements engine.API.
func (c *Client) AnswerPrompt(ctx context.Context, id engine.PromptID, answer engine.PromptAnswer) error {
	_, err := c.engine.AnswerPrompt(ctx, &pb.AnswerPromptRequest{Id: string(id), Answer: conv.FromAnswer(answer)})
	return pb.FromStatus(err)
}
