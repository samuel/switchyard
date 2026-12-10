//go:build unix

package daemon

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// Supported reports whether the daemon runs on this platform.
const Supported = true

// privateDir checks that dir is a real directory owned by the user and closed to others.
func privateDir(dir string) error {
	return checkDir(dir, true)
}

// checkDir checks that dir is a real directory owned by the user and, if private is set,
// closed to others.
func checkDir(dir string, private bool) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("socket directory: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.IsDir():
		return fmt.Errorf("socket directory %s is not a directory", dir)
	case !ok || int(st.Uid) != os.Getuid():
		return fmt.Errorf("socket directory %s belongs to another user", dir)
	case private && fi.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("socket directory %s is open to other users (mode %v)", dir, fi.Mode().Perm())
	}
	return nil
}

// fileLock is an exclusive lock on a file, held until release.
type fileLock struct{ f *os.File }

// lock takes the lock file at path, failing with ErrRunning if another process holds it.
func lock(path string) (*fileLock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock file: %w", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil { //nolint:gosec // fds fit in int
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrRunning
		}
		return nil, fmt.Errorf("lock file: %w", err)
	}
	if err := f.Truncate(0); err == nil {
		f.WriteString(strconv.Itoa(os.Getpid()) + "\n") //nolint:errcheck // the pid is informational
	}
	return &fileLock{f: f}, nil
}

func (l *fileLock) release() error { return l.f.Close() }

// peerListener accepts only connections from processes of the same user.
type peerListener struct {
	net.Listener
	log *slog.Logger
}

func (l peerListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		uid, err := peerUID(c)
		if err == nil && uid == os.Getuid() {
			return c, nil
		}
		l.log.Warn("refused connection from another user", "uid", uid, "err", err)
		c.Close()
	}
}

// peerUID returns the user ID of the process on the other end of a Unix socket.
func peerUID(c net.Conn) (int, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return -1, errors.New("not a Unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return -1, err
	}
	uid := -1
	var uerr error
	if err := raw.Control(func(fd uintptr) { uid, uerr = fdPeerUID(int(fd)) }); err != nil { //nolint:gosec // fds fit in int
		return -1, err
	}
	return uid, uerr
}
