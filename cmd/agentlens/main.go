// Command agentlens is the AgentLens backend. It serves the web app, which is
// built in the ProjectForce-UI-Monorepo repository, on this machine.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentlens/server"
	"projectforge/modules/agentlens/store"
	"projectforge/modules/todos"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "profile" {
		if err := profile(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "agentlens:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "saved-fields" {
		if err := savedFields(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "agentlens:", err)
			os.Exit(1)
		}
		return
	}
	port := flag.Int("port", 7717, "port on 127.0.0.1")
	socket := flag.String("agentd", filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "agentboard", "agentd.sock"), "agentd's unix socket")
	database := flag.String("db", defaultDatabase(), "SQLite database")
	app := flag.String("web", "/opt/apps/runtime/agentlens-web", "directory with the built web app")
	agendas := flag.String("todos", "", "directory with the todos, next to their workspaces (default ~/.agents/todos)")
	login := ""
	if u, err := user.Current(); err == nil {
		login = u.Username
	}
	name := flag.String("user", login, "what agents address you with, after @, unless your profile has a tag")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *port, *socket, *database, *app, *agendas, *name); err != nil {
		slog.Error("agentlens failed", "error", err)
		os.Exit(1)
	}
}

func defaultDatabase() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".agents", "agentlens", "agentlens.db")
}

func run(ctx context.Context, port int, socket, database, app, agendas, name string) error {
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.MkdirAll(filepath.Dir(database), 0o700); err != nil {
		return err
	}
	st, err := store.Open(database)
	if err != nil {
		return err
	}
	defer st.Close()
	retry := backoff.DefaultConfig
	retry.MaxDelay = 5 * time.Second // agentd is local, so look for it often.
	conn, err := grpc.NewClient("unix:"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: retry, MinConnectTimeout: time.Second}))
	if err != nil {
		return err
	}
	defer conn.Close()

	s := server.New(ctx, st, pb.NewAgentServiceClient(conn), pb.NewScheduleServiceClient(conn), os.DirFS(app), todos.At(agendas), name)
	s.URL = "http://" + listener.Addr().String()
	var tasks sync.WaitGroup
	tasks.Go(func() { s.Run(ctx) })
	web := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	tasks.Go(func() {
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		web.Shutdown(stop)
	})
	slog.Info("agentlens is ready", "url", s.URL)
	if err := web.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	tasks.Wait()
	return nil
}
