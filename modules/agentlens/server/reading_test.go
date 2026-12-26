package server

import (
	"fmt"
	"testing"
)

func TestUnread(t *testing.T) {
	e := start(t)
	next := e.watch()
	if u := next("the state", func(u update) bool { return u.Type == "state" }); u.Unread == nil || len(u.Unread) != 0 {
		t.Errorf("first unread = %#v", u.Unread)
	}
	unread := func(want int) {
		t.Helper()
		next(fmt.Sprintf("%d unread", want), func(u update) bool { return u.Type == "unread" && u.Unread["a_chief"] == want })
	}
	put := func(body string, want int) {
		t.Helper()
		if status, data := e.request("PUT", "/api/conversations/a_chief/read", body); status != want {
			t.Errorf("read %s = %d %s, want %d", body, status, data, want)
		}
	}
	m := e.post("hello")
	e.agentd.reply("m_1", e.accepted(m), "Which one?")
	unread(1)
	// A browser that connects later learns the same.
	e.watch()("the state", func(u update) bool { return u.Type == "state" && u.Unread["a_chief"] == 1 })
	put(fmt.Sprintf(`{"number":%d}`, e.messages()[1].Number), 204)
	unread(0)

	put(`nonsense`, 400)
	e.store.Close()
	put(`{"number":1}`, 500)
	e.server.mu.Lock()
	e.server.publishUnread() // Only logs the error.
	e.server.mu.Unlock()
}
