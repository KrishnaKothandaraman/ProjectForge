package server

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
)

const (
	maxPictureSize = 2 << 20
	maxProfileJSON = 256 << 10 // Room for the longest personality, escaped.
)

// pictureURL changes with the picture, so browsers may keep each one for good.
func pictureURL(a *pb.Agent) string {
	if a.Picture == nil {
		return "" // agentd is older than pictures.
	}
	return "/api/agents/" + url.PathEscape(a.Id) + "/picture?v=" + url.QueryEscape(a.Picture.Id)
}

func (s *Server) picture(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	var picture *pb.Picture
	for _, a := range s.known {
		if a.ID == r.PathValue("id") {
			picture = a.picture
		}
	}
	s.mu.Unlock()
	if picture == nil || !slices.Contains(inlineTypes, picture.Type) {
		http.NotFound(w, r)
		return
	}
	file, err := os.Open(picture.Path)
	if err != nil {
		slog.Error("picture is missing", "agent", r.PathValue("id"), "error", err)
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	servePicture(w, r, picture.Id, picture.Type, file)
}

func servePicture(w http.ResponseWriter, r *http.Request, id, mediaType string, content io.ReadSeeker) {
	header := w.Header()
	header.Set("Content-Type", mediaType)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "no-cache")
	if r.URL.Query().Get("v") == id {
		header.Set("Cache-Control", "private, max-age=31536000, immutable")
	}
	http.ServeContent(w, r, "", time.Time{}, content)
}

// readPicture returns the request body. If it can't be a picture, it answers the
// request and returns false.
func readPicture(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxPictureSize))
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		respondError(w, http.StatusBadRequest, "a picture can have at most 2 MB")
		return nil, false
	}
	if err != nil || len(data) == 0 {
		respondError(w, http.StatusBadRequest, "send the image as the request body")
		return nil, false
	}
	return data, true
}

func (s *Server) putPicture(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.isKnown(id) {
		respondError(w, http.StatusNotFound, "unknown agent")
		return
	}
	data, ok := readPicture(w, r)
	if !ok {
		return
	}
	resp, err := s.agents.SetPicture(r.Context(), &pb.SetPictureRequest{AgentId: id, Picture: &pb.SetPictureRequest_Data{Data: data}})
	respondAgent(w, resp.GetAgent(), err)
}

func (s *Server) patchAgent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.isKnown(id) {
		respondError(w, http.StatusNotFound, "unknown agent")
		return
	}
	var body struct {
		Name        *string  `json:"name"`
		Personality *string  `json:"personality"`
		BudgetUSD   *float64 `json:"budgetUsd"`
		ResetSpent  bool     `json:"resetSpent"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxProfileJSON)).Decode(&body); err != nil || body.Name == nil && body.Personality == nil && body.BudgetUSD == nil && !body.ResetSpent {
		respondError(w, http.StatusBadRequest, "send JSON with a name, a personality, a budgetUsd in dollars or resetSpent")
		return
	}
	resp, err := s.agents.UpdateAgent(r.Context(), &pb.UpdateAgentRequest{AgentId: id, Name: body.Name, Personality: body.Personality, BudgetUsd: body.BudgetUSD, ResetSpent: body.ResetSpent})
	respondAgent(w, resp.GetAgent(), err)
}

// respondAgent answers a change. The new state also reaches every browser as an
// event from agentd.
func respondAgent(w http.ResponseWriter, a *pb.Agent, err error) {
	switch status.Code(err) {
	case codes.OK:
		respond(w, http.StatusOK, toAgent(a))
	case codes.InvalidArgument:
		respondError(w, http.StatusBadRequest, status.Convert(err).Message())
	case codes.AlreadyExists:
		respondError(w, http.StatusConflict, status.Convert(err).Message())
	case codes.NotFound:
		respondError(w, http.StatusNotFound, "unknown agent")
	default:
		slog.Error("change agent", "error", err)
		respondError(w, http.StatusBadGateway, "agentd could not make the change: "+status.Convert(err).Message())
	}
}
