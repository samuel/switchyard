package remote_test

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"samuelks.com/switchyard/internal/backend/mem"
	"samuelks.com/switchyard/internal/backend/remote"
	"samuelks.com/switchyard/internal/engine"
	"samuelks.com/switchyard/internal/rpc/server"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
	"samuelks.com/switchyard/internal/vfs/vfstest"
)

// serve starts an engine with the mem scheme behind a server and returns a connection
// to it.
func serve(t *testing.T) *grpc.ClientConn {
	t.Helper()
	reg := registry.New()
	reg.Register("mem", mem.NewFactory())
	e := engine.New(engine.Options{Registry: reg})
	srv := server.New(server.Options{Engine: e})
	l := bufconn.Listen(1 << 20)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Serve(l) //nolint:errcheck // ends with Stop
	}()
	cc, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return l.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cc.Close()
		srv.Stop()
		<-done
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	})
	return cc
}

func TestConformance(t *testing.T) {
	vfstest.Run(t, vfstest.Options{New: func(t *testing.T) (vfs.FS, string) {
		cc := serve(t)
		fsys, err := remote.New(t.Context(), cc, "mem://conformance")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { fsys.Close() })
		if err := fsys.Mkdir(t.Context(), "/test"); err != nil {
			t.Fatal(err)
		}
		return fsys, "/test"
	}})
}
