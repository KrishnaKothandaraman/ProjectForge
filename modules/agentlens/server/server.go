// Package server is the AgentLens backend. It stores conversations, exchanges
// messages with agentd and pushes changes to browsers.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentlens/store"
	"projectforge/modules/todos"
)

// Compacting is a compaction that waits for the end of a turn or runs.
type Compacting struct {
	Status string    `json:"status"` // queued or running
	Since  time.Time `json:"since"`
}

// Agent is what the browser needs to know about an agent.
type Agent struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	ParentID    string  `json:"parentId"`
	State       string  `json:"state"`
	StateReason string  `json:"stateReason"`
	CostUSD     float64 `json:"costUsd"`  // In total.
	SpentUSD    float64 `json:"spentUsd"` // Since the last reset; counts against the budget.
	BudgetUSD   float64 `json:"budgetUsd"`
	Deleted     bool    `json:"deleted"`
	Personality string  `json:"personality"`
	Picture     string  `json:"picture"` // URL
	// Zero, and left out, while unknown.
	ContextTokens int64       `json:"contextTokens,omitempty"`
	ContextWindow int64       `json:"contextWindow,omitempty"`
	Compacting    *Compacting `json:"compacting,omitempty"`
	// CompactWindow is the part of ContextWindow that the agent may fill. It
	// compacts shortly before that.
	CompactWindow int64 `json:"compactWindow,omitempty"`

	created time.Time // Zero while unknown.
	extra   *string   // The instructions that agentd has from us. Nil if none, not even empty ones.
}

// Step is one thing an agent did in its latest turn.
type Step struct {
	Kind string `json:"kind"` // text, tool or error
	Text string `json:"text"`
}

// Limit is how much of one usage limit of the account is spent.
type Limit struct {
	Name        string     `json:"name"`
	UsedPercent float64    `json:"usedPercent"`
	ResetsAt    *time.Time `json:"resetsAt,omitempty"` // Afterwards, UsedPercent is out of date.
	ReadAt      *time.Time `json:"readAt,omitempty"`
}

// update is pushed to browsers. Only the fields of its type are set.
type update struct {
	Type      string            `json:"type"` // state, message, agents, channels, steps, limits, schedules, checklists, unread or me
	Connected bool              `json:"connected"`
	Agents    []Agent           `json:"agents,omitempty"`
	Steps     map[string][]Step `json:"steps,omitempty"`
	Message   *store.Message    `json:"message,omitempty"`
	// Empty means unknown, nil that this update is not about them.
	Limits []Limit `json:"limits,omitzero"`
	// Schedules are all scheduled tasks, also when only one has changed.
	Schedules []Schedule `json:"schedules,omitzero"`
	Me        *Me        `json:"me,omitempty"`
	// Chats are the conversations between agents. Only a browser's first
	// update has them; later ones appear with their first message.
	Chats []string `json:"chats,omitempty"`
	// Channels are all channels, also when only one has changed.
	Channels []Channel `json:"channels,omitzero"`
	// UnreadThreads are only in a browser's first update. Later changes come
	// with the message that has the thread.
	UnreadThreads []store.UnreadThread `json:"unreadThreads,omitzero"`
	// Unread counts messages by conversation, for all that have some.
	Unread map[string]int `json:"unread,omitzero"`
	// Checklists are the to-dos by conversation: all in a browser's first update,
	// later only a list that has changed.
	Checklists map[string][]store.Item `json:"checklists,omitzero"`
}

const (
	maxSteps    = 100
	maxText     = 100_000
	pageSize    = 100
	pingEvery   = 20 * time.Second
	clientQueue = 256
)

type Server struct {
	URL string // Where agents find this server. Set it before Run.

	store    *store.Store
	agents   pb.AgentServiceClient
	tasks    pb.ScheduleServiceClient
	static   fs.FS
	todos    todos.Home
	user     string        // Their tag while their profile has none, or empty.
	outbox   chan struct{} // signals a new pending message
	instruct chan struct{} // signals an addition to outdated
	retry    time.Duration
	shutdown context.Context
	creating sync.Mutex // held while creating a channel

	mu        sync.Mutex
	clients   map[chan []byte]bool
	connected bool
	known     []Agent
	steps     map[string][]Step
	limits    []Limit        // never nil
	schedules []Schedule     // never nil
	unread    map[string]int // as last published
	// outdated has the IDs of agents whose instructions agentd must get from us, and
	// "" for the shared ones.
	outdated map[string]bool
}

// New creates a server. ctx ends open browser streams.
func New(ctx context.Context, st *store.Store, agents pb.AgentServiceClient, tasks pb.ScheduleServiceClient, static fs.FS, home todos.Home, user string) *Server {
	return &Server{
		store: st, agents: agents, tasks: tasks, static: static, todos: home, user: user, shutdown: ctx, retry: time.Second,
		outbox: make(chan struct{}, 1), instruct: make(chan struct{}, 1), outdated: map[string]bool{}, clients: map[chan []byte]bool{}, steps: map[string][]Step{},
		limits: []Limit{}, schedules: []Schedule{},
	}
}

// Handler serves the API and the web app.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("GET /api/health", s.health)
	mux.HandleFunc("GET /api/conversations/{id}/messages", s.listMessages)
	mux.HandleFunc("POST /api/conversations/{id}/messages", s.postMessage)
	mux.HandleFunc("PUT /api/conversations/{id}/read", s.readChat)
	mux.HandleFunc("GET /api/attachments/{id}", s.attachment)
	mux.HandleFunc("GET /api/threads/{id}", s.showThread)
	mux.HandleFunc("PUT /api/threads/{id}/read", s.readThread)
	mux.HandleFunc("PUT /api/subscriptions/{id}/{agent}", s.subscribe)
	mux.HandleFunc("DELETE /api/subscriptions/{id}/{agent}", s.subscribe)
	mux.HandleFunc("GET /api/checklists/{chat}", s.showChecklist)
	mux.HandleFunc("POST /api/checklists/{chat}", s.addItem)
	mux.HandleFunc("PUT /api/checklists/{chat}/{item}", s.markItem)
	mux.HandleFunc("DELETE /api/checklists/{chat}/{item}", s.markItem)
	mux.HandleFunc("GET /api/todos", s.listTodos)
	mux.HandleFunc("POST /api/channels", s.createChannel)
	mux.HandleFunc("PUT /api/channels/{id}", s.updateChannel)
	mux.HandleFunc("PATCH /api/agents/{id}", s.patchAgent)
	mux.HandleFunc("GET /api/agents/{id}/picture", s.picture)
	mux.HandleFunc("PUT /api/agents/{id}/picture", s.putPicture)
	mux.HandleFunc("GET /api/profiles", s.findProfiles)
	mux.HandleFunc("PATCH /api/profiles/{id}", s.patchProfile)
	mux.HandleFunc("GET /api/me/picture", s.myPicture)
	mux.HandleFunc("PUT /api/me/picture", s.putMyPicture)
	mux.HandleFunc("GET /api/schedules/preview", s.previewSchedule)
	mux.HandleFunc("POST /api/schedules", s.createSchedule)
	mux.HandleFunc("PATCH /api/schedules/{id}", s.updateSchedule)
	mux.HandleFunc("DELETE /api/schedules/{id}", s.deleteSchedule)
	mux.HandleFunc("POST /api/schedules/{id}/run", s.runSchedule)
	mux.HandleFunc("GET /api/schedules/{id}/runs", s.listRuns)
	mux.HandleFunc("POST /api/schedules/{id}/runs/{run}/resume", s.resumeRun)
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

// inlineTypes are shown by the browser. Other files are downloaded, because HTML
// or SVG from an agent could run scripts that act as the user here.
var inlineTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp", "image/avif"}

func (s *Server) attachment(w http.ResponseWriter, r *http.Request) {
	a, err := s.store.Attachment(r.Context(), r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if a == nil {
		http.NotFound(w, r)
		return
	}
	file, err := os.Open(a.Path)
	if err != nil {
		slog.Error("attachment is missing", "id", a.ID, "error", err)
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	header := w.Header()
	header.Set("Content-Type", a.Type)
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "private, max-age=31536000, immutable")
	if !slices.Contains(inlineTypes, a.Type) {
		header.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": a.Name}))
	}
	http.ServeContent(w, r, "", time.Time{}, file)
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
	id := r.PathValue("id")
	channel, err := s.channelByID(r.Context(), id)
	if err == nil && channel == nil && !s.isKnown(id) {
		err = &requestError{http.StatusNotFound, "no such agent or channel"}
	}
	var p *post
	if err == nil {
		p, err = s.readPost(w, r)
	}
	if err != nil {
		respondPostError(w, err)
		return
	}
	m, err := s.storePost(r.Context(), id, p)
	if err != nil {
		s.store.DiscardFiles(p.files)
		respondPostError(w, err)
		return
	}
	select {
	case s.outbox <- struct{}{}:
	default:
	}
	respond(w, http.StatusCreated, m)
}

// storePost checks a message and stores it to be sent.
func (s *Server) storePost(ctx context.Context, conversation string, p *post) (*store.Message, error) {
	if strings.TrimSpace(p.Text) == "" {
		p.Text = ""
	}
	if p.Text == "" && len(p.files) == 0 && len(p.Todos) == 0 {
		return nil, &requestError{http.StatusBadRequest, "a message needs text, a file or a to-do"}
	}
	if len(p.Text) > maxText {
		return nil, &requestError{http.StatusBadRequest, "a message can have at most 100,000 characters"}
	}
	if len(p.Todos) > maxHanded {
		return nil, &requestError{http.StatusBadRequest, fmt.Sprintf("a message can hand over at most %d to-dos", maxHanded)}
	}
	var root *store.Message
	if p.ThreadID != "" {
		var err error
		if root, err = s.store.Message(ctx, p.ThreadID); err != nil {
			return nil, err
		}
		if root == nil || root.Conversation != conversation || root.ThreadID != "" {
			return nil, &requestError{http.StatusBadRequest, "no such thread in this chat"}
		}
	}
	return s.addOwn(ctx, conversation, root, p)
}

func (s *Server) isKnown(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.known {
		if a.ID == id && !a.Deleted {
			return true
		}
	}
	return false
}

// events streams updates to one browser, beginning with the full state.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	queue := make(chan []byte, clientQueue)
	// Read these under the lock, so that a change is either included or
	// published to this browser.
	s.mu.Lock()
	chats, err := s.store.AgentChats(r.Context())
	channels, channelsErr := s.channels(r.Context())
	threads, threadsErr := s.store.UnreadThreads(r.Context())
	unread, unreadErr := s.store.Unread(r.Context())
	checklists, checklistsErr := s.store.Checklists(r.Context(), "")
	me, meErr := s.me(r.Context())
	first, _ := json.Marshal(update{
		Type: "state", Connected: s.connected, Agents: s.known, Steps: s.steps, Limits: s.limits, Schedules: s.schedules,
		Chats: chats, Channels: channels, UnreadThreads: threads, Unread: unread, Checklists: checklists, Me: me,
	})
	s.clients[queue] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.clients, queue)
		s.mu.Unlock()
	}()
	if err := errors.Join(err, channelsErr, threadsErr, unreadErr, checklistsErr, meErr); err != nil {
		slog.Error("list chats", "error", err)
		respondError(w, http.StatusInternalServerError, "could not read chats")
		return
	}
	control := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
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
	s.publishUnread()
}
