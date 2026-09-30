//go:build unix

package main

import "syscall"

// sysProcAttr places the child in its own process group. A verification run can
// be interrupted while TLC holds a state directory open; with its own group the
// interrupt reaches the JVM and its helpers rather than leaving them behind.
func sysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
