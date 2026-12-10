package sftp

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"testing"

	"github.com/pkg/sftp"

	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/vfstest"
)

// pipeConn serves each session with an in-process pkg/sftp server over a pipe.
type pipeConn struct {
	mu       sync.Mutex
	sessions int
	fail     error // when set, session fails with it
}

func (p *pipeConn) session(context.Context) (io.ReadWriteCloser, error) {
	p.mu.Lock()
	p.sessions++
	fail := p.fail
	p.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	client, server := net.Pipe()
	srv, err := sftp.NewServer(server)
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Serve() //nolint:errcheck // ends with an error when the client closes the pipe
		srv.Close()
	}()
	return &closeWait{ReadWriteCloser: client, done: done}, nil
}

func (p *pipeConn) server() string { return "pipe" }
func (p *pipeConn) release()       {}

// closeWait waits for the server to stop after closing the client's end.
type closeWait struct {
	io.ReadWriteCloser
	done chan struct{}
}

func (c *closeWait) Close() error {
	err := c.ReadWriteCloser.Close()
	<-c.done
	return err
}

// execConn runs an OpenSSH sftp-server binary per session.
type execConn struct{ path string }

func (e execConn) session(context.Context) (io.ReadWriteCloser, error) {
	cmd := exec.Command(e.path, "-e", "-l", "QUIET") //nolint:gosec // a test binary path
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &procRW{Reader: stdout, Writer: stdin, stdin: stdin, cmd: cmd}, nil
}

func (e execConn) server() string { return "exec" }
func (e execConn) release()       {}

type procRW struct {
	io.Reader
	io.Writer
	stdin io.Closer
	cmd   *exec.Cmd
	once  sync.Once
}

func (p *procRW) Close() error {
	p.once.Do(func() {
		p.stdin.Close()
		p.cmd.Process.Kill() //nolint:errcheck // it may have exited
		p.cmd.Wait()         //nolint:errcheck // killed
	})
	return nil
}

// sftpServerPath finds OpenSSH's sftp-server, or skips the test.
func sftpServerPath(t *testing.T) string {
	for _, p := range []string{"/usr/libexec/sftp-server", "/usr/lib/openssh/sftp-server", "/usr/lib/ssh/sftp-server", "/usr/libexec/openssh/sftp-server"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	t.Skip("OpenSSH sftp-server not found")
	return ""
}

func newTestFS(t *testing.T, conn connector) vfs.FS {
	t.Helper()
	fsys, err := newFS(t.Context(), conn, "test", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fsys.Close() })
	return fsys
}

func runVFSTest(t *testing.T, conn func() connector) {
	vfstest.Run(t, vfstest.Options{
		New: func(t *testing.T) (vfs.FS, string) {
			return newTestFS(t, conn()), vfs.LocalPath(t.TempDir())
		},
		NoInvalidUTF8: runtime.GOOS == "darwin",
	})
}

func TestVFSPkgServer(t *testing.T) {
	runVFSTest(t, func() connector { return &pipeConn{} })
}

func TestVFSOpenSSH(t *testing.T) {
	path := sftpServerPath(t)
	runVFSTest(t, func() connector { return execConn{path} })
}
