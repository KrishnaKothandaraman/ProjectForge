package server

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

// healthTimeout is shorter than browsers wait for the answer.
const healthTimeout = 2 * time.Second

// Health says which parts work. That it arrives at all says that this server runs.
type Health struct {
	Database bool `json:"database"`
	Agentd   bool `json:"agentd"`
}

// health asks both now, since a part can hang without closing its connection.
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), healthTimeout)
	defer cancel()
	agentd := make(chan error, 1)
	go func() {
		_, err := s.agents.GetAccountLimits(ctx, &pb.GetAccountLimitsRequest{}) // It has them in memory.
		agentd <- err
	}()
	database := s.store.Check(ctx)
	if database != nil && r.Context().Err() == nil {
		slog.Error("the database does not answer", "error", database)
	}
	err := <-agentd
	w.Header().Set("Cache-Control", "no-store")
	respond(w, http.StatusOK, Health{
		Database: database == nil,
		Agentd:   err == nil || status.Code(err) == codes.Unimplemented, // An older agentd answers too.
	})
}
