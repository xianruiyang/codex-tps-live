package main

import (
	codextps "github.com/adenta/codex-tps"
	"os"
	"runtime/debug"
)

func main() {
	// Limit allocation headroom as history grows without imposing a fixed
	// heap ceiling or scheduling periodic forced collections.
	if _, set := os.LookupEnv("GOGC"); !set {
		debug.SetGCPercent(65)
	}
	os.Exit(codextps.RunLive(os.Args[1:], os.Stdout, os.Stderr))
}
