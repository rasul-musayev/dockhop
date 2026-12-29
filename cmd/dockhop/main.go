// Command dockhop exposes a remote Docker daemon on a local endpoint over SSH.
package main

import (
	"os"

	"github.com/rasul-musayev/dockhop/internal/cli"
)

// Set with -ldflags "-X main.version=... -X main.commit=...".
var (
	version = "dev"
	commit  = ""
)

func main() {
	cli.Version = version
	cli.Commit = commit
	os.Exit(cli.Main(os.Args[1:], os.Stdout, os.Stderr))
}
