//go:build !windows

package daemon

import (
	"errors"
	"os"
	"syscall"
)

func processAlive(pid int) bool {
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = process.Signal(syscall.Signal(0))
	// EPERM means the process exists but belongs to someone else, which still counts as alive.
	return err == nil || errors.Is(err, syscall.EPERM)
}

// processIdentity is not needed on Unix: signal 0 tells whether the process exists, and Unix daemons do not track process creation times.
func processIdentity(int) (string, bool) { return "", false }
