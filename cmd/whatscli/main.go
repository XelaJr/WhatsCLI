package main

import (
	"os"
	"runtime/debug"
	"strings"

	"github.com/XelaJr/WhatsCLI/internal/cli"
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
	os.Exit(cli.RunMain(os.Args[1:], buildVersion))
}
