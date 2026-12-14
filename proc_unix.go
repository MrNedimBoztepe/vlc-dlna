//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

func hideWindow(c *exec.Cmd) {}

func devOf(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev)
	}
	return 0
}

func restartSelf() {
	exe := selfPath()
	syscall.Exec(exe, append([]string{exe}, os.Args[1:]...), os.Environ())
}

// startDetached starts the server in its own session so it outlives the caller.
func startDetached(exe string) error {
	c := exec.Command(exe)
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return c.Start()
}
