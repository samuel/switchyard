//go:build unix && !linux && !darwin && !freebsd && !dragonfly

package daemon

import "errors"

func fdPeerUID(int) (int, error) {
	return -1, errors.New("peer credentials are not supported on this platform")
}
