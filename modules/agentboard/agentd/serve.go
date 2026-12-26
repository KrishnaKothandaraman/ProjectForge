package agentd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"

	"google.golang.org/grpc"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentboard/store"
)

// listen opens the unix socket, replacing one left by a dead daemon.
func listen(socket string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		return nil, err
	}
	if conn, err := net.Dial("unix", socket); err == nil {
		conn.Close()
		return nil, fmt.Errorf("agentd is already running on %s", socket)
	}
	if err := os.Remove(socket); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	return listener, os.Chmod(socket, 0o600)
}

// Serve runs the daemon until ctx ends. ready, if set, is called once it accepts
// connections.
func Serve(ctx context.Context, cfg Config, socket, database string, ready func()) error {
	harnesses, err := cfg.BuildHarnesses()
	if err != nil {
		return err
	}
	// Taking the socket first keeps two daemons off one database.
	listener, err := listen(socket)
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
	daemon, err := New(ctx, cfg, socket, filepath.Dir(database), st, harnesses)
	if err != nil {
		return err
	}
	defer daemon.Close()

	server := grpc.NewServer()
	pb.RegisterAgentServiceServer(server, daemon)
	pb.RegisterSessionServiceServer(server, daemon)
	pb.RegisterScheduleServiceServer(server, daemon)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		daemon.Close() // Ends open streams, which GracefulStop waits for.
		server.GracefulStop()
	}()
	if ready != nil {
		ready()
	}
	if err := server.Serve(listener); err != nil {
		return err
	}
	<-stopped
	return nil
}
