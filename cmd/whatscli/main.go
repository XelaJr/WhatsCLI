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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	exit := cli.Run(ctx, os.Args[1:], version)
	stop()
	os.Exit(exit)
}
