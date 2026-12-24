//go:build windows

package daemon

import (
	"errors"
	"strconv"

	"golang.org/x/sys/windows"
)

// stillActive is the exit code GetExitCodeProcess reports while a process has not exited (STATUS_PENDING, also returned by GetExitCodeProcess for running processes).
const stillActive = 259

// processAlive reports whether pid names a running process. On Windows the Unix signal-0 probe is unavailable, so liveness comes from the process handle. A process that exists but cannot be opened (for example a protected system process) counts as alive, and a process whose exit state cannot be read counts as alive too: wrongly keeping a session briefly is safer than dropping a live window and removing the project's settings under it.
func processAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer windows.CloseHandle(handle)
	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err != nil {
		return true
	}
	return code == stillActive
}

// processIdentity returns the process creation time of pid. Together with the PID it tells a process from a later one that reused the same PID, so a dead session is not kept alive by an unrelated new process. ok is false when the creation time cannot be read; the caller then falls back to liveness alone.
func processIdentity(pid int) (string, bool) {
	if pid <= 1 {
		return "", false
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(handle)
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return "", false
	}
	return strconv.FormatInt(creation.Nanoseconds(), 10), true
}
