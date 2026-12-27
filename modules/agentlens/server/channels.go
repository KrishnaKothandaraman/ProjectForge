package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"

	pb "projectforge/modules/agentboard/gen/agentboard/v1"
	"projectforge/modules/agentlens/store"
	"projectforge/modules/todos"
)

// Channel is what the browser needs to know about a channel.
type Channel struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	TodoID    string   `json:"todoId"`
	TodoTitle string   `json:"todoTitle"`
	Members   []string `json:"members"`
}

// Todo is an agenda to choose for a channel.
type Todo struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Body  string `json:"body"` // Markdown.
}

// allTodos returns the todos that can be read. One bad file must not hide the
// others.
func (s *Server) allTodos() []todos.Todo {
	list, err := s.todos.List()
	if err != nil {
		slog.Warn("some todos cannot be read", "error", err)
	}
	return list
}

func (s *Server) listTodos(w http.ResponseWriter, _ *http.Request) {
	open := []Todo{}
	for _, t := range s.allTodos() {
		if t.Status != "done" {
			open = append(open, Todo{t.ID, t.Title, t.Body})
		}
	}
	respond(w, http.StatusOK, open)
}

// channels returns every channel, by name.
func (s *Server) channels(ctx context.Context) ([]Channel, error) {
	stored, err := s.store.Channels(ctx)
	if err != nil {
		return nil, err
	}
	channels := []Channel{}
	titles := map[string]string{}
	if len(stored) > 0 {
		for _, t := range s.allTodos() {
			titles[t.ID] = t.Title
		}
	}
	for _, c := range stored {
		channels = append(channels, Channel{c.ID, c.Name, c.TodoID, titles[c.TodoID], c.Members})
	}
	return channels, nil
}

func (s *Server) channel(ctx context.Context, match func(store.Channel) bool) (*store.Channel, error) {
	channels, err := s.store.Channels(ctx)
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(channels, match); i >= 0 {
		return &channels[i], nil
	}
	return nil, nil
}

func (s *Server) channelByID(ctx context.Context, id string) (*store.Channel, error) {
	return s.channel(ctx, func(c store.Channel) bool { return c.ID == id })
}

// respondChannel tells all browsers about the channels and answers with one.
func (s *Server) respondChannel(w http.ResponseWriter, r *http.Request, status int, id string) {
	s.mu.Lock()
	channels, err := s.channels(r.Context())
	if err == nil {
		s.publish(update{Type: "channels", Channels: channels})
	}
	s.mu.Unlock()
	i := slices.IndexFunc(channels, func(c Channel) bool { return c.ID == id })
	if err != nil || i < 0 {
		slog.Error("list channels", "error", err)
		respondError(w, http.StatusInternalServerError, "could not read channels")
		return
	}
	respond(w, status, channels[i])
}

// members checks a choice of agents. The root agent is in every channel.
func (s *Server) members(chosen []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var members []string
	usable := map[string]bool{}
	for _, a := range s.known {
		usable[a.ID] = !a.Deleted
		if a.ParentID == "" && !a.Deleted {
			members = append(members, a.ID)
		}
	}
	for _, id := range chosen {
		if !usable[id] {
			return nil, fmt.Errorf("there is no agent %q", id)
		}
		if !slices.Contains(members, id) {
			members = append(members, id)
		}
	}
	if len(members) == 0 {
		return nil, errors.New("the agents are not known yet; try again when agentd is connected")
	}
	return members, nil
}

var channelName = regexp.MustCompile(`^[\p{L}\p{N}_-]{1,80}$`)

func (s *Server) createChannel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name   string `json:"name"`
		TodoID string `json:"todoId"`
		Todo   *struct {
			Title string `json:"title"`
			Body  string `json:"body"`
		} `json:"todo"`
		Members []string `json:"members"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*maxText)).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request")
		return
	}
	name := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(body.Name), "#"))
	if !channelName.MatchString(name) {
		respondError(w, http.StatusBadRequest, "a channel name has up to 80 letters, digits, hyphens and underscores")
		return
	}
	members, err := s.members(body.Members)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Check everything before creating a todo, and let nobody take the name
	// in between.
	s.creating.Lock()
	defer s.creating.Unlock()
	taken, err := s.channel(r.Context(), func(c store.Channel) bool { return c.Name == name })
	if err != nil {
		slog.Error("list channels", "error", err)
		respondError(w, http.StatusInternalServerError, "could not read channels")
		return
	}
	if taken != nil {
		respondError(w, http.StatusConflict, store.ErrNameTaken.Error())
		return
	}
	var todo todos.Todo
	if body.Todo != nil {
		if strings.TrimSpace(body.Todo.Title) == "" {
			respondError(w, http.StatusBadRequest, "the agenda needs a title")
			return
		}
		todo, err = s.todos.Create(body.Todo.Title, body.Todo.Body)
	} else {
		list := s.allTodos()
		i := slices.IndexFunc(list, func(t todos.Todo) bool { return t.ID == body.TodoID })
		if i < 0 {
			respondError(w, http.StatusBadRequest, "there is no such agenda")
			return
		}
		todo = list[i]
	}
	if err == nil {
		_, err = s.todos.OpenWorkspace(todo)
	}
	c := &store.Channel{Name: name, TodoID: todo.ID, Members: members}
	if err == nil {
		err = s.store.AddChannel(r.Context(), c)
	}
	if err != nil {
		slog.Error("create channel", "error", err)
		respondError(w, http.StatusInternalServerError, "could not create the channel: "+err.Error())
		return
	}
	s.respondChannel(w, r, http.StatusCreated, c.ID)
}

func (s *Server) updateChannel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Members []string `json:"members"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxText)).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request")
		return
	}
	members, err := s.members(body.Members)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	c, err := s.channelByID(r.Context(), r.PathValue("id"))
	if err == nil && c == nil {
		respondError(w, http.StatusNotFound, "no such channel")
		return
	}
	if err == nil {
		err = s.store.SetMembers(r.Context(), c.ID, members)
	}
	if err != nil {
		slog.Error("update channel", "error", err)
		respondError(w, http.StatusInternalServerError, "could not update the channel")
		return
	}
	s.respondChannel(w, r, http.StatusOK, c.ID)
}

func (s *Server) agentName(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.known {
		if a.ID == id {
			return a.Name
		}
	}
	return id
}

// recipients returns the agents that agentd says have a message.
func (s *Server) recipients(m *pb.Message) (recipients []store.Recipient) {
	for _, d := range m.Deliveries {
		recipients = append(recipients, store.Recipient{AgentID: d.AgentId, Name: s.agentName(d.AgentId)})
	}
	return recipients
}

var (
	errNobody = errors.New("every agent in this channel is stopped")
	// errUnwanted is not a failure: the message stays here, for the user.
	errUnwanted = errors.New("every agent in this channel has unsubscribed")
)

// address works out who gets a message of ours, and what agentd is to tell them.
func (s *Server) address(ctx context.Context, m *store.Message) (*pb.SendMessageRequest, error) {
	req := &pb.SendMessageRequest{RecipientAgentIds: []string{m.Conversation}, Text: m.Text}
	files, err := s.store.Paths(ctx, m)
	if err != nil {
		return nil, err
	}
	req.Files = files
	if m.ThreadID != "" {
		quote, err := s.quote(ctx, m.ThreadID)
		if err != nil {
			return nil, err
		}
		req.Text = quote + req.Text
	}
	channel, err := s.channelByID(ctx, m.Conversation)
	if err != nil {
		return nil, err
	}
	if channel == nil {
		req.Text += s.handOver(m, "$AGENTD_AGENT_ID")
		return req, nil
	}
	req.Text += s.handOver(m, channel.Name)
	req.Context, req.RecipientAgentIds = "#"+channel.Name, nil
	unsubscribed, err := s.store.Unsubscribed(ctx, channel.ID, m.ThreadID)
	if err != nil {
		return nil, err
	}
	// agentd refuses the whole message if one of the agents cannot get it.
	var names, all []string
	s.mu.Lock()
	for _, a := range s.known {
		if !a.Deleted {
			all = append(all, a.Name)
		}
	}
	tags := tagged(m.Text, all)
	for _, a := range s.known {
		if slices.Contains(channel.Members, a.ID) && !a.Deleted && a.State != "stopped" {
			names = append(names, a.Name)
			if !unsubscribed[a.ID] || tags[a.Name] {
				req.RecipientAgentIds = append(req.RecipientAgentIds, a.ID)
			}
		}
	}
	s.mu.Unlock()
	if len(names) == 0 {
		return nil, errNobody
	}
	if len(req.RecipientAgentIds) == 0 {
		return nil, errUnwanted
	}
	reached, err := s.store.Reached(ctx, channel.ID)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(req.RecipientAgentIds, func(id string) bool { return !slices.Contains(reached, id) }) {
		person, err := s.person(ctx)
		if err != nil {
			return nil, err
		}
		req.Text = s.introduce(channel, person, names) + req.Text
	}
	return req, nil
}

// introduce explains a channel to agents that do not know it yet. When agents have
// to learn something new here, an upgrade of the database can set introduced again.
func (s *Server) introduce(c *store.Channel, person store.Profile, names []string) string {
	agenda := c.TodoID
	list := s.allTodos()
	if i := slices.IndexFunc(list, func(t todos.Todo) bool { return t.ID == c.TodoID }); i >= 0 {
		agenda = fmt.Sprintf("%q, in %s", list[i].Title, list[i].Path)
	}
	owner, address := "the operator", ""
	if person.Name != "" {
		owner = mention(person.Name) + ", the human you work for,"
	}
	if person.Tag != "" {
		address = " Address " + callName(person) + " in the same way, as " + mention(person.Tag) + "."
	}
	// Agents have $AGENTD_AGENT_ID in their environment.
	return fmt.Sprintf(`[About #%s, for those who do not know this yet: it is a channel of %s with %s.
Agenda: %s
Workspace: %s
Everyone in the channel gets every message and every reply, unless they unsubscribe. Answer with agentctl reply. Put @ and a name in your text to address one member.%s
To start a message of your own here, use agentctl send --context "#%s" --to "Name,Other Name" with every member.
To get no more of a thread that does not concern you, run: curl -sS -X DELETE "%s/api/subscriptions/THREAD_ID/$AGENTD_AGENT_ID". THREAD_ID is the message that the thread is about, as given at the top of the operator's messages in it. The operator still reaches you there with @ and your name. With PUT instead of DELETE you get it again. For the whole channel, the ID is %s.]

`, c.Name, owner, strings.ReplaceAll(strings.Join(names, ", "), "@", ""), strings.ReplaceAll(agenda, "@", ""), s.todos.Workspace(c.TodoID), address, c.Name, s.URL, c.ID)
}
