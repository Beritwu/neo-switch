//go:build !unix && !windows

package main

import "os/exec"

func daemonWorkDir(dir string) string {
	return dir
}

func detach(*exec.Cmd) {}
