package sftp

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"

	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// Prompt keys, so frontends can recognize the questions.
const (
	PromptHostKey        = "sftp.hostkey"         // confirm an unknown host key
	PromptHostKeyChanged = "sftp.hostkey-changed" // confirm a host key that differs from known_hosts
	PromptPassword       = "sftp.password"        // a password
	PromptPassphrase     = "sftp.passphrase"      // a private key's passphrase
	PromptChallenge      = "sftp.challenge"       // a keyboard-interactive question
)

// sshConn is a connection to the server, possibly through jump hosts.
type sshConn struct {
	client  *ssh.Client
	closers []io.Closer // jump host clients and proxy commands, closed after client
	done    chan struct{}
	wg      sync.WaitGroup
	once    sync.Once
}

func newSSHConn(client *ssh.Client, closers []io.Closer, t *target) *sshConn {
	sc := &sshConn{client: client, closers: closers, done: make(chan struct{})}
	sc.wg.Go(func() {
		client.Wait() //nolint:errcheck // any end of the connection is handled the same way
		close(sc.done)
	})
	sc.wg.Go(func() { sc.keepalive(t.aliveInterval, t.aliveCount) })
	return sc
}

func (sc *sshConn) alive() bool {
	select {
	case <-sc.done:
		return false
	default:
		return true
	}
}

func (sc *sshConn) close() {
	sc.once.Do(func() {
		sc.client.Close()
		for _, v := range slices.Backward(sc.closers) {
			v.Close()
		}
		sc.wg.Wait()
	})
}

// keepalive closes the connection when the server stops answering, so requests waiting
// on a dead connection fail instead of hanging.
func (sc *sshConn) keepalive(interval time.Duration, count int) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	missed := 0
	for {
		select {
		case <-sc.done:
			return
		case <-tick.C:
		}
		res := make(chan error, 1)
		go func() {
			_, _, err := sc.client.SendRequest("keepalive@openssh.com", true, nil)
			res <- err
		}()
		select {
		case <-sc.done:
			return
		case err := <-res:
			if err != nil {
				sc.client.Close()
				return
			}
			missed = 0
		case <-time.After(interval):
			if missed++; missed >= count {
				slog.Debug("sftp: server stopped answering keepalives; closing the connection")
				sc.client.Close()
				return
			}
		}
	}
}

// sftp opens an SFTP session.
func (sc *sshConn) sftp() (io.ReadWriteCloser, error) {
	s, err := sc.client.NewSession()
	if err != nil {
		return nil, err
	}
	stdin, err := s.StdinPipe()
	if err == nil {
		var stdout io.Reader
		if stdout, err = s.StdoutPipe(); err == nil {
			if err = s.RequestSubsystem("sftp"); err == nil {
				return &sessionRW{Reader: stdout, Writer: stdin, s: s}, nil
			}
		}
	}
	s.Close()
	return nil, err
}

type sessionRW struct {
	io.Reader
	io.Writer
	s *ssh.Session
}

func (r *sessionRW) Close() error { return r.s.Close() }

// dial connects to the endpoint's target through its jump hosts or proxy command.
func (ep *endpoint) dial(ctx context.Context, p registry.Prompter) (*sshConn, error) {
	t := ep.t
	hops := append(append([]*target(nil), t.jumps...), t)
	var closers []io.Closer
	var client *ssh.Client
	fail := func(err error) (*sshConn, error) {
		if client != nil {
			client.Close()
		}
		for _, closer := range slices.Backward(closers) {
			closer.Close()
		}
		return nil, err
	}
	for i, h := range hops {
		var nc net.Conn
		var err error
		switch {
		case i > 0:
			nc, err = client.DialContext(ctx, "tcp", h.addr())
		case t.proxyCommand != "":
			nc, err = startProxy(ctx, ep.f.opts.Shell, expandProxy(t.proxyCommand, t))
		default:
			dctx, cancel := context.WithTimeout(ctx, h.connectTimeout)
			nc, err = ep.f.opts.Dial(dctx, "tcp", h.addr())
			cancel()
		}
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				err = cerr
			}
			return fail(vfs.Mark(fmt.Errorf("connect to %s: %w", h.addr(), err), vfs.ErrConnection))
		}
		next, err := ep.handshake(ctx, h, nc, p, i == len(hops)-1)
		if err != nil {
			nc.Close()
			return fail(err)
		}
		if client != nil {
			closers = append(closers, client)
		}
		client = next
	}
	return newSSHConn(client, closers, t), nil
}

// handshake runs the SSH handshake and authentication with h over nc.
func (ep *endpoint) handshake(ctx context.Context, h *target, nc net.Conn, p registry.Prompter, final bool) (*ssh.Client, error) {
	a := &auth{ep: ep, t: h, ctx: ctx, p: p, final: final}
	defer a.closeAgent()
	cfg := &ssh.ClientConfig{
		User:              h.user,
		Auth:              a.methods(),
		HostKeyCallback:   a.hostKey,
		HostKeyAlgorithms: ep.f.knownAlgorithms(h),
	}
	nc.SetDeadline(time.Now().Add(h.connectTimeout)) //nolint:errcheck // not every conn has deadlines
	stop := context.AfterFunc(ctx, func() { nc.Close() })
	c, chans, reqs, err := ssh.NewClientConn(nc, h.addr(), cfg)
	if !stop() && err == nil {
		c.Close()
		err = ctx.Err()
	}
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		return nil, a.classify(err)
	}
	nc.SetDeadline(time.Time{}) //nolint:errcheck // not every conn has deadlines
	a.remember()
	return ssh.NewClient(c, chans, reqs), nil
}

// credentials are what worked for one hop, kept for reconnecting without asking again.
type credentials struct {
	password secret.Value
	keys     map[string]ssh.Signer // decrypted private keys by file
}

// auth answers the server's authentication methods and host key for one handshake.
type auth struct {
	ep    *endpoint
	t     *target
	ctx   context.Context
	p     registry.Prompter
	final bool // the site's own server, not a jump host: keychain secrets apply

	agentConn  net.Conn
	candidates []secret.Value // passwords to try before asking
	loaded     bool
	lastPass   secret.Value
	promptErr  error // a question that got no answer
	hostKeyErr error // a host key that was refused
}

func (a *auth) methods() []ssh.AuthMethod {
	return []ssh.AuthMethod{
		ssh.PublicKeysCallback(a.signers),
		ssh.KeyboardInteractive(a.challenge),
		ssh.RetryableAuthMethod(ssh.PasswordCallback(a.password), 3),
	}
}

func (a *auth) creds() *credentials {
	a.ep.mu.Lock()
	defer a.ep.mu.Unlock()
	key := a.t.display()
	c := a.ep.creds[key]
	if c == nil {
		c = &credentials{keys: make(map[string]ssh.Signer)}
		a.ep.creds[key] = c
	}
	return c
}

// keychain returns the site's stored secret, if any.
func (a *auth) keychain() (secret.Value, bool) {
	if !a.final || a.ep.site == "" || a.ep.f.opts.Secrets == nil {
		return secret.Value{}, false
	}
	v, err := a.ep.f.opts.Secrets.Get(secret.SiteRef(a.ep.site))
	if err != nil {
		if !errors.Is(err, secret.ErrNotFound) {
			slog.Warn("sftp: reading the stored secret", "site", a.ep.site, "err", err)
		}
		return secret.Value{}, false
	}
	return v, true
}

// classify turns a failed handshake into an error for the user.
func (a *auth) classify(err error) error {
	switch {
	case a.hostKeyErr != nil:
		return a.hostKeyErr
	case a.promptErr != nil:
		return a.promptErr
	case strings.Contains(err.Error(), "unable to authenticate"):
		return vfs.Mark(fmt.Errorf("%s: %w", a.t.display(), err), vfs.ErrAuth)
	}
	return vfs.Mark(fmt.Errorf("%s: %w", a.t.display(), err), vfs.ErrConnection)
}

func (a *auth) ask(q registry.Prompt) (registry.Answer, error) {
	ans, err := a.p.Prompt(a.ctx, q)
	if err != nil && a.promptErr == nil {
		a.promptErr = fmt.Errorf("%s: %s: %w", a.t.display(), strings.ToLower(q.Title), err)
	}
	return ans, err
}

// remember keeps the password that worked.
func (a *auth) remember() {
	if a.lastPass.IsZero() {
		return
	}
	c := a.creds()
	a.ep.mu.Lock()
	c.password = a.lastPass
	a.ep.mu.Unlock()
}

func (a *auth) closeAgent() {
	if a.agentConn != nil {
		a.agentConn.Close()
	}
}

// nextPassword returns the next stored password to try: the one that worked last time,
// then the keychain's.
func (a *auth) nextPassword() (secret.Value, bool) {
	if !a.loaded {
		a.loaded = true
		c := a.creds()
		a.ep.mu.Lock()
		remembered := c.password
		a.ep.mu.Unlock()
		if !remembered.IsZero() {
			a.candidates = append(a.candidates, remembered)
		}
		if v, ok := a.keychain(); ok && v.Reveal() != remembered.Reveal() {
			a.candidates = append(a.candidates, v)
		}
	}
	if len(a.candidates) == 0 {
		return secret.Value{}, false
	}
	v := a.candidates[0]
	a.candidates = a.candidates[1:]
	return v, true
}

func (a *auth) password() (string, error) {
	if v, ok := a.nextPassword(); ok {
		a.lastPass = v
		return v.Reveal(), nil
	}
	ans, err := a.ask(registry.Prompt{
		Key:   PromptPassword,
		Kind:  registry.PromptSecret,
		Title: "Password for " + a.t.display(),
	})
	if err != nil {
		return "", err
	}
	a.lastPass = ans.Secret
	return ans.Secret.Reveal(), nil
}

func (a *auth) challenge(name, instruction string, questions []string, echos []bool) ([]string, error) {
	answers := make([]string, len(questions))
	for i, q := range questions {
		passwordLike := !echos[i] && len(questions) == 1 && strings.Contains(strings.ToLower(q), "password")
		if passwordLike {
			if v, ok := a.nextPassword(); ok {
				a.lastPass = v
				answers[i] = v.Reveal()
				continue
			}
		}
		title := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(q), ":"))
		if title == "" {
			title = name
		}
		title += " (" + a.t.display() + ")"
		msg := strings.TrimSpace(instruction)
		kind := registry.PromptText
		if !echos[i] {
			kind = registry.PromptSecret
		}
		ans, err := a.ask(registry.Prompt{Key: PromptChallenge, Kind: kind, Title: title, Message: msg})
		if err != nil {
			return nil, err
		}
		if kind == registry.PromptSecret {
			answers[i] = ans.Secret.Reveal()
			if passwordLike {
				a.lastPass = ans.Secret
			}
		} else {
			answers[i] = ans.Text
		}
	}
	return answers, nil
}

// signers returns the agent's keys and the identity files' keys. Encrypted keys are
// decrypted only if the server would accept them.
func (a *auth) signers() ([]ssh.Signer, error) {
	type idKey struct {
		path string
		pub  ssh.PublicKey
		s    ssh.Signer // nil while encrypted
		data []byte
	}
	creds := a.creds()
	var ids []idKey
	for _, path := range a.t.identities {
		data, err := os.ReadFile(path)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				slog.Warn("sftp: reading identity file", "path", path, "err", err)
			}
			continue
		}
		a.ep.mu.Lock()
		cached := creds.keys[path]
		a.ep.mu.Unlock()
		if cached != nil {
			ids = append(ids, idKey{path: path, pub: cached.PublicKey(), s: cached})
			continue
		}
		s, err := ssh.ParsePrivateKey(data)
		if err == nil {
			ids = append(ids, idKey{path: path, pub: s.PublicKey(), s: s})
			continue
		}
		pm, ok := errors.AsType[*ssh.PassphraseMissingError](err)
		if !ok {
			slog.Warn("sftp: parsing identity file", "path", path, "err", err)
			continue
		}
		pub := pm.PublicKey
		if pub == nil {
			if b, err := os.ReadFile(path + ".pub"); err == nil {
				pub, _, _, _, _ = ssh.ParseAuthorizedKey(b)
			}
		}
		if pub == nil {
			slog.Info("sftp: skipping encrypted key without a public key", "path", path)
			continue
		}
		ids = append(ids, idKey{path: path, pub: pub, data: data})
	}

	var out []ssh.Signer
	seen := make(map[string]bool)
	if a.t.agent != "" {
		conn, err := net.Dial("unix", a.t.agent)
		if err != nil {
			slog.Debug("sftp: ssh-agent unavailable", "socket", a.t.agent, "err", err)
		} else {
			a.agentConn = conn
			agentKeys, err := agent.NewClient(conn).Signers()
			if err != nil {
				slog.Debug("sftp: listing ssh-agent keys", "err", err)
			}
			for _, s := range agentKeys {
				k := string(s.PublicKey().Marshal())
				if a.t.identitiesOnly && !containsKey(ids, k, func(i idKey) ssh.PublicKey { return i.pub }) {
					continue
				}
				seen[k] = true
				out = append(out, s)
			}
		}
	}
	for _, id := range ids {
		k := string(id.pub.Marshal())
		if seen[k] {
			continue
		}
		seen[k] = true
		if id.s != nil {
			out = append(out, id.s)
		} else {
			out = append(out, &lazySigner{a: a, path: id.path, pub: id.pub, data: id.data})
		}
	}
	return out, nil
}

func containsKey[T any](list []T, k string, pub func(T) ssh.PublicKey) bool {
	for _, v := range list {
		if string(pub(v).Marshal()) == k {
			return true
		}
	}
	return false
}

// lazySigner decrypts an encrypted private key when the server has accepted its public
// key, asking for the passphrase then.
type lazySigner struct {
	a    *auth
	path string
	pub  ssh.PublicKey
	data []byte
	s    ssh.Signer
}

var _ ssh.AlgorithmSigner = (*lazySigner)(nil)

func (l *lazySigner) PublicKey() ssh.PublicKey { return l.pub }

func (l *lazySigner) Sign(rand io.Reader, data []byte) (*ssh.Signature, error) {
	s, err := l.load()
	if err != nil {
		return nil, err
	}
	return s.Sign(rand, data)
}

func (l *lazySigner) SignWithAlgorithm(rand io.Reader, data []byte, algorithm string) (*ssh.Signature, error) {
	s, err := l.load()
	if err != nil {
		return nil, err
	}
	if as, ok := s.(ssh.AlgorithmSigner); ok {
		return as.SignWithAlgorithm(rand, data, algorithm)
	}
	return s.Sign(rand, data)
}

func (l *lazySigner) load() (ssh.Signer, error) {
	if l.s != nil {
		return l.s, nil
	}
	try := func(pass secret.Value) (bool, error) {
		s, err := ssh.ParsePrivateKeyWithPassphrase(l.data, []byte(pass.Reveal()))
		if errors.Is(err, x509.IncorrectPasswordError) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		l.s = s
		c := l.a.creds()
		l.a.ep.mu.Lock()
		c.keys[l.path] = s
		l.a.ep.mu.Unlock()
		return true, nil
	}
	if v, ok := l.a.keychain(); ok {
		if ok, err := try(v); ok || err != nil {
			return l.s, err
		}
	}
	for range 3 {
		ans, err := l.a.ask(registry.Prompt{
			Key:   PromptPassphrase,
			Kind:  registry.PromptSecret,
			Title: "Passphrase for " + l.path,
		})
		if err != nil {
			return nil, err
		}
		if ok, err := try(ans.Secret); ok || err != nil {
			return l.s, err
		}
	}
	return nil, fmt.Errorf("wrong passphrase for %s", l.path)
}

// hostKey verifies the server's key against known_hosts, asking about unknown and
// changed keys.
func (a *auth) hostKey(_ string, remote net.Addr, key ssh.PublicKey) error {
	t := a.t
	name := t.knownHostsName()
	fp := ssh.FingerprintSHA256(key)
	reject := func(err error) error {
		a.hostKeyErr = vfs.Mark(fmt.Errorf("%s: %w", t.display(), err), vfs.ErrAuth)
		return a.hostKeyErr
	}
	err := a.ep.f.checkKnown(t, name, remote, key)
	if err == nil || a.ep.accepted(name, fp) {
		return nil
	}
	if re, ok := errors.AsType[*knownhosts.RevokedError](err); ok {
		return reject(fmt.Errorf("host key %s is revoked (%s:%d)", fp, re.Revoked.Filename, re.Revoked.Line))
	}
	ke, ok := errors.AsType[*knownhosts.KeyError](err)
	if !ok {
		return reject(err)
	}
	keyType := strings.ToUpper(strings.TrimPrefix(key.Type(), "ssh-"))
	file := "known_hosts"
	if len(t.knownHosts) > 0 {
		file = t.knownHosts[0]
	}
	if len(ke.Want) == 0 {
		switch t.strict {
		case "yes":
			return reject(fmt.Errorf("unknown host key %s %s; add it to %s to connect", keyType, fp, file))
		case "no", "accept-new":
			a.ep.f.addKnown(t, name, key)
			a.ep.accept(name, fp)
			return nil
		}
		ans, err := a.ask(registry.Prompt{
			Key:   PromptHostKey,
			Kind:  registry.PromptConfirm,
			Title: "Unknown host key",
			Message: fmt.Sprintf("The authenticity of host %s can't be established.\n%s key fingerprint is %s.\nConnect and add the key to %s?",
				name, keyType, fp, file),
			Default: "no",
		})
		if err != nil {
			a.promptErr = fmt.Errorf("%s: unknown host key %s %s: %w", t.display(), keyType, fp, err)
			return a.promptErr
		}
		if !ans.Yes {
			return reject(fmt.Errorf("host key %s %s not accepted", keyType, fp))
		}
		a.ep.f.addKnown(t, name, key)
		a.ep.accept(name, fp)
		return nil
	}
	old := ke.Want[0]
	if t.strict == "yes" {
		return reject(fmt.Errorf("host key changed to %s %s (known key at %s:%d)", keyType, fp, old.Filename, old.Line))
	}
	ans, err := a.ask(registry.Prompt{
		Key:   PromptHostKeyChanged,
		Kind:  registry.PromptConfirm,
		Title: "Host key changed",
		Message: fmt.Sprintf("WARNING: the host key for %s has changed. Someone could be intercepting the connection, or the server's key was replaced.\nThe %s key fingerprint is now %s; the known key is at %s:%d.\nConnect anyway, this time only?",
			name, keyType, fp, old.Filename, old.Line),
		Default: "no",
	})
	if err != nil {
		a.promptErr = fmt.Errorf("%s: host key changed to %s %s (known key at %s:%d): %w", t.display(), keyType, fp, old.Filename, old.Line, err)
		return a.promptErr
	}
	if !ans.Yes {
		return reject(fmt.Errorf("changed host key %s %s not accepted", keyType, fp))
	}
	a.ep.accept(name, fp)
	return nil
}

// knownCallback reads t's known_hosts files that exist.
func knownCallback(t *target) (ssh.HostKeyCallback, error) {
	var files []string
	for _, f := range append(append([]string(nil), t.knownHosts...), t.globalHosts...) {
		if _, err := os.Stat(f); err == nil {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return func(string, net.Addr, ssh.PublicKey) error { return &knownhosts.KeyError{} }, nil
	}
	cb, err := knownhosts.New(files...)
	if err != nil {
		return nil, fmt.Errorf("known_hosts: %w", err)
	}
	return cb, nil
}

// checkKnown checks key against t's known_hosts files.
func (f *factory) checkKnown(t *target, name string, remote net.Addr, key ssh.PublicKey) error {
	f.knownMu.Lock()
	defer f.knownMu.Unlock()
	cb, err := knownCallback(t)
	if err != nil {
		return err
	}
	return cb(name, remote, key)
}

// addKnown appends key to t's first known_hosts file. Failing to save it is logged; the
// key is still accepted for this connection.
func (f *factory) addKnown(t *target, name string, key ssh.PublicKey) {
	if len(t.knownHosts) == 0 {
		return
	}
	file := t.knownHosts[0]
	host := knownhosts.Normalize(name)
	if t.hashKnownHosts {
		host = knownhosts.HashHostname(host)
	}
	line := knownhosts.Line([]string{host}, key) + "\n"
	f.knownMu.Lock()
	defer f.knownMu.Unlock()
	err := os.MkdirAll(filepath.Dir(file), 0o700)
	if err == nil {
		var fh *os.File
		fh, err = os.OpenFile(file, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err == nil {
			_, err = fh.WriteString(line)
			if cerr := fh.Close(); err == nil {
				err = cerr
			}
		}
	}
	if err != nil {
		slog.Warn("sftp: saving host key", "file", file, "err", err)
	}
}

// knownAlgorithms lists host key algorithms for the key types known_hosts has for t, so
// the server offers a key that can be verified. With none known, the defaults apply.
func (f *factory) knownAlgorithms(t *target) []string {
	err := f.checkKnown(t, t.knownHostsName(), &net.TCPAddr{}, unknownKey{})
	ke, ok := errors.AsType[*knownhosts.KeyError](err)
	if !ok || len(ke.Want) == 0 {
		return nil
	}
	var algos []string
	add := func(a ...string) {
		for _, v := range a {
			if !contains(algos, v) {
				algos = append(algos, v)
			}
		}
	}
	for _, k := range ke.Want {
		switch typ := k.Key.Type(); typ {
		case ssh.KeyAlgoRSA:
			add(ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA)
		default:
			add(typ)
		}
	}
	return algos
}

func contains(list []string, v string) bool {
	return slices.Contains(list, v)
}

// unknownKey matches no known key; checking it lists the host's known keys.
type unknownKey struct{}

func (unknownKey) Type() string                        { return "unknown" }
func (unknownKey) Marshal() []byte                     { return []byte("switchyard-unknown-key") }
func (unknownKey) Verify([]byte, *ssh.Signature) error { return errors.New("not a key") }

// expandProxy replaces %h, %p, %r, %n, and %% in a ProxyCommand.
func expandProxy(cmd string, t *target) string {
	r := strings.NewReplacer("%%", "%", "%h", t.host, "%p", strconv.Itoa(t.port), "%r", t.user, "%n", t.alias)
	return r.Replace(cmd)
}

// proxyConn is a ProxyCommand's stdin and stdout.
type proxyConn struct {
	io.Reader
	io.WriteCloser
	cmd  *exec.Cmd
	once sync.Once
}

func startProxy(ctx context.Context, shell, command string) (net.Conn, error) {
	cmd := exec.Command(shell, "-c", command) //nolint:gosec // the user's own ProxyCommand
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("proxy command: %w", err)
	}
	return &proxyConn{Reader: stdout, WriteCloser: stdin, cmd: cmd}, nil
}

func (p *proxyConn) Close() error {
	p.once.Do(func() {
		p.WriteCloser.Close()
		p.cmd.Process.Kill() //nolint:errcheck // it may have exited
		p.cmd.Wait()         //nolint:errcheck // killed
	})
	return nil
}

func (p *proxyConn) LocalAddr() net.Addr              { return proxyAddr{} }
func (p *proxyConn) RemoteAddr() net.Addr             { return proxyAddr{} }
func (p *proxyConn) SetDeadline(time.Time) error      { return nil }
func (p *proxyConn) SetReadDeadline(time.Time) error  { return nil }
func (p *proxyConn) SetWriteDeadline(time.Time) error { return nil }

type proxyAddr struct{}

func (proxyAddr) Network() string { return "proxy" }
func (proxyAddr) String() string  { return "proxy" }
