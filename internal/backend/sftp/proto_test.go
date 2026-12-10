package sftp

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/vfstest"
)

// checkFileConn puts a proxy in front of the pkg/sftp server that adds the check-file
// extension: it hashes sha256 and sha1 itself and answers other algorithms with sha1,
// as a server lacking them would.
type checkFileConn struct{ pipeConn }

func (c *checkFileConn) session(ctx context.Context) (io.ReadWriteCloser, error) {
	srv, err := c.pipeConn.session(ctx)
	if err != nil {
		return nil, err
	}
	client, proxy := net.Pipe()
	var wmu sync.Mutex
	write := func(b []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		_, err := proxy.Write(b)
		return err
	}
	var wg sync.WaitGroup
	wg.Go(func() { // client to server
		defer srv.Close()
		for {
			typ, payload, err := readPacket(proxy)
			if err != nil {
				return
			}
			d := decoder{b: payload}
			id := d.uint32()
			if typ == fxpExtended && d.string() == "check-file-name" {
				name, algo := d.string(), d.string()
				used := algo
				if algo != "sha256" && algo != "sha1" {
					used = "sha1"
				}
				out := buffer{0, 0, 0, 0, fxpStatus}.uint32(id).uint32(fxNoSuchFile).string("missing").string("")
				if sum, err := hashFile(name, vfs.HashAlgo(used)); err == nil {
					out = append(buffer{0, 0, 0, 0, fxpExtendedReply}.uint32(id).string(used), sum...)
				}
				if write(frame(out)) != nil {
					return
				}
				continue
			}
			if _, err := srv.Write(frame(append(buffer{0, 0, 0, 0, typ}, payload...))); err != nil {
				return
			}
		}
	})
	wg.Go(func() { // server to client
		defer proxy.Close()
		for {
			typ, payload, err := readPacket(srv)
			if err != nil {
				return
			}
			if typ == fxpVersion {
				payload = buffer(payload).string("check-file").string("1")
			}
			if write(frame(append(buffer{0, 0, 0, 0, typ}, payload...))) != nil {
				return
			}
		}
	})
	return &closeFunc{ReadWriteCloser: client, wait: wg.Wait}, nil
}

func hashFile(name string, algo vfs.HashAlgo) ([]byte, error) {
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	h, err := vfs.NewHash(algo)
	if err != nil {
		return nil, err
	}
	h.Write(data)
	return h.Sum(nil), nil
}

type closeFunc struct {
	io.ReadWriteCloser
	wait func()
}

func (c *closeFunc) Close() error {
	err := c.ReadWriteCloser.Close()
	c.wait()
	return err
}

func TestVFSCheckFile(t *testing.T) {
	vfstest.Run(t, vfstest.Options{
		New: func(t *testing.T) (vfs.FS, string) {
			return newTestFS(t, &checkFileConn{}), vfs.LocalPath(t.TempDir())
		},
		NoInvalidUTF8: runtime.GOOS == "darwin",
	})
}

// stallConn's server answers the version handshake and then never responds.
type stallConn struct{}

func (stallConn) session(context.Context) (io.ReadWriteCloser, error) {
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, _, err := readPacket(server); err != nil {
			return
		}
		server.Write(frame(buffer{0, 0, 0, 0, fxpVersion}.uint32(3))) //nolint:errcheck // the test fails if this does
		io.Copy(io.Discard, server)                                   //nolint:errcheck // until the client closes
	}()
	return &closeWait{ReadWriteCloser: client, done: done}, nil
}

func (stallConn) server() string { return "stall" }
func (stallConn) release()       {}

func TestCancelStalledRequest(t *testing.T) {
	fsys, err := newFS(t.Context(), stallConn{}, "stall", "/")
	if err != nil {
		t.Fatal(err)
	}
	defer fsys.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = fsys.Stat(ctx, "/x")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("returned after %v", d)
	}
}

// dropConn's sessions can be cut, as a dropped connection would.
type dropConn struct {
	pipeConn
	mu   sync.Mutex
	open []io.Closer
}

func (d *dropConn) session(ctx context.Context) (io.ReadWriteCloser, error) {
	rw, err := d.pipeConn.session(ctx)
	if err == nil {
		d.mu.Lock()
		d.open = append(d.open, rw)
		d.mu.Unlock()
	}
	return rw, err
}

func (d *dropConn) drop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.open {
		c.Close()
	}
	d.open = nil
}

func TestSessionDrop(t *testing.T) {
	conn := &dropConn{}
	fsys := newTestFS(t, conn)
	ctx := t.Context()
	dir := vfs.LocalPath(t.TempDir())
	p := vfs.Join(dir, "f")
	w, err := fsys.Create(ctx, p, vfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(make([]byte, 1<<20)); err != nil {
		t.Fatal(err)
	}
	conn.drop()
	// The open writer fails with a retryable error and leaves nothing behind once the
	// session is back.
	if err := w.Close(); !vfs.IsRetryable(err) {
		t.Errorf("close after drop: %v, want a retryable error", err)
	}
	if _, err := fsys.Stat(ctx, dir); err != nil {
		t.Fatalf("stat after reconnect: %v", err)
	}
	if conn.sessions != 2 {
		t.Errorf("sessions = %d, want 2", conn.sessions)
	}
	// Reads in progress fail the same way.
	if err := os.WriteFile(vfs.Join(dir, "g"), make([]byte, 8<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := fsys.Open(ctx, vfs.Join(dir, "g"), vfs.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	conn.drop()
	_, err = io.Copy(io.Discard, r)
	if !vfs.IsRetryable(err) {
		t.Errorf("read after drop: %v, want a retryable error", err)
	}
}
