package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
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
func pictureURL(agentID, pictureID string) string {
	if pictureID == "" {
		return ""
	}
	return "/api/agents/" + url.PathEscape(agentID) + "/picture?v=" + url.QueryEscape(pictureID)
}

func (s *Server) picture(w http.ResponseWriter, r *http.Request) {
	s.sendPicture(w, r, r.PathValue("id"))
}

// sendPicture answers with the picture of an agent, or of the user for "".
func (s *Server) sendPicture(w http.ResponseWriter, r *http.Request, agentID string) {
	p, err := s.store.Picture(r.Context(), agentID)
	if err != nil {
		slog.Error("read a picture", "agent", agentID, "error", err)
		respondError(w, http.StatusInternalServerError, "could not read the picture")
		return
	}
	if p == nil || len(p.Data) == 0 || !slices.Contains(inlineTypes, p.Type) {
		http.NotFound(w, r)
		return
	}
	servePicture(w, r, p.ID, p.Type, bytes.NewReader(p.Data))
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

// putPicture goes through agentd, like agentctl picture, so that the latest change
// wins. The profile gets its copy from there.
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
	s.respondAgent(w, resp.GetAgent(), err)
}

func (s *Server) patchAgent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !fromOperator(w, r) {
		return
	}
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
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxProfileJSON)).Decode(&body)
	forAgentd := body.Name != nil || body.BudgetUSD != nil || body.ResetSpent
	if err != nil || body.Personality == nil && !forAgentd {
		respondError(w, http.StatusBadRequest, "send JSON with a name, a personality, a budgetUsd in dollars or resetSpent")
		return
	}
	change := profileChange{Personality: body.Personality}
	if err := change.check(); err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	var changed *pb.Agent
	if forAgentd {
		resp, err := s.agents.UpdateAgent(r.Context(), &pb.UpdateAgentRequest{AgentId: id, Name: body.Name, BudgetUsd: body.BudgetUSD, ResetSpent: body.ResetSpent})
		if err != nil {
			s.respondAgent(w, nil, err)
			return
		}
		changed = resp.Agent
	}
	if body.Personality != nil {
		if _, err := s.changeProfile(r.Context(), id, change); err != nil {
			respondProfileError(w, err)
			return
		}
	}
	if changed != nil {
		s.respondAgent(w, changed, nil)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.known {
		if a.ID == id {
			respond(w, http.StatusOK, a)
		}
	}
}

// respondAgent answers a change in agentd. The new state also reaches every browser
// as an event from agentd.
func (s *Server) respondAgent(w http.ResponseWriter, a *pb.Agent, err error) {
	switch status.Code(err) {
	case codes.OK:
		s.mu.Lock()
		agent, _ := s.adopt(a)
		s.mu.Unlock()
		respond(w, http.StatusOK, agent)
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
