// Package guestbin carries the sandbox helper inside the daemon binary, so
// installing agentbox is copying one file.
package guestbin

import (
	"embed"
	"fmt"
)

// The helpers are built by `make guest`. "all:" keeps the directory embeddable
// before they exist, so the module still compiles from a fresh checkout.
//
//go:embed all:bin
var files embed.FS

func normalize(arch string) string {
	switch arch {
	case "amd64", "x86_64":
		return "amd64"
	case "arm64", "aarch64":
		return "arm64"
	}
	return ""
}

// For returns the helper for a Linux image of the given architecture.
func For(arch string) ([]byte, error) {
	a := normalize(arch)
	if a == "" {
		return nil, fmt.Errorf("no sandbox helper for architecture %q", arch)
	}
	b, err := files.ReadFile("bin/agentbox-guest-linux-" + a)
	if err != nil {
		return nil, fmt.Errorf("the sandbox helper for linux/%s is not built into this binary: run `make guest` and rebuild", a)
	}
	return b, nil
}
