// Command agentbox-guest is the helper the daemon installs in every sandbox.
package main

import (
	"os"

	"agentbox/internal/guest"
)

func main() {
	os.Exit(guest.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
