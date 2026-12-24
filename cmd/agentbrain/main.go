// agentbrain keeps what coding agents discover during real work and gives the
// few entries that matter to the next agent, in any repository and harness.
package main

import (
	"os"

	"github.com/TysonLabs/agentctl/internal/brain/cli"
)

// version is injected at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	cli.Version = version
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
