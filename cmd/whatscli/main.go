package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/XelaJr/WhatsCLI/internal/cli"
)

var version = "0.1.0"

func main() {
	// Private by default, including files created by linked native libraries.
	syscall.Umask(0077)
	_ = syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	exit := cli.Run(ctx, os.Args[1:], version)
	stop()
	os.Exit(exit)
}
