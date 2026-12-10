//go:build !unix

package cli

import "samuelks.com/switchyard/internal/daemon"

func spawnProcess([]string) error { return daemon.ErrUnsupported }
