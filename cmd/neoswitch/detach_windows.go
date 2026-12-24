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

// detach starts the daemon without a console of its own and outside the hook's process group, so closing the terminal or ending the hook's process group does not take the daemon down with it.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
		HideWindow:    true,
	}
}
