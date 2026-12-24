// Command wormhole moves files, text and connections between two computers
// that share a short code.
package main

import (
	"os"

	"github.com/grunclepug/wormhole/internal/cli"
)

// Version is set at build time with -ldflags "-X main.Version=...".
var Version = "dev"

func main() {
	os.Exit(cli.Main(Version, os.Args[1:]))
}
