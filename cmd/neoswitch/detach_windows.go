//go:build windows

package main

import (
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// daemonWorkDir is the daemon's working directory. Windows keeps a directory its process is working in from being removed, so the daemon must not hold its state folder, which is temporary in tests, as its working directory.
func daemonWorkDir(string) string {
	return os.TempDir()
}

// detach starts the daemon outside the hook's process group and away from the terminal's console, so closing the terminal or ending the hook's process group does not take the daemon down with it. CREATE_NO_WINDOW gives it a console without a window, which the console programs it starts, such as agy, inherit; with DETACHED_PROCESS it would have none, and Windows would open a visible window for each of them.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
		HideWindow:    true,
	}
}
