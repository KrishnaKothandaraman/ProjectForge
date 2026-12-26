package server

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"projectforge/modules/agentlens/store"
)

const maxItemTitle = 500 // Characters.

// listFor finds the chat of a request about its checklist, and who asks: an agent
// that gives its ID, or the user. If the answer is no, it responds itself.
func (s *Server) listFor(w http.ResponseWriter, r *http.Request) (conversation, by string, ok bool) {
	by = r.URL.Query().Get("agent")
	if by == "" && !fromBrowser(r) {
		respondError(w, http.StatusForbidden, "say who you are, with ?agent=$AGENTD_AGENT_ID")
		return "", "", false
	}
	chat := r.PathValue("chat")
	// Agents know a channel by its name.
	channel, err := s.channel(r.Context(), func(c store.Channel) bool { return c.ID == chat || by != "" && c.Name == chat })
	if err != nil {
		slog.Error("list channels", "error", err)
		respondError(w, http.StatusInternalServerError, "could not read channels")
		return "", "", false
	}
	switch {
	case channel != nil && (by == "" || slices.Contains(channel.Members, by)):
		return channel.ID, by, true
	case channel == nil && s.isKnown(chat) && (by == "" || by == chat):
		return chat, by, true
	}
	respondError(w, http.StatusNotFound, "there is no such chat, or you are not in it")
	return "", "", false
}

func (s *Server) showChecklist(w http.ResponseWriter, r *http.Request) {
	conversation, _, ok := s.listFor(w, r)
	if !ok {
		return
	}
	items, err := s.checklist(r.Context(), conversation)
	if err != nil {
		respondListError(w, err)
		return
	}
	respond(w, http.StatusOK, items)
}

func (s *Server) addItem(w http.ResponseWriter, r *http.Request) {
	conversation, by, ok := s.listFor(w, r)
	if !ok {
		return
	}
	// A form, because agents can write one in a shell without quoting for JSON.
	r.Body = http.MaxBytesReader(w, r.Body, maxText)
	title := strings.Join(strings.Fields(r.PostFormValue("title")), " ")
	if title == "" || utf8.RuneCountInString(title) > maxItemTitle {
		respondError(w, http.StatusBadRequest, "a to-do needs a title of at most 500 characters")
		return
	}
	if _, err := s.store.AddItem(r.Context(), conversation, title, by); err != nil {
		respondListError(w, err)
		return
	}
	s.respondChecklist(w, r, http.StatusCreated, conversation)
}

// markItem ticks an item off (PUT). Only the user can open it again (DELETE).
func (s *Server) markItem(w http.ResponseWriter, r *http.Request) {
	conversation, by, ok := s.listFor(w, r)
	if !ok {
		return
	}
	done := r.Method == http.MethodPut
	if !done && by != "" {
		respondError(w, http.StatusForbidden, "only the operator can open a to-do again")
		return
	}
	found := false
	id, err := strconv.ParseInt(r.PathValue("item"), 10, 64)
	if err == nil {
		if found, err = s.store.SetDone(r.Context(), conversation, id, done, by); err != nil {
			respondListError(w, err)
			return
		}
	}
	if !found {
		respondError(w, http.StatusNotFound, "there is no such to-do in this chat")
		return
	}
	s.respondChecklist(w, r, http.StatusOK, conversation)
}

func (s *Server) checklist(ctx context.Context, conversation string) ([]store.Item, error) {
	lists, err := s.store.Checklists(ctx, conversation)
	return append([]store.Item{}, lists[conversation]...), err // Never null.
}

// respondChecklist tells all browsers about a changed list and answers with it.
func (s *Server) respondChecklist(w http.ResponseWriter, r *http.Request, status int, conversation string) {
	s.mu.Lock()
	items, err := s.checklist(r.Context(), conversation)
	if err == nil {
		s.publish(update{Type: "checklists", Checklists: map[string][]store.Item{conversation: items}})
	}
	s.mu.Unlock()
	if err != nil {
		respondListError(w, err)
		return
	}
	respond(w, status, items)
}

func respondListError(w http.ResponseWriter, err error) {
	slog.Error("checklist", "error", err)
	respondError(w, http.StatusInternalServerError, "could not read or change the to-dos")
}
