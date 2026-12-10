package sftp

import (
	"bytes"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
	"samuelks.com/switchyard/internal/vfs/vfstest"
)

// TestRealSSHD runs the conformance suite against OpenSSH's sshd, started unprivileged
// on a loopback port. It runs when SWITCHYARD_TEST_SSHD is set and sshd is installed.
func TestRealSSHD(t *testing.T) {
	if os.Getenv("SWITCHYARD_TEST_SSHD") == "" {
		t.Skip("set SWITCHYARD_TEST_SSHD=1 to test against sshd")
	}
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		sshd = "/usr/sbin/sshd"
		if _, err := os.Stat(sshd); err != nil {
			t.Skip("sshd not found")
		}
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	home := t.TempDir()
	writePEM := func(path string) ssh.PublicKey {
		priv := newKey(t)
		block, err := ssh.MarshalPrivateKey(priv, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
		pub, err := ssh.NewPublicKey(priv.Public())
		if err != nil {
			t.Fatal(err)
		}
		return pub
	}
	hostKey := writePEM(filepath.Join(dir, "host_key"))
	userKey := writePEM(filepath.Join(home, ".ssh", "id_ed25519"))
	if err := os.WriteFile(filepath.Join(dir, "authorized_keys"), ssh.MarshalAuthorizedKey(userKey), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	cfg := fmt.Sprintf(`Port %d
ListenAddress 127.0.0.1
HostKey %s
AuthorizedKeysFile %s
PidFile %s
UsePAM no
StrictModes no
PasswordAuthentication no
KbdInteractiveAuthentication no
Subsystem sftp internal-sftp
`, port, filepath.Join(dir, "host_key"), filepath.Join(dir, "authorized_keys"), filepath.Join(dir, "sshd.pid"))
	if err := os.WriteFile(filepath.Join(dir, "sshd_config"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	cmd := exec.Command(sshd, "-D", "-e", "-f", filepath.Join(dir, "sshd_config")) //nolint:gosec // test binary
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Skipf("starting sshd: %v", err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill() //nolint:errcheck // it may have exited
		cmd.Wait()         //nolint:errcheck // killed
	})
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.Dial("tcp", addr)
		if err == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Skipf("sshd didn't start: %s", log.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	known := knownhosts.Line([]string{knownhosts.Normalize(addr)}, hostKey) + "\n"
	if err := os.WriteFile(filepath.Join(home, ".ssh", "known_hosts"), []byte(known), 0o600); err != nil {
		t.Fatal(err)
	}
	factory := NewFactory(Options{Home: home, SystemDir: filepath.Join(home, "none"), LocalUser: u.Username, Getenv: func(string) string { return "" }})
	site := registry.SiteConfig{Name: "sshd", Scheme: "sftp", Host: "127.0.0.1", Port: port}
	vfstest.Run(t, vfstest.Options{
		New: func(t *testing.T) (vfs.FS, string) {
			fsys, err := factory(t.Context(), site, registry.NoPrompter{})
			if err != nil {
				t.Fatalf("%v\nsshd log:\n%s", err, log.String())
			}
			t.Cleanup(func() { fsys.Close() })
			return fsys, vfs.LocalPath(t.TempDir())
		},
		NoInvalidUTF8: runtime.GOOS == "darwin",
	})
}
