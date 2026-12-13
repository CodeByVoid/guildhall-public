// Command guild-signer implements the root-owned signing helper and signerd daemon
// (`prepare`, `cleanup`, `recover`, `serve`; Master Plan Part 20.0 R2/R4, C17, Dev Plan §21.7).
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	os.Exit(Run(ctx, os.Args[1:], DefaultRuntime()))
}
