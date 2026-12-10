package sftp

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"samuelks.com/switchyard/internal/vfs"
	"samuelks.com/switchyard/internal/vfs/registry"
)

func loadTestConfig(t *testing.T, user, system string, env map[string]string) *sshConfig {
	t.Helper()
	home := t.TempDir()
	sys := t.TempDir()
	if user != "" {
		if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte(user), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if system != "" {
		if err := os.WriteFile(filepath.Join(sys, "ssh_config"), []byte(system), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := loadSSHConfig(home, sys, "local", func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestResolveDefaults(t *testing.T) {
	s := loadTestConfig(t, "", "", map[string]string{"SSH_AUTH_SOCK": "/agent"})
	tg, err := s.resolve(registry.SiteConfig{Host: "example.com"})
	if err != nil {
		t.Fatal(err)
	}
	ssh := filepath.Join(s.home, ".ssh")
	want := &target{
		alias: "example.com", host: "example.com", port: 22, user: "local",
		identities:     []string{filepath.Join(ssh, "id_ed25519"), filepath.Join(ssh, "id_ecdsa"), filepath.Join(ssh, "id_rsa")},
		agent:          "/agent",
		knownHosts:     []string{filepath.Join(ssh, "known_hosts"), filepath.Join(ssh, "known_hosts2")},
		globalHosts:    []string{filepath.Join(s.systemDir, "ssh_known_hosts"), filepath.Join(s.systemDir, "ssh_known_hosts2")},
		strict:         "ask",
		aliveInterval:  30 * time.Second,
		aliveCount:     3,
		connectTimeout: 30 * time.Second,
	}
	if !reflect.DeepEqual(tg, want) {
		t.Errorf("resolve =\n%+v\nwant\n%+v", tg, want)
	}
}

func TestResolveConfig(t *testing.T) {
	user := `
Host web
  HostName %h.example.com
  User deploy
  Port 2222
  IdentityFile ~/.ssh/web_%r
  IdentitiesOnly yes
  IdentityAgent none
  ProxyJump bastion,admin@gate:2200
  UserKnownHostsFile ~/kh /abs/kh
  HostKeyAlias webkey
  StrictHostKeyChecking accept-new
  ServerAliveInterval 10
  ConnectTimeout 5

Host bastion
  HostName bastion.example.com
  User jump

Host *
  User fallback
`
	system := "Host *\n  Port 2022\n  ServerAliveCountMax 7\n"
	s := loadTestConfig(t, user, system, nil)
	tg, err := s.resolve(registry.SiteConfig{Host: "web", Options: map[string]string{optIdentityFile: "/keys/site"}})
	if err != nil {
		t.Fatal(err)
	}
	if tg.host != "web.example.com" || tg.port != 2222 || tg.user != "deploy" {
		t.Errorf("host, port, user = %s, %d, %s", tg.host, tg.port, tg.user)
	}
	if want := []string{"/keys/site", filepath.Join(s.home, ".ssh", "web_deploy")}; !reflect.DeepEqual(tg.identities, want) {
		t.Errorf("identities = %v, want %v", tg.identities, want)
	}
	if !tg.identitiesOnly || tg.agent != "" || tg.hostKeyAlias != "webkey" || tg.strict != "accept-new" {
		t.Errorf("target = %+v", tg)
	}
	if want := []string{filepath.Join(s.home, "kh"), "/abs/kh"}; !reflect.DeepEqual(tg.knownHosts, want) {
		t.Errorf("known hosts = %v", tg.knownHosts)
	}
	if tg.aliveInterval != 10*time.Second || tg.aliveCount != 7 || tg.connectTimeout != 5*time.Second {
		t.Errorf("timeouts = %v, %d, %v", tg.aliveInterval, tg.aliveCount, tg.connectTimeout)
	}
	if len(tg.jumps) != 2 {
		t.Fatalf("jumps = %+v", tg.jumps)
	}
	if j := tg.jumps[0]; j.host != "bastion.example.com" || j.user != "jump" || j.port != 2022 {
		t.Errorf("jump 0 = %s@%s:%d", j.user, j.host, j.port)
	}
	if j := tg.jumps[1]; j.host != "gate" || j.user != "admin" || j.port != 2200 {
		t.Errorf("jump 1 = %s@%s:%d", j.user, j.host, j.port)
	}
	if got := tg.knownHostsName(); got != "webkey:2222" {
		t.Errorf("known hosts name = %q", got)
	}

	// The site's settings win over ssh_config, and proxy_jump "none" turns jumps off.
	tg, err = s.resolve(registry.SiteConfig{Host: "web", User: "me", Port: 22, Options: map[string]string{optProxyJump: "none"}})
	if err != nil {
		t.Fatal(err)
	}
	if tg.user != "me" || tg.port != 22 || len(tg.jumps) != 0 {
		t.Errorf("overridden target = %s@%s:%d via %v", tg.user, tg.host, tg.port, tg.jumps)
	}
	if got := tg.display(); got != "me@web.example.com" {
		t.Errorf("display = %q", got)
	}
}

func TestResolveProxyCommand(t *testing.T) {
	s := loadTestConfig(t, "Host p\n  ProxyCommand nc %h %p\n", "", nil)
	tg, err := s.resolve(registry.SiteConfig{Host: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if got := expandProxy(tg.proxyCommand, tg); got != "nc p 22" {
		t.Errorf("proxy command = %q", got)
	}
}

func TestResolveErrors(t *testing.T) {
	s := loadTestConfig(t, "Host badport\n  Port nope\n", "", nil)
	for name, cfg := range map[string]registry.SiteConfig{
		"no host":  {},
		"option":   {Host: "h", Options: map[string]string{"x": "y"}},
		"port":     {Host: "badport"},
		"bad jump": {Host: "h", Options: map[string]string{optProxyJump: "a,,b"}},
	} {
		if _, err := s.resolve(cfg); !errors.Is(err, vfs.ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte("Match\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSSHConfig(home, "", "u", os.Getenv); err == nil {
		t.Error("loading a malformed config succeeded")
	}
}

func TestParseJump(t *testing.T) {
	tests := []struct {
		in         string
		host, user string
		port       int
		bad        bool
	}{
		{in: "host", host: "host"},
		{in: "u@host:2", host: "host", user: "u", port: 2},
		{in: "ssh://u@[::1]:22", host: "::1", user: "u", port: 22},
		{in: "", bad: true},
		{in: "host:0", bad: true},
		{in: "host/path", bad: true},
	}
	for _, tt := range tests {
		host, user, port, err := parseJump(tt.in)
		if (err != nil) != tt.bad || host != tt.host || user != tt.user || port != tt.port {
			t.Errorf("parseJump(%q) = %q, %q, %d, %v", tt.in, host, user, port, err)
		}
	}
}

func TestParseLong(t *testing.T) {
	links, owner, group, ok := parseLong("-rw-r--r--    1 alice    staff        12 Jan  1 00:00 f")
	if !ok || links != "1" || owner != "alice" || group != "staff" {
		t.Errorf("parseLong = %q, %q, %q, %v", links, owner, group, ok)
	}
	if _, _, _, ok := parseLong("f"); ok {
		t.Error("parseLong accepted a bare name")
	}
}
