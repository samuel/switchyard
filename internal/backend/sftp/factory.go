package sftp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/user"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"samuelks.com/switchyard/internal/secret"
	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// Options configures the sftp backend.
type Options struct {
	// Secrets holds configured sites' passwords and key passphrases, under
	// secret.SiteRef(site). Nil means none are stored.
	Secrets secret.Store
	// Home is the local home directory holding ~/.ssh; default os.UserHomeDir.
	Home string
	// SystemDir holds the system ssh_config and ssh_known_hosts; default /etc/ssh. Set it
	// to a missing directory to ignore them.
	SystemDir string
	// LocalUser is the remote user when neither the site nor ssh_config names one;
	// default the current user.
	LocalUser string
	// Getenv reads SSH_AUTH_SOCK and the like; default os.Getenv.
	Getenv func(string) string
	// Dial opens network connections; default a net.Dialer.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Shell runs ProxyCommand; default /bin/sh.
	Shell string
}

// factory opens instances. Instances for the same site share one SSH connection, and
// therefore one round of authentication, with an SFTP session each.
type factory struct {
	opts Options

	mu        sync.Mutex
	endpoints map[string]*endpoint

	knownMu sync.Mutex // serializes known_hosts reads and writes
}

// NewFactory returns the registry factory for the "sftp" scheme.
func NewFactory(opts Options) registry.Factory {
	if opts.Home == "" {
		opts.Home, _ = os.UserHomeDir()
	}
	if opts.SystemDir == "" {
		opts.SystemDir = "/etc/ssh"
	}
	if opts.LocalUser == "" {
		if u, err := user.Current(); err == nil {
			opts.LocalUser = u.Username
		}
	}
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.Dial == nil {
		var d net.Dialer
		opts.Dial = d.DialContext
	}
	if opts.Shell == "" {
		opts.Shell = "/bin/sh"
	}
	f := &factory{opts: opts, endpoints: make(map[string]*endpoint)}
	return f.open
}

func (f *factory) open(ctx context.Context, cfg registry.SiteConfig, p registry.Prompter) (vfs.FS, error) {
	if p == nil {
		p = registry.NoPrompter{}
	}
	sc, err := loadSSHConfig(f.opts.Home, f.opts.SystemDir, f.opts.LocalUser, f.opts.Getenv)
	if err != nil {
		return nil, err
	}
	t, err := sc.resolve(cfg)
	if err != nil {
		return nil, err
	}
	ep := f.acquire(cfg, t)
	home := ""
	if cfg.Path != "" {
		home = vfs.Clean(cfg.Path)
	}
	return newFS(ctx, &endpointConn{ep: ep, p: p}, t.display(), home)
}

// endpointKey identifies a site's settings: instances share an endpoint only when they
// would connect the same way.
func endpointKey(cfg registry.SiteConfig, t *target) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\x00%s\x00%d\x00%s", cfg.Name, t.host, t.port, t.user)
	for _, k := range slices.Sorted(maps.Keys(cfg.Options)) {
		fmt.Fprintf(&b, "\x00%s=%s", k, cfg.Options[k])
	}
	return b.String()
}

func (f *factory) acquire(cfg registry.SiteConfig, t *target) *endpoint {
	key := endpointKey(cfg, t)
	f.mu.Lock()
	defer f.mu.Unlock()
	ep := f.endpoints[key]
	if ep == nil {
		ep = &endpoint{
			f: f, key: key, t: t, site: cfg.Name,
			id:      t.user + "@" + net.JoinHostPort(t.host, strconv.Itoa(t.port)),
			creds:   make(map[string]*credentials),
			trusted: make(map[string]bool),
		}
		f.endpoints[key] = ep
	}
	ep.mu.Lock()
	ep.refs++
	ep.mu.Unlock()
	return ep
}

// endpoint is a shared SSH connection to a site, reopened with backoff when it drops.
type endpoint struct {
	f    *factory
	key  string
	t    *target
	site string // configured site name, for its stored secret; "" for an ad-hoc site
	id   string // user@host:port

	mu       sync.Mutex
	refs     int
	conn     *sshConn
	dialing  chan struct{} // closed when the dial in progress ends
	failures int           // connection failures in a row
	retryAt  time.Time     // no new attempt before this, after a failure
	lastErr  error
	creds    map[string]*credentials // by hop
	trusted  map[string]bool         // host keys accepted for this process, by host and fingerprint
}

// connect returns the connection, dialing if there is none. After a connection failure,
// attempts within the backoff period fail at once with the last error.
func (ep *endpoint) connect(ctx context.Context, p registry.Prompter) (*sshConn, error) {
	for {
		ep.mu.Lock()
		if ep.conn != nil && ep.conn.alive() {
			sc := ep.conn
			ep.mu.Unlock()
			return sc, nil
		}
		if ch := ep.dialing; ch != nil {
			ep.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if wait := time.Until(ep.retryAt); wait > 0 && ep.lastErr != nil {
			err := ep.lastErr
			ep.mu.Unlock()
			return nil, fmt.Errorf("%w (retrying in %s)", err, wait.Round(100*time.Millisecond))
		}
		old := ep.conn
		ep.conn = nil
		ch := make(chan struct{})
		ep.dialing = ch
		ep.mu.Unlock()
		if old != nil {
			old.close()
		}

		sc, err := ep.dial(ctx, p)

		ep.mu.Lock()
		ep.dialing = nil
		close(ch)
		switch {
		case err != nil:
			if errors.Is(err, vfs.ErrConnection) && ctx.Err() == nil {
				ep.failures++
				ep.retryAt = time.Now().Add(min(time.Second<<min(ep.failures-1, 5), 30*time.Second))
				ep.lastErr = err
			}
			ep.mu.Unlock()
			return nil, err
		case ep.refs == 0:
			ep.mu.Unlock()
			sc.close()
			return nil, vfs.ErrClosed
		}
		ep.failures, ep.lastErr = 0, nil
		ep.conn = sc
		ep.mu.Unlock()
		return sc, nil
	}
}

// session opens an SFTP session, reconnecting once if the connection turns out to be
// dead. A session the server refuses (too many sessions) is an error without
// reconnecting, which would end the other instances' sessions.
func (ep *endpoint) session(ctx context.Context, p registry.Prompter) (io.ReadWriteCloser, error) {
	for attempt := 0; ; attempt++ {
		sc, err := ep.connect(ctx, p)
		if err != nil {
			return nil, err
		}
		rw, err := sc.sftp()
		if err == nil {
			return rw, nil
		}
		_, refused := errors.AsType[*ssh.OpenChannelError](err)
		if refused || attempt > 0 {
			return nil, vfs.Mark(fmt.Errorf("%s: open SFTP session: %w", ep.t.display(), err), vfs.ErrConnection)
		}
		ep.mu.Lock()
		if ep.conn == sc {
			ep.conn = nil
		}
		ep.mu.Unlock()
		sc.close()
	}
}

func (ep *endpoint) release() {
	ep.f.mu.Lock()
	ep.mu.Lock()
	ep.refs--
	var sc *sshConn
	if ep.refs == 0 {
		sc, ep.conn = ep.conn, nil
		delete(ep.f.endpoints, ep.key)
	}
	ep.mu.Unlock()
	ep.f.mu.Unlock()
	if sc != nil {
		sc.close()
	}
}

func (ep *endpoint) accepted(name, fp string) bool {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	return ep.trusted[name+" "+fp]
}

func (ep *endpoint) accept(name, fp string) {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	ep.trusted[name+" "+fp] = true
}

// endpointConn is one instance's use of an endpoint.
type endpointConn struct {
	ep   *endpoint
	p    registry.Prompter
	once sync.Once
}

func (c *endpointConn) session(ctx context.Context) (io.ReadWriteCloser, error) {
	return c.ep.session(ctx, c.p)
}

func (c *endpointConn) server() string { return c.ep.id }

func (c *endpointConn) release() { c.once.Do(c.ep.release) }
