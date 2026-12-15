package main

import (
	"context"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/XelaJr/WhatsCLI/internal/cli"
	"github.com/XelaJr/WhatsCLI/internal/photowindow"
)

// Release builds set version with -X. Local builds use Go's VCS metadata.
var version string

func buildVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return "dev"
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == photowindow.Argument {
		os.Exit(photowindow.Run())
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	exit := cli.Run(ctx, os.Args[1:], buildVersion())
	stop()
	os.Exit(exit)
}
