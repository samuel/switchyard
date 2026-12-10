//go:build unix

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/backend/sftp"
	"samuelks.com/switchyard/internal/backend/sftp/sftptest"
)

// sftpSite serves the harness an SFTP server whose files live in a temporary directory,
// with a client home holding ~/.ssh. It returns the server and the remote directory.
func (h *harness) sftpSite(opts sftptest.Options) (*sftptest.Server, string) {
	h.t.Helper()
	srv := sftptest.Start(h.t, opts)
	home := filepath.Join(h.dir, "home")
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		h.t.Fatal(err)
	}
	h.extra["sftp"] = sftp.NewFactory(sftp.Options{
		Secrets:   h.secrets,
		Home:      home,
		SystemDir: filepath.Join(home, "no-system"),
		LocalUser: "tester",
		Getenv:    func(string) string { return "" },
	})
	root := filepath.Join(h.dir, "remote")
	if err := os.Mkdir(root, 0o755); err != nil {
		h.t.Fatal(err)
	}
	return srv, filepath.ToSlash(root)
}

func (h *harness) trustHost(srv *sftptest.Server) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, "home", ".ssh", "known_hosts"), []byte(srv.KnownHostsLine()), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// Copy, resume, and sync between local files and an SFTP server, through the daemon.
func TestSFTPDaemon(t *testing.T) {
	h := newHarness(t)
	h.useDaemon()
	srv, root := h.sftpSite(sftptest.Options{Password: "pw"})
	h.trustHost(srv)
	uri := fmt.Sprintf("sftp://me@%s:%d%s", srv.Host, srv.Port, root)
	h.must(h.exec(t.Context(), "pw\n", false, "sites", "add", "web", uri, "--password"))
	r := h.must(h.exec(t.Context(), "", false, "--daemon=required", "sites", "test", "web"))
	if !strings.Contains(r.stdout, "web: ok") {
		t.Errorf("sites test: %q", r.stdout)
	}

	h.files("up/a=one", "up/sub/b=two")
	h.must(h.exec(t.Context(), "", false, "--daemon=required", "cp", "-r", h.local("up"), "web:"))
	if b, err := os.ReadFile(filepath.Join(root, "up", "sub", "b")); err != nil || string(b) != "two" {
		t.Fatalf("uploaded b: %q, %v", b, err)
	}
	h.must(h.exec(t.Context(), "", false, "--daemon=required", "cp", "web:up/a", h.local("down")))
	if got := h.readLocal("down"); got != "one" {
		t.Errorf("downloaded %q", got)
	}

	// Sync: a changed file is copied, a removed one deleted with --mirror.
	h.files("up/a=one more")
	if err := os.Remove(h.local("up/sub/b")); err != nil {
		t.Fatal(err)
	}
	h.must(h.exec(t.Context(), "", false, "--daemon=required", "sync", "--mirror", "--permanent", h.local("up"), "web:up"))
	if b, err := os.ReadFile(filepath.Join(root, "up", "a")); err != nil || string(b) != "one more" {
		t.Errorf("synced a: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(root, "up", "sub", "b")); !os.IsNotExist(err) {
		t.Errorf("mirror left b: %v", err)
	}

	// Resume: stop the daemon mid-copy, then finish from the partial file.
	data := strings.Repeat("x", 2<<20)
	h.memFiles("big=" + data)
	h.latency.Store(int64(20 * time.Millisecond))
	r = h.must(h.exec(t.Context(), "", false, "--daemon=required", "cp", "--detach", "m:/big", "web:"))
	id := strings.TrimSpace(r.stdout)
	// The backend writes to a hidden temporary file, renamed when the stream stops.
	deadline := time.Now().Add(10 * time.Second)
	for {
		tmp, _ := filepath.Glob(filepath.Join(root, ".switchyard-*.tmp"))
		if len(tmp) > 0 {
			if fi, err := os.Stat(tmp[0]); err == nil && fi.Size() > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("copy didn't start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	partial := filepath.Join(root, "big.switchyard-partial")
	h.must(h.exec(t.Context(), "", false, "daemon", "stop", "--jobs", "interrupt"))
	if fi, err := os.Stat(partial); err != nil || fi.Size() == 0 || fi.Size() >= int64(len(data)) {
		t.Fatalf("partial after stop: %v", err)
	}
	h.latency.Store(0)
	h.must(h.exec(t.Context(), "", false, "--daemon=required", "queue", "resume", id))
	if b, err := os.ReadFile(filepath.Join(root, "big")); err != nil || string(b) != data {
		t.Errorf("resumed copy has %d bytes, %v", len(b), err)
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Errorf("partial left: %v", err)
	}
}

// An unknown host key is asked on the terminal of an interactive command, through the
// daemon; without --interactive the command fails and says how to answer.
func TestSFTPHostKeyPrompt(t *testing.T) {
	h := newHarness(t)
	h.useDaemon()
	srv, root := h.sftpSite(sftptest.Options{Password: "s3cret"}) // what the harness's terminal types
	h.writeConfig(fmt.Sprintf("[sites.web]\ntype = \"sftp\"\nhost = %q\nport = %d\nuser = \"me\"\npath = %q\n", srv.Host, srv.Port, root))
	if err := os.WriteFile(filepath.Join(root, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.must(h.exec(t.Context(), "", false, "daemon", "start"))

	r := h.exec(t.Context(), "", false, "--daemon=required", "ls", "web:")
	if r.code != exitFailure || !strings.Contains(r.stderr, "--interactive") {
		t.Errorf("non-interactive: %+v", r)
	}
	r = h.must(h.exec(t.Context(), "yes\n", true, "--interactive", "--daemon=required", "ls", "web:"))
	if r.stdout != "f\n" || !strings.Contains(r.stderr, "Unknown host key") {
		t.Errorf("interactive: %+v", r)
	}
	b, err := os.ReadFile(filepath.Join(h.dir, "home", ".ssh", "known_hosts"))
	if err != nil || !strings.Contains(string(b), srv.KnownHostsLine()[strings.Index(srv.KnownHostsLine(), " ")+1:]) {
		t.Errorf("known_hosts: %q, %v", b, err)
	}
}
