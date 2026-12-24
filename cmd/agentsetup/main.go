// agentsetup installs a pack of global instructions and skills into the
// coding harnesses on this machine. It is a separate binary because it writes
// to the harnesses' own folders: a person runs it, so keep it off agent
// allowlists.
package main

import (
	"os"

	"github.com/TysonLabs/agentctl/internal/setup/cli"
)

// version is injected at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	cli.Version = version
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
