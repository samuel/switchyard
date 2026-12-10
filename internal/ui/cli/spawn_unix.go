//go:build unix

package cli

import (
	"os"
	"os/exec"
	"syscall"
)

// spawnProcess starts this program with args in a new session, so it outlives the
// terminal and doesn't get its signals.
func spawnProcess(args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
