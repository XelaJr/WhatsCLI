//go:build unix

package main

import "syscall"

func init() {
	// Private by default, including files created by linked native libraries.
	syscall.Umask(0077)
	_ = syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{})
}
