//go:build !unix

package daemon

import (
	"log/slog"
	"net"
)

// Supported reports whether the daemon runs on this platform.
const Supported = false

func privateDir(string) error { return ErrUnsupported }

func checkDir(string, bool) error { return ErrUnsupported }

type fileLock struct{}

func lock(string) (*fileLock, error) { return nil, ErrUnsupported }

func (*fileLock) release() error { return nil }

type peerListener struct {
	net.Listener
	log *slog.Logger
}
