package sftp

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"

	"samuelks.com/switchyard/internal/backend/sftp/sftptest"
	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
	"samuelks.com/switchyard/internal/vfs/vfstest"
)

// prompter answers prompts with answer and records them.
type prompter struct {
	mu     sync.Mutex
	asked  []registry.Prompt
	answer func(q registry.Prompt) (registry.Answer, error)
}

func (p *prompter) Prompt(_ context.Context, q registry.Prompt) (registry.Answer, error) {
	p.mu.Lock()
	p.asked = append(p.asked, q)
	answer := p.answer
	p.mu.Unlock()
	if answer == nil {
		return registry.Answer{}, registry.ErrNoAnswer
	}
	return answer(q)
}

func (p *prompter) keys() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, q := range p.asked {
		out = append(out, q.Key)
	}
	return out
}

// testEnv is a server and a client home directory.
type testEnv struct {
	t       *testing.T
	srv     *sftptest.Server
	home    string
	secrets *secret.Memory
	env     map[string]string
	factory registry.Factory
}

func newEnv(t *testing.T, opts sftptest.Options) *testEnv {
	e := &testEnv{t: t, srv: sftptest.Start(t, opts), home: t.TempDir(), secrets: &secret.Memory{}, env: map[string]string{}}
	e.write(".ssh/known_hosts", e.srv.KnownHostsLine())
	return e
}

func (e *testEnv) write(name, data string) string {
	e.t.Helper()
	p := filepath.Join(e.home, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *testEnv) setSecret(v string) {
	e.t.Helper()
	if err := e.secrets.Set(secret.SiteRef("web"), secret.New(v)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *testEnv) site() registry.SiteConfig {
	return registry.SiteConfig{Name: "web", Scheme: "sftp", Host: e.srv.Host, Port: e.srv.Port, User: "me"}
}

func (e *testEnv) open(cfg registry.SiteConfig, p registry.Prompter) (vfs.FS, error) {
	if e.factory == nil {
		e.factory = NewFactory(Options{
			Secrets:   e.secrets,
			Home:      e.home,
			SystemDir: filepath.Join(e.home, "no-system"),
			LocalUser: "tester",
			Getenv:    func(k string) string { return e.env[k] },
		})
	}
	fsys, err := e.factory(e.t.Context(), cfg, p)
	if err == nil {
		e.t.Cleanup(func() { fsys.Close() })
	}
	return fsys, err
}

func (e *testEnv) mustOpen(cfg registry.SiteConfig, p registry.Prompter) vfs.FS {
	e.t.Helper()
	fsys, err := e.open(cfg, p)
	if err != nil {
		e.t.Fatal(err)
	}
	return fsys
}

func TestVFSOverSSH(t *testing.T) {
	vfstest.Run(t, vfstest.Options{
		New: func(t *testing.T) (vfs.FS, string) {
			e := newEnv(t, sftptest.Options{Password: "pw"})
			e.setSecret("pw")
			return e.mustOpen(e.site(), nil), vfs.LocalPath(t.TempDir())
		},
		NoInvalidUTF8: runtime.GOOS == "darwin",
	})
}

func TestPasswordPrompt(t *testing.T) {
	e := newEnv(t, sftptest.Options{Password: "pw"})
	tries := 0
	p := &prompter{answer: func(registry.Prompt) (registry.Answer, error) {
		tries++
		if tries == 1 {
			return registry.Answer{Secret: secret.New("wrong")}, nil
		}
		return registry.Answer{Secret: secret.New("pw")}, nil
	}}
	e.mustOpen(e.site(), p)
	// Keyboard-interactive is tried first, then the password method.
	if got := p.keys(); len(got) != 2 || got[0] != PromptChallenge || got[1] != PromptPassword {
		t.Errorf("prompts = %v, want a challenge, then a password prompt", got)
	}
	// A second instance shares the connection, and a reconnect reuses the password.
	f2 := e.mustOpen(e.site(), p)
	e.srv.Drop()
	if err := statRetry(t, f2, "/"); err != nil {
		t.Fatal(err)
	}
	if got := p.keys(); len(got) != 2 {
		t.Errorf("prompted again: %v", got)
	}
	if n := e.srv.Logins(); n != 2 {
		t.Errorf("logins = %d, want 2 (one per connection)", n)
	}
}

// statRetry stats p until it works, allowing the one failure a dropped connection
// causes.
func statRetry(t *testing.T, fsys vfs.FS, p string) error {
	t.Helper()
	var failures int
	for {
		_, err := fsys.Stat(t.Context(), p)
		if err == nil || !errors.Is(err, vfs.ErrConnection) {
			return err
		}
		if failures++; failures > 1 {
			return err
		}
	}
}

func TestPasswordKeychain(t *testing.T) {
	e := newEnv(t, sftptest.Options{Password: "pw"})
	e.setSecret("pw")
	p := &prompter{}
	e.mustOpen(e.site(), p)
	if got := p.keys(); len(got) != 0 {
		t.Errorf("prompts = %v", got)
	}
}

func TestPasswordNoAnswer(t *testing.T) {
	e := newEnv(t, sftptest.Options{Password: "pw"})
	_, err := e.open(e.site(), &prompter{})
	if !errors.Is(err, registry.ErrNoAnswer) {
		t.Fatalf("err = %v, want ErrNoAnswer", err)
	}
	e.setSecret("bad")
	_, err = e.open(e.site(), registry.NoPrompter{})
	if !errors.Is(err, registry.ErrNoAnswer) {
		t.Fatalf("with a wrong stored password: err = %v, want ErrNoAnswer", err)
	}
}

func TestWrongPassword(t *testing.T) {
	e := newEnv(t, sftptest.Options{Password: "pw"})
	p := &prompter{answer: func(registry.Prompt) (registry.Answer, error) {
		return registry.Answer{Secret: secret.New("wrong")}, nil
	}}
	_, err := e.open(e.site(), p)
	if !errors.Is(err, vfs.ErrAuth) || vfs.IsRetryable(err) {
		t.Fatalf("err = %v, want ErrAuth", err)
	}
}

func TestKeyboardInteractive(t *testing.T) {
	e := newEnv(t, sftptest.Options{Password: "pw", NoPasswordMethod: true})
	p := &prompter{answer: func(q registry.Prompt) (registry.Answer, error) {
		if q.Kind != registry.PromptSecret || !strings.HasPrefix(q.Title, "Password (me@") {
			t.Errorf("prompt = %+v", q)
		}
		return registry.Answer{Secret: secret.New("pw")}, nil
	}}
	e.mustOpen(e.site(), p)
	if got := p.keys(); len(got) != 1 || got[0] != PromptChallenge {
		t.Errorf("prompts = %v", got)
	}
	// The stored password answers a password question.
	e2 := newEnv(t, sftptest.Options{Password: "pw", NoPasswordMethod: true})
	e2.setSecret("pw")
	p2 := &prompter{}
	e2.mustOpen(e2.site(), p2)
	if got := p2.keys(); len(got) != 0 {
		t.Errorf("prompts with a stored password = %v", got)
	}
}

// writeKey writes signer's private key to path, encrypted when pass is set, with a .pub
// file beside it.
func writeKey(t *testing.T, path string, priv ed25519.PrivateKey, pass string) ssh.PublicKey {
	t.Helper()
	var block *pem.Block
	var err error
	if pass != "" {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(pass))
	} else {
		block, err = ssh.MarshalPrivateKey(priv, "")
	}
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
	if err := os.WriteFile(path+".pub", ssh.MarshalAuthorizedKey(pub), 0o600); err != nil {
		t.Fatal(err)
	}
	return pub
}

func newKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

func TestKeyFile(t *testing.T) {
	home := t.TempDir()
	pub := writeKey(t, filepath.Join(home, ".ssh", "id_ed25519"), newKey(t), "")
	e := newEnv(t, sftptest.Options{AuthorizedKeys: []ssh.PublicKey{pub}})
	e.home = home
	e.write(".ssh/known_hosts", e.srv.KnownHostsLine())
	p := &prompter{}
	e.mustOpen(e.site(), p)
	if got := p.keys(); len(got) != 0 {
		t.Errorf("prompts = %v", got)
	}
}

func TestEncryptedKey(t *testing.T) {
	e := newEnv(t, sftptest.Options{})
	accepted := writeKey(t, filepath.Join(e.home, "keys", "accepted"), newKey(t), "secret")
	writeKey(t, filepath.Join(e.home, "keys", "other"), newKey(t), "other")
	e2 := newEnv(t, sftptest.Options{AuthorizedKeys: []ssh.PublicKey{accepted}})
	e2.home = e.home
	e2.write(".ssh/known_hosts", e2.srv.KnownHostsLine())
	// Only the key the server accepts is decrypted.
	e2.write(".ssh/config", "Host *\n  IdentityFile ~/keys/other\n  IdentityFile ~/keys/accepted\n")
	p := &prompter{answer: func(q registry.Prompt) (registry.Answer, error) {
		if !strings.HasSuffix(q.Title, "accepted") {
			t.Errorf("asked %q", q.Title)
		}
		return registry.Answer{Secret: secret.New("secret")}, nil
	}}
	e2.mustOpen(e2.site(), p)
	if got := p.keys(); len(got) != 1 || got[0] != PromptPassphrase {
		t.Errorf("prompts = %v", got)
	}
	// The site's stored secret is tried as the passphrase.
	e2.factory = nil
	e2.setSecret("secret")
	p2 := &prompter{}
	e2.mustOpen(e2.site(), p2)
	if got := p2.keys(); len(got) != 0 {
		t.Errorf("prompts with a stored passphrase = %v", got)
	}
}

func TestAgent(t *testing.T) {
	priv := newKey(t)
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, sftptest.Options{AuthorizedKeys: []ssh.PublicKey{pub}})
	keyring := agent.NewKeyring()
	if err := keyring.Add(agent.AddedKey{PrivateKey: priv}); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(shortTemp(t), "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				agent.ServeAgent(keyring, c) //nolint:errcheck // ends when the client disconnects
				c.Close()
			})
		}
	})
	t.Cleanup(func() {
		ln.Close()
		wg.Wait()
	})
	e.env["SSH_AUTH_SOCK"] = sock
	p := &prompter{}
	e.mustOpen(e.site(), p)
	if got := p.keys(); len(got) != 0 {
		t.Errorf("prompts = %v", got)
	}
}

// shortTemp returns a temporary directory with a path short enough for a Unix socket.
func shortTemp(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sy")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestUnknownHostKey(t *testing.T) {
	e := newEnv(t, sftptest.Options{Password: "pw"})
	e.setSecret("pw")
	known := filepath.Join(e.home, ".ssh", "known_hosts")
	os.Remove(known)

	_, err := e.open(e.site(), &prompter{})
	if !errors.Is(err, registry.ErrNoAnswer) || !strings.Contains(err.Error(), "SHA256:") {
		t.Fatalf("no answer: err = %v, want ErrNoAnswer with the fingerprint", err)
	}
	no := &prompter{answer: func(registry.Prompt) (registry.Answer, error) { return registry.Answer{}, nil }}
	if _, err := e.open(e.site(), no); !errors.Is(err, vfs.ErrAuth) {
		t.Fatalf("refused: err = %v, want ErrAuth", err)
	}
	if _, err := os.Stat(known); err == nil {
		t.Error("known_hosts written for a refused key")
	}

	yes := &prompter{answer: func(q registry.Prompt) (registry.Answer, error) {
		if q.Key != PromptHostKey || !strings.Contains(q.Message, ssh.FingerprintSHA256(e.srv.HostKey.PublicKey())) {
			t.Errorf("prompt = %+v", q)
		}
		return registry.Answer{Yes: true}, nil
	}}
	e.mustOpen(e.site(), yes)
	data, err := os.ReadFile(known)
	if err != nil || string(data) != e.srv.KnownHostsLine() {
		t.Errorf("known_hosts = %q, %v; want %q", data, err, e.srv.KnownHostsLine())
	}
	// A new factory reads the saved key.
	e.factory = nil
	e.mustOpen(e.site(), &prompter{})
}

func TestChangedHostKey(t *testing.T) {
	e := newEnv(t, sftptest.Options{Password: "pw"})
	e.setSecret("pw")
	other := sftptest.NewSigner(t)
	line := knownhosts.Line([]string{knownhosts.Normalize(e.srv.Addr)}, other.PublicKey()) + "\n"
	known := e.write(".ssh/known_hosts", line)

	no := &prompter{answer: func(registry.Prompt) (registry.Answer, error) { return registry.Answer{}, nil }}
	if _, err := e.open(e.site(), no); !errors.Is(err, vfs.ErrAuth) {
		t.Fatalf("refused: err = %v, want ErrAuth", err)
	}
	if got := no.keys(); len(got) != 1 || got[0] != PromptHostKeyChanged {
		t.Errorf("prompts = %v", got)
	}
	yes := &prompter{answer: func(registry.Prompt) (registry.Answer, error) { return registry.Answer{Yes: true}, nil }}
	e.mustOpen(e.site(), yes)
	if data, _ := os.ReadFile(known); string(data) != line {
		t.Errorf("known_hosts changed to %q", data)
	}
}

func TestStrictHostKeyChecking(t *testing.T) {
	e := newEnv(t, sftptest.Options{Password: "pw"})
	e.setSecret("pw")
	known := filepath.Join(e.home, ".ssh", "known_hosts")
	os.Remove(known)
	e.write(".ssh/config", "Host *\n  StrictHostKeyChecking yes\n")
	p := &prompter{}
	if _, err := e.open(e.site(), p); !errors.Is(err, vfs.ErrAuth) {
		t.Fatalf("yes: err = %v, want ErrAuth", err)
	}
	e.write(".ssh/config", "Host *\n  StrictHostKeyChecking accept-new\n")
	e.factory = nil
	e.mustOpen(e.site(), p)
	if got := p.keys(); len(got) != 0 {
		t.Errorf("prompts = %v", got)
	}
	if _, err := os.Stat(known); err != nil {
		t.Errorf("accept-new didn't save the key: %v", err)
	}
}

func TestSSHConfigAlias(t *testing.T) {
	e := newEnv(t, sftptest.Options{Password: "pw"})
	e.setSecret("pw")
	e.write(".ssh/config", "Host box\n  HostName "+e.srv.Host+"\n  Port "+strconv.Itoa(e.srv.Port)+"\n  User deploy\n")
	fsys := e.mustOpen(registry.SiteConfig{Name: "web", Scheme: "sftp", Host: "box"}, nil)
	if got, want := fsys.Info().Name, "deploy@"+e.srv.Host+":"+strconv.Itoa(e.srv.Port); got != want {
		t.Errorf("Name = %q, want %q", got, want)
	}
}

func TestProxyJump(t *testing.T) {
	jump := newEnv(t, sftptest.Options{Password: "jumppw"})
	e := newEnv(t, sftptest.Options{Password: "pw"})
	e.setSecret("pw")
	e.write(".ssh/known_hosts", e.srv.KnownHostsLine()+jump.srv.KnownHostsLine())
	e.write(".ssh/config", "Host jumpbox\n  HostName "+jump.srv.Host+"\n  Port "+strconv.Itoa(jump.srv.Port)+"\n")
	p := &prompter{answer: func(q registry.Prompt) (registry.Answer, error) {
		// The site's stored password is not for the jump host.
		if !strings.Contains(q.Title, strconv.Itoa(jump.srv.Port)) {
			t.Errorf("prompt for the target: %+v", q)
		}
		return registry.Answer{Secret: secret.New("jumppw")}, nil
	}}
	cfg := e.site()
	cfg.Options = map[string]string{optProxyJump: "jumpbox"}
	fsys := e.mustOpen(cfg, p)
	if _, err := fsys.Stat(t.Context(), "/"); err != nil {
		t.Fatal(err)
	}
	if jump.srv.Logins() != 1 || e.srv.Logins() != 1 {
		t.Errorf("logins: jump %d, target %d", jump.srv.Logins(), e.srv.Logins())
	}
}

func TestReconnectBackoff(t *testing.T) {
	e := newEnv(t, sftptest.Options{Password: "pw"})
	e.setSecret("pw")
	fsys := e.mustOpen(e.site(), nil)
	e.srv.Close()
	start := time.Now()
	err := statRetry(t, fsys, "/")
	if !errors.Is(err, vfs.ErrConnection) || !vfs.IsRetryable(err) {
		t.Fatalf("err = %v, want a retryable connection error", err)
	}
	// Within the backoff period, attempts fail at once.
	_, err = fsys.Stat(t.Context(), "/")
	if !errors.Is(err, vfs.ErrConnection) || !strings.Contains(err.Error(), "retrying in") {
		t.Errorf("second attempt: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}

func TestUnknownOption(t *testing.T) {
	e := newEnv(t, sftptest.Options{Password: "pw"})
	cfg := e.site()
	cfg.Options = map[string]string{"bogus": "1"}
	if _, err := e.open(cfg, nil); !errors.Is(err, vfs.ErrInvalid) {
		t.Errorf("err = %v, want ErrInvalid", err)
	}
}
