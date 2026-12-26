// Command agentd is the Agentboard daemon.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"projectforge/modules/agentboard/agentd"
)

func main() {
	state := agentd.DefaultStateDir()
	socket := flag.String("socket", agentd.DefaultSocket(), "unix socket to listen on")
	database := flag.String("db", filepath.Join(state, "agentd.db"), "SQLite database")
	config := flag.String("config", filepath.Join(state, "config.json"), "configuration file, optional")
	flag.Parse()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	cfg, err := agentd.LoadConfig(*config)
	if err == nil {
		err = agentd.Serve(ctx, cfg, *socket, *database, func() { slog.Info("agentd is ready", "socket", *socket) })
	}
	if err != nil {
		slog.Error("agentd failed", "error", err)
		os.Exit(1)
	}
}
