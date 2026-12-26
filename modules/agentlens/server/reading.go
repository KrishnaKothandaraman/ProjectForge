package server

import (
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
)

// publishUnread tells browsers how many messages are unread, if that has changed.
// s.mu must be held.
func (s *Server) publishUnread() {
	unread, err := s.store.Unread(s.shutdown)
	if err != nil {
		if s.shutdown.Err() == nil {
			slog.Error("count unread messages", "error", err)
		}
		return
	}
	if s.unread == nil || !maps.Equal(unread, s.unread) {
		s.unread = unread
		s.publish(update{Type: "unread", Unread: unread})
	}
}

func (s *Server) readChat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Number int64 `json:"number"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxText)).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if err := s.store.ReadChat(r.Context(), r.PathValue("id"), body.Number); err != nil {
		slog.Error("mark chat as read", "error", err)
		respondError(w, http.StatusInternalServerError, "could not update the chat")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.publishUnread()
	w.WriteHeader(http.StatusNoContent)
}
