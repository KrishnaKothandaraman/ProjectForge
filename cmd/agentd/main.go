// Command agentd is the Agentboard daemon.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"projectforge/modules/agentboard/agentd"
	"projectforge/modules/agentboard/store"
)

func main() {
	state := agentd.DefaultStateDir()
	socket := flag.String("socket", agentd.DefaultSocket(), "unix socket to listen on")
	database := flag.String("db", filepath.Join(state, "agentd.db"), "SQLite database")
	config := flag.String("config", filepath.Join(state, "config.json"), "configuration file, optional")
	saved := flag.String("check", "", "only check whether this file accounts for the removed fields in the database, as "+store.SavedFields+" next to it must")
	flag.Parse()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if *saved != "" {
		if err := store.CheckRemoved(ctx, *database, *saved); err != nil {
			fmt.Fprintln(os.Stderr, "agentd:", err)
			os.Exit(1)
		}
		return
	}
	cfg, err := agentd.LoadConfig(*config)
	if err == nil {
		err = agentd.Serve(ctx, cfg, *socket, *database, func() { slog.Info("agentd is ready", "socket", *socket) })
	}
	if err != nil {
		slog.Error("agentd failed", "error", err)
		os.Exit(1)
	}
}
