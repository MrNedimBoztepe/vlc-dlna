//go:build windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000

func hideWindow(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow} }

func devOf(fi os.FileInfo) uint64 { return 0 }

func restartSelf() {
	c := exec.Command(selfPath(), os.Args[1:]...)
	hideWindow(c)
	c.Start()
}

func startDetached(exe string) error {
	c := exec.Command(exe)
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow | 0x00000008} // DETACHED_PROCESS
	return c.Start()
}
