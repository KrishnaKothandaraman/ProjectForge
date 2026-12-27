package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"projectforge/modules/agentlens/store"
)

// quote tells agents which message a thread is about, on one line. Without "@",
// because a name in it must not count as tagging that agent.
func (s *Server) quote(ctx context.Context, root string) (string, error) {
	m, err := s.store.Message(ctx, root)
	if m == nil || err != nil {
		return "", err
	}
	const limit = 200
	quoted := m.Text
	if quoted == "" {
		for _, a := range m.Attachments {
			quoted += a.Name + " "
		}
		for _, item := range m.Todos {
			quoted += item.Title + " "
		}
	}
	text := []rune(strings.Join(strings.Fields(strings.ReplaceAll(quoted, "@", "")), " "))
	if len(text) > limit {
		text = append(text[:limit], '…')
	}
	var author string
	if m.AgentID != "" {
		author = s.agentName(m.AgentID)
	} else {
		person, err := s.person(ctx)
		if err != nil {
			return "", err
		}
		author = mention(person.Name)
	}
	return fmt.Sprintf("[In the thread of message %s from %s: %q]\n\n", root, author, string(text)), nil
}

func (s *Server) showThread(w http.ResponseWriter, r *http.Request) {
	messages, err := s.store.Thread(r.Context(), r.PathValue("id"))
	if err != nil {
		slog.Error("read thread", "error", err)
		respondError(w, http.StatusInternalServerError, "could not read the thread")
		return
	}
	respond(w, http.StatusOK, messages)
}

func (s *Server) readThread(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Number int64 `json:"number"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxText)).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request")
		return
	}
	root, err := s.store.ReadThread(r.Context(), r.PathValue("id"), body.Number)
	if err != nil {
		slog.Error("mark thread as read", "error", err)
		respondError(w, http.StatusInternalServerError, "could not update the thread")
		return
	}
	if root != nil {
		s.publishMessage(root)
	}
	w.WriteHeader(http.StatusNoContent)
}

// addOwn stores a message from the user, in the thread of root if it has one.
func (s *Server) addOwn(ctx context.Context, conversation string, root *store.Message, p *post) (m *store.Message, err error) {
	draft := store.Draft{Text: p.Text, Files: p.files, Todos: p.Todos}
	var changed *store.Message
	if root == nil {
		m, err = s.store.AddOwn(ctx, conversation, draft)
	} else {
		m, changed, err = s.store.AddReply(ctx, root, draft)
	}
	if gone := (*store.ItemGoneError)(nil); errors.As(err, &gone) {
		return nil, &requestError{http.StatusConflict, gone.Error() + ". Remove it to send the message"}
	}
	if err != nil {
		return nil, err
	}
	s.publishMessage(m)
	if changed != nil {
		s.publishMessage(changed)
	}
	s.publishHanded(ctx, m)
	return m, nil
}
