package server

import (
	"bytes"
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
	id, err := s.store.MyPictureID(ctx)
	if err != nil || id == "" {
		return &Me{Name: s.user}, err
	}
	return &Me{Name: s.user, Picture: "/api/me/picture?v=" + id}, nil
}

func (s *Server) myPicture(w http.ResponseWriter, r *http.Request) {
	p, err := s.store.MyPicture(r.Context())
	if err != nil {
		slog.Error("read the user's picture", "error", err)
		respondError(w, http.StatusInternalServerError, "could not read the picture")
		return
	}
	if p == nil {
		http.NotFound(w, r)
		return
	}
	servePicture(w, r, p.ID, p.Type, bytes.NewReader(p.Data))
}

func (s *Server) putMyPicture(w http.ResponseWriter, r *http.Request) {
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
	if err := s.store.SetMyPicture(ctx, p); err != nil {
		return nil, err
	}
	me, err := s.me(ctx)
	if err == nil {
		s.publish(update{Type: "me", Me: me})
	}
	return me, err
}
