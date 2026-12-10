package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

// maxSocketPath is the longest socket path used; sun_path holds 104 bytes on macOS and
// 108 on Linux.
const maxSocketPath = 100

// SocketName is the socket's file name.
const SocketName = "d.sock"

// SocketOptions choose the socket path.
type SocketOptions struct {
	// Override is the configured socket path, used as is.
	Override string
	// RunDir is the per-user runtime directory (paths.Dirs.Run); empty if there is none.
	RunDir string
	// TempDir holds the fallback directory; default /tmp.
	TempDir string
}

// SocketPath returns the socket path, creating its directory. It is RunDir/d.sock unless
// that is too long or the directory is unusable; then it is /tmp/switchyard-<uid>/d.sock,
// whose directory must belong to the user and be private.
func SocketPath(opts SocketOptions) (string, error) {
	if opts.Override != "" {
		if err := os.MkdirAll(filepath.Dir(opts.Override), 0o700); err != nil {
			return "", fmt.Errorf("socket directory: %w", err)
		}
		return opts.Override, nil
	}
	if opts.RunDir != "" {
		p := filepath.Join(opts.RunDir, SocketName)
		if len(p) <= maxSocketPath && os.MkdirAll(opts.RunDir, 0o700) == nil && privateDir(opts.RunDir) == nil {
			return p, nil
		}
	}
	tmp := opts.TempDir
	if tmp == "" {
		tmp = "/tmp"
	}
	dir := filepath.Join(tmp, "switchyard-"+strconv.Itoa(os.Getuid()))
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("socket directory: %w", err)
	}
	if err := privateDir(dir); err != nil {
		return "", err
	}
	p := filepath.Join(dir, SocketName)
	if len(p) > maxSocketPath {
		return "", fmt.Errorf("socket path %s is longer than %d bytes", p, maxSocketPath)
	}
	return p, nil
}

// lockPath returns the lock file next to socket.
func lockPath(socket string) string {
	return socket + ".lock"
}
