package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"slices"

	"projectforge/modules/agentlens/store"
)

// Me is what the browser needs to know about the user.
type Me struct {
	Name    string `json:"name,omitempty"` // Agents address the user with @ and this.
	Picture string `json:"picture"`        // URL, or empty while there is none.
}

// pictureTypes are the ones that agentd takes for agents too.
var pictureTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

func (s *Server) me(ctx context.Context) (*Me, error) {
	p, err := s.person(ctx)
	if err != nil || p.PictureID == "" {
		return &Me{Name: p.Tag}, err
	}
	return &Me{Name: p.Tag, Picture: "/api/me/picture?v=" + p.PictureID}, nil
}

func (s *Server) myPicture(w http.ResponseWriter, r *http.Request) { s.sendPicture(w, r, "") }

func (s *Server) putMyPicture(w http.ResponseWriter, r *http.Request) {
	if !fromOperator(w, r) {
		return
	}
	data, ok := readPicture(w, r)
	if !ok {
		return
	}
	mediaType := http.DetectContentType(data)
	if !slices.Contains(pictureTypes, mediaType) {
		respondError(w, http.StatusBadRequest, "a picture must be a PNG, JPEG, GIF or WebP image")
		return
	}
	hash := sha256.Sum256(data)
	me, err := s.setMyPicture(r.Context(), store.Picture{ID: hex.EncodeToString(hash[:8]), Type: mediaType, Data: data})
	if err != nil {
		slog.Error("store the user's picture", "error", err)
		respondError(w, http.StatusInternalServerError, "could not store the picture")
		return
	}
	respond(w, http.StatusOK, me)
}

// setMyPicture stores and publishes under one lock, so that browsers get
// changes in the order in which they were stored.
func (s *Server) setMyPicture(ctx context.Context, p store.Picture) (*Me, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.store.SetPicture(ctx, "", p); err != nil {
		return nil, err
	}
	me, err := s.me(ctx)
	if err == nil {
		s.publish(update{Type: "me", Me: me})
	}
	return me, err
}
