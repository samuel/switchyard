package sftp

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kevinburke/ssh_config"

	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

// target says where and how to reach one SSH server, from the site settings and
// ssh_config.
type target struct {
	alias          string // the name looked up in ssh_config
	host           string // the host to connect to
	port           int
	user           string
	identities     []string // private key files, which may not exist
	identitiesOnly bool
	agent          string   // ssh-agent socket; "" for none
	knownHosts     []string // user files; new keys go to the first
	globalHosts    []string // system files, read only
	hostKeyAlias   string
	hashKnownHosts bool
	strict         string // StrictHostKeyChecking: yes, no, accept-new, or ask
	jumps          []*target
	proxyCommand   string
	aliveInterval  time.Duration
	aliveCount     int
	connectTimeout time.Duration
}

// addr is the host and port to dial.
func (t *target) addr() string {
	return net.JoinHostPort(t.host, strconv.Itoa(t.port))
}

// knownHostsName is the host and port known_hosts files record.
func (t *target) knownHostsName() string {
	host := t.host
	if t.hostKeyAlias != "" {
		host = t.hostKeyAlias
	}
	return net.JoinHostPort(host, strconv.Itoa(t.port))
}

// display names the server as user@host[:port].
func (t *target) display() string {
	s := t.user + "@" + t.host
	if t.port != 22 {
		s += ":" + strconv.Itoa(t.port)
	}
	return s
}

// sshConfig looks up settings in the user's and the system's ssh_config files, the
// user's first, the way ssh does: the first value found wins.
type sshConfig struct {
	files     []*ssh_config.Config
	home      string
	localUser string
	systemDir string
	getenv    func(string) string
}

func loadSSHConfig(home, systemDir, localUser string, getenv func(string) string) (*sshConfig, error) {
	s := &sshConfig{home: home, localUser: localUser, systemDir: systemDir, getenv: getenv}
	paths := []string{filepath.Join(home, ".ssh", "config")}
	if systemDir != "" {
		paths = append(paths, filepath.Join(systemDir, "ssh_config"))
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("ssh config: %w", err)
		}
		cfg, err := ssh_config.DecodeBytes(data)
		if err != nil {
			return nil, fmt.Errorf("ssh config %s: %w", p, err)
		}
		s.files = append(s.files, cfg)
	}
	return s, nil
}

func (s *sshConfig) get(alias, key string) string {
	for _, f := range s.files {
		if v, err := f.Get(alias, key); err == nil && v != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (s *sshConfig) getAll(alias, key string) []string {
	for _, f := range s.files {
		if v, err := f.GetAll(alias, key); err == nil && len(v) > 0 {
			return v
		}
	}
	return nil
}

// Site options the sftp backend accepts.
const (
	optIdentityFile = "identity_file" // private key file, tried before ssh_config's
	optProxyJump    = "proxy_jump"    // jump hosts, as for ssh -J; "none" for none
)

// resolve works out how to reach the site.
func (s *sshConfig) resolve(cfg registry.SiteConfig) (*target, error) {
	for k := range cfg.Options {
		if k != optIdentityFile && k != optProxyJump {
			return nil, fmt.Errorf("sftp: unknown option %q (known: %s, %s): %w", k, optIdentityFile, optProxyJump, vfs.ErrInvalid)
		}
	}
	if cfg.Host == "" {
		return nil, fmt.Errorf("sftp: no host: %w", vfs.ErrInvalid)
	}
	t, err := s.hop(cfg.Host, cfg.User, cfg.Port)
	if err != nil {
		return nil, err
	}
	if id := cfg.Options[optIdentityFile]; id != "" {
		t.identities = append([]string{s.expand(id, t)}, t.identities...)
	}
	jump, ok := cfg.Options[optProxyJump]
	if !ok {
		jump = s.get(cfg.Host, "ProxyJump")
	}
	if jump != "" && !strings.EqualFold(jump, "none") {
		for spec := range strings.SplitSeq(jump, ",") {
			alias, user, port, err := parseJump(strings.TrimSpace(spec))
			if err != nil {
				return nil, err
			}
			h, err := s.hop(alias, user, port)
			if err != nil {
				return nil, err
			}
			t.jumps = append(t.jumps, h)
		}
	} else if pc := s.get(cfg.Host, "ProxyCommand"); pc != "" && !strings.EqualFold(pc, "none") {
		t.proxyCommand = pc
	}
	return t, nil
}

// hop resolves one host's settings; user and port, when set, override ssh_config.
func (s *sshConfig) hop(alias, user string, port int) (*target, error) {
	t := &target{alias: alias, host: alias, port: port, user: user}
	if h := s.get(alias, "HostName"); h != "" {
		t.host = strings.ReplaceAll(strings.ReplaceAll(h, "%h", alias), "%%", "%")
	}
	if t.port == 0 {
		if p := s.get(alias, "Port"); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil || n <= 0 || n > 65535 {
				return nil, fmt.Errorf("ssh config: %s: bad port %q: %w", alias, p, vfs.ErrInvalid)
			}
			t.port = n
		} else {
			t.port = 22
		}
	}
	if t.user == "" {
		t.user = s.get(alias, "User")
	}
	if t.user == "" {
		t.user = s.localUser
	}
	ids := s.getAll(alias, "IdentityFile")
	if len(ids) == 0 {
		ids = []string{"~/.ssh/id_ed25519", "~/.ssh/id_ecdsa", "~/.ssh/id_rsa"}
	}
	for _, id := range ids {
		if !strings.EqualFold(id, "none") {
			t.identities = append(t.identities, s.expand(id, t))
		}
	}
	t.identitiesOnly = yes(s.get(alias, "IdentitiesOnly"))
	switch agent := s.get(alias, "IdentityAgent"); {
	case strings.EqualFold(agent, "none"):
	case agent == "" || agent == "SSH_AUTH_SOCK":
		t.agent = s.getenv("SSH_AUTH_SOCK")
	case strings.HasPrefix(agent, "$"):
		t.agent = s.getenv(agent[1:])
	default:
		t.agent = s.expand(agent, t)
	}
	t.knownHosts = s.fileList(alias, "UserKnownHostsFile", t, "~/.ssh/known_hosts", "~/.ssh/known_hosts2")
	if s.systemDir != "" {
		t.globalHosts = s.fileList(alias, "GlobalKnownHostsFile", t,
			filepath.Join(s.systemDir, "ssh_known_hosts"), filepath.Join(s.systemDir, "ssh_known_hosts2"))
	}
	t.hostKeyAlias = s.get(alias, "HostKeyAlias")
	t.hashKnownHosts = yes(s.get(alias, "HashKnownHosts"))
	switch v := strings.ToLower(s.get(alias, "StrictHostKeyChecking")); v {
	case "yes", "accept-new":
		t.strict = v
	case "no", "off":
		t.strict = "no"
	default:
		t.strict = "ask"
	}
	t.aliveInterval = 30 * time.Second
	if v, err := strconv.Atoi(s.get(alias, "ServerAliveInterval")); err == nil && v > 0 {
		t.aliveInterval = time.Duration(v) * time.Second
	}
	t.aliveCount = 3
	if v, err := strconv.Atoi(s.get(alias, "ServerAliveCountMax")); err == nil && v > 0 {
		t.aliveCount = v
	}
	t.connectTimeout = 30 * time.Second
	if v, err := strconv.Atoi(s.get(alias, "ConnectTimeout")); err == nil && v > 0 {
		t.connectTimeout = time.Duration(v) * time.Second
	}
	return t, nil
}

// files2 reads a list of files from key, which holds space-separated paths, or "none".
func (s *sshConfig) fileList(alias, key string, t *target, defaults ...string) []string {
	list := defaults
	if v := s.get(alias, key); v != "" {
		if strings.EqualFold(v, "none") {
			return nil
		}
		list = strings.Fields(v)
	}
	out := make([]string, 0, len(list))
	for _, p := range list {
		out = append(out, s.expand(p, t))
	}
	return out
}

// expand replaces a leading ~ and the tokens %d (home), %u (local user), %h (host),
// %p (port), %r (remote user), %n (the name as given), and %%.
func (s *sshConfig) expand(p string, t *target) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		p = filepath.Join(s.home, p[1:])
	}
	if !strings.Contains(p, "%") {
		return p
	}
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		if p[i] != '%' || i+1 == len(p) {
			b.WriteByte(p[i])
			continue
		}
		i++
		switch p[i] {
		case 'd':
			b.WriteString(s.home)
		case 'u':
			b.WriteString(s.localUser)
		case 'h':
			b.WriteString(t.host)
		case 'p':
			b.WriteString(strconv.Itoa(t.port))
		case 'r':
			b.WriteString(t.user)
		case 'n':
			b.WriteString(t.alias)
		case '%':
			b.WriteByte('%')
		default:
			b.WriteByte('%')
			b.WriteByte(p[i])
		}
	}
	return b.String()
}

// parseJump parses a ProxyJump entry: [user@]host[:port] or ssh://[user@]host[:port].
func parseJump(spec string) (host, user string, port int, err error) {
	bad := fmt.Errorf("sftp: bad jump host %q: %w", spec, vfs.ErrInvalid)
	if spec == "" {
		return "", "", 0, bad
	}
	if !strings.HasPrefix(spec, "ssh://") {
		spec = "ssh://" + spec
	}
	u, perr := url.Parse(spec)
	if perr != nil || u.Hostname() == "" || (u.Path != "" && u.Path != "/") {
		return "", "", 0, bad
	}
	if p := u.Port(); p != "" {
		if port, perr = strconv.Atoi(p); perr != nil || port <= 0 || port > 65535 {
			return "", "", 0, bad
		}
	}
	return u.Hostname(), u.User.Username(), port, nil
}

func yes(v string) bool {
	return strings.EqualFold(v, "yes") || strings.EqualFold(v, "true")
}
