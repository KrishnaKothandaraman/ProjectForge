package server

import (
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// subscribe handles agents that do not want a thread or a channel any more (DELETE)
// or want it again (PUT). They call it themselves, and say who they are.
func (s *Server) subscribe(w http.ResponseWriter, r *http.Request) {
	id, agent, subscribed := r.PathValue("id"), r.PathValue("agent"), r.Method == http.MethodPut
	conversation := id
	m, err := s.store.Message(r.Context(), id)
	if m != nil && m.ThreadID == "" { // Replies have no thread of their own.
		conversation = m.Conversation
	}
	if err == nil {
		channel, channelErr := s.channelByID(r.Context(), conversation)
		if err = channelErr; err == nil && (channel == nil || !slices.Contains(channel.Members, agent)) {
			respondError(w, http.StatusNotFound, "there is no such thread or channel with this agent")
			return
		}
	}
	if err == nil {
		err = s.store.SetSubscribed(r.Context(), id, agent, subscribed)
	}
	if err != nil {
		slog.Error("change subscription", "error", err)
		respondError(w, http.StatusInternalServerError, "could not change the subscription")
		return
	}
	respond(w, http.StatusOK, map[string]bool{"subscribed": subscribed})
}

// tagged returns which names a text addresses with @Name. It follows the rules of
// agentd, which tells the agents whether a message is for them.
func tagged(text string, names []string) map[string]bool {
	found := map[string]bool{}
	for i := range len(text) {
		if text[i] != '@' {
			continue
		}
		// The longest match wins: "@Project X Lead" does not tag "Project X".
		match, rest := "", text[i+1:]
		for _, name := range names {
			if len(name) <= len(match) || len(name) > len(rest) || !strings.EqualFold(rest[:len(name)], name) {
				continue
			}
			next, _ := utf8.DecodeRuneInString(rest[len(name):])
			if !unicode.IsLetter(next) && !unicode.IsDigit(next) {
				match = name
			}
		}
		found[match] = true
	}
	return found
}
