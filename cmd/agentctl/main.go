// Command agentctl is the command-line client for agentd.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"projectforge/modules/agentboard/ctl"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	os.Exit(ctl.Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
