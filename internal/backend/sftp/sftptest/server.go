// Package sftptest runs an SSH server with an SFTP subsystem in the test process, serving
// the local file system.
package sftptest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Options configures a Server.
type Options struct {
	// Password is accepted for any user by password and keyboard-interactive auth; ""
	// disables both.
	Password string
	// NoPasswordMethod offers only keyboard-interactive for the password.
	NoPasswordMethod bool
	// AuthorizedKeys are accepted for any user by public key auth.
	AuthorizedKeys []ssh.PublicKey
}

// Server is a running SSH server on a loopback port.
type Server struct {
	Addr    string // host:port
	Host    string
	Port    int
	HostKey ssh.Signer

	ln     net.Listener
	config *ssh.ServerConfig
	wg     sync.WaitGroup
	logins atomic.Int64

	mu    sync.Mutex
	conns map[*ssh.ServerConn]bool
}

// NewSigner returns a new ed25519 key.
func NewSigner(t testing.TB) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Start starts a server that stops when the test ends.
func Start(t testing.TB, opts Options) *Server {
	t.Helper()
	s := &Server{HostKey: NewSigner(t), conns: make(map[*ssh.ServerConn]bool)}
	cfg := &ssh.ServerConfig{}
	if opts.Password != "" {
		check := func(pass string) bool { return pass == opts.Password }
		if !opts.NoPasswordMethod {
			cfg.PasswordCallback = func(_ ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
				if check(string(pass)) {
					return nil, nil
				}
				return nil, errors.New("wrong password")
			}
		}
		cfg.KeyboardInteractiveCallback = func(_ ssh.ConnMetadata, client ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
			ans, err := client("", "Enter your password.", []string{"Password: "}, []bool{false})
			if err != nil {
				return nil, err
			}
			if len(ans) == 1 && check(ans[0]) {
				return nil, nil
			}
			return nil, errors.New("wrong password")
		}
	}
	if len(opts.AuthorizedKeys) > 0 {
		cfg.PublicKeyCallback = func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			for _, k := range opts.AuthorizedKeys {
				if bytes.Equal(k.Marshal(), key.Marshal()) {
					return nil, nil
				}
			}
			return nil, errors.New("unknown key")
		}
	}
	cfg.AddHostKey(s.HostKey)
	s.config = cfg

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.ln = ln
	s.Addr = ln.Addr().String()
	host, port, _ := net.SplitHostPort(s.Addr)
	s.Host = host
	s.Port, _ = strconv.Atoi(port)
	s.wg.Go(s.accept)
	t.Cleanup(s.Close)
	return s
}

// KnownHostsLine returns the server's known_hosts entry.
func (s *Server) KnownHostsLine() string {
	return knownhosts.Line([]string{knownhosts.Normalize(s.Addr)}, s.HostKey.PublicKey()) + "\n"
}

// Logins counts successful authentications.
func (s *Server) Logins() int { return int(s.logins.Load()) }

// Drop closes every open connection, as a network failure would.
func (s *Server) Drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		c.Close()
	}
}

// Close stops the server and waits for its connections to end.
func (s *Server) Close() {
	s.ln.Close()
	s.Drop()
	s.wg.Wait()
}

func (s *Server) accept() {
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Go(func() { s.serve(nc) })
	}
}

func (s *Server) serve(nc net.Conn) {
	defer nc.Close()
	conn, chans, reqs, err := ssh.NewServerConn(nc, s.config)
	if err != nil {
		return
	}
	s.logins.Add(1)
	s.mu.Lock()
	s.conns[conn] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()
	var wg sync.WaitGroup
	wg.Go(func() { ssh.DiscardRequests(reqs) })
	for nch := range chans {
		switch nch.ChannelType() {
		case "session":
			ch, creqs, err := nch.Accept()
			if err != nil {
				continue
			}
			wg.Go(func() { session(ch, creqs) })
		case "direct-tcpip":
			wg.Go(func() { forward(nch) })
		default:
			nch.Reject(ssh.UnknownChannelType, "unsupported") //nolint:errcheck // the client may be gone
		}
	}
	conn.Close()
	wg.Wait()
}

// session serves the "sftp" subsystem request; others are refused.
func session(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	served := make(chan struct{})
	started := false
	for req := range reqs {
		ok := req.Type == "subsystem" && len(req.Payload) > 4 && string(req.Payload[4:]) == "sftp" && !started
		req.Reply(ok, nil) //nolint:errcheck // the client may be gone
		if !ok {
			continue
		}
		started = true
		go func() {
			defer close(served)
			srv, err := sftp.NewServer(ch)
			if err != nil {
				return
			}
			srv.Serve() //nolint:errcheck // ends when the client closes the session
			srv.Close()
			ch.Close()
		}()
	}
	if started {
		<-served
	}
}

// forward connects a direct-tcpip channel, as a jump host does.
func forward(nch ssh.NewChannel) {
	p := nch.ExtraData()
	if len(p) < 4 {
		nch.Reject(ssh.ConnectionFailed, "bad request") //nolint:errcheck // the client may be gone
		return
	}
	n := binary.BigEndian.Uint32(p)
	if uint32(len(p)-4) < n+4 {
		nch.Reject(ssh.ConnectionFailed, "bad request") //nolint:errcheck // the client may be gone
		return
	}
	host := string(p[4 : 4+n])
	port := binary.BigEndian.Uint32(p[4+n:])
	nc, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
	if err != nil {
		nch.Reject(ssh.ConnectionFailed, err.Error()) //nolint:errcheck // the client may be gone
		return
	}
	ch, reqs, err := nch.Accept()
	if err != nil {
		nc.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	var wg sync.WaitGroup
	wg.Go(func() {
		io.Copy(ch, nc) //nolint:errcheck // either side closing ends the copy
		ch.CloseWrite() //nolint:errcheck // the channel may already be closed
	})
	io.Copy(nc, ch) //nolint:errcheck // either side closing ends the copy
	nc.Close()
	wg.Wait()
	ch.Close()
}
