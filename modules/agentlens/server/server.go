// Package server is the AgentLens backend. It stores conversations, exchanges
// messages with agentd and pushes changes to browsers.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentlens/store"
)

// Agent is what the browser needs to know about an agent.
type Agent struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	ParentID    string  `json:"parentId"`
	State       string  `json:"state"`
	StateReason string  `json:"stateReason"`
	CostUSD     float64 `json:"costUsd"`
	BudgetUSD   float64 `json:"budgetUsd"`
}

// Step is one thing an agent did in its latest turn.
type Step struct {
	Kind string `json:"kind"` // text, tool or error
	Text string `json:"text"`
}

// update is pushed to browsers. Only the fields of its type are set.
type update struct {
	Type      string            `json:"type"` // state, message, agents or steps
	Connected bool              `json:"connected"`
	Agents    []Agent           `json:"agents,omitempty"`
	Steps     map[string][]Step `json:"steps,omitempty"`
	Message   *store.Message    `json:"message,omitempty"`
}

const (
	maxSteps    = 100
	maxText     = 100_000
	pageSize    = 100
	pingEvery   = 20 * time.Second
	clientQueue = 256
)

type Server struct {
	store    *store.Store
	agents   pb.AgentServiceClient
	static   fs.FS
	outbox   chan struct{} // signals a new pending message
	retry    time.Duration
	shutdown context.Context

	mu        sync.Mutex
	clients   map[chan []byte]bool
	connected bool
	known     []Agent
	steps     map[string][]Step
}

// New creates a server. ctx ends open browser streams.
func New(ctx context.Context, st *store.Store, agents pb.AgentServiceClient, static fs.FS) *Server {
	return &Server{
		store: st, agents: agents, static: static, shutdown: ctx, retry: time.Second,
		outbox: make(chan struct{}, 1), clients: map[chan []byte]bool{}, steps: map[string][]Step{},
	}
}

// Handler serves the API and the web app.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("GET /api/conversations/{id}/messages", s.listMessages)
	mux.HandleFunc("POST /api/conversations/{id}/messages", s.postMessage)
	mux.HandleFunc("GET /", s.app)
	return localOnly(http.NewCrossOriginProtection().Handler(mux))
}

// localOnly refuses requests for other host names. Together with the
// cross-origin check it keeps websites the user visits from driving agents.
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if ip := net.ParseIP(strings.Trim(host, "[]")); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			http.Error(w, "AgentLens only answers to localhost", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// app serves the web app. It is installed separately and may change while the
// server runs, so browsers must check for a new version.
func (s *Server) app(w http.ResponseWriter, r *http.Request) {
	if _, err := fs.Stat(s.static, "index.html"); err != nil {
		http.Error(w, "The AgentLens web app is not installed. See the AgentLens section of the ProjectForge README.", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.FileServerFS(s.static).ServeHTTP(w, r)
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func respondError(w http.ResponseWriter, status int, message string) {
	respond(w, status, map[string]string{"error": message})
}

func (s *Server) listMessages(w http.ResponseWriter, r *http.Request) {
	var before int64
	if text := r.URL.Query().Get("before"); text != "" {
		var err error
		if before, err = strconv.ParseInt(text, 10, 64); err != nil {
			respondError(w, http.StatusBadRequest, "before must be a number")
			return
		}
	}
	messages, err := s.store.Messages(r.Context(), r.PathValue("id"), before, pageSize)
	if err != nil {
		slog.Error("list messages", "error", err)
		respondError(w, http.StatusInternalServerError, "could not read messages")
		return
	}
	respond(w, http.StatusOK, messages)
}

func (s *Server) postMessage(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*maxText)).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if strings.TrimSpace(body.Text) == "" || len(body.Text) > maxText {
		respondError(w, http.StatusBadRequest, "a message needs between 1 and 100,000 characters")
		return
	}
	id := r.PathValue("id")
	if !s.isKnown(id) {
		respondError(w, http.StatusNotFound, "no such agent")
		return
	}
	m, err := s.store.AddOwn(r.Context(), id, body.Text)
	if err != nil {
		slog.Error("store message", "error", err)
		respondError(w, http.StatusInternalServerError, "could not store the message")
		return
	}
	s.publishMessage(m)
	select {
	case s.outbox <- struct{}{}:
	default:
	}
	respond(w, http.StatusCreated, m)
}

func (s *Server) isKnown(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.known {
		if a.ID == id {
			return true
		}
	}
	return false
}

// events streams updates to one browser, beginning with the full state.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	control := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	queue := make(chan []byte, clientQueue)
	s.mu.Lock()
	first, _ := json.Marshal(update{Type: "state", Connected: s.connected, Agents: s.known, Steps: s.steps})
	s.clients[queue] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.clients, queue)
		s.mu.Unlock()
	}()
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	send := func(format, data string) bool {
		_, err := w.Write([]byte(format + data + "\n\n"))
		return errors.Join(err, control.Flush()) == nil
	}
	for ok := send("data: ", string(first)); ok; {
		select {
		case data, open := <-queue:
			ok = open && send("data: ", string(data))
		case <-ping.C:
			ok = send(": ping", "")
		case <-r.Context().Done():
			return
		case <-s.shutdown.Done():
			return
		}
	}
}

// publish sends an update to every browser. s.mu must be held.
func (s *Server) publish(u update) {
	u.Connected = s.connected
	data, err := json.Marshal(u)
	if err != nil {
		slog.Error("encode update", "error", err)
		return
	}
	for queue := range s.clients {
		select {
		case queue <- data:
		default:
			// Too far behind. Dropping it makes the browser reconnect and
			// load everything again.
			delete(s.clients, queue)
			close(queue)
		}
	}
}

func (s *Server) publishMessage(m *store.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.publish(update{Type: "message", Message: m})
}
