package server

import "testing"

func TestHealth(t *testing.T) {
	e := start(t)
	check := func(what, want string) {
		t.Helper()
		e.until(what, func() bool {
			code, text := e.request("GET", "/api/health", "")
			return code == 200 && text == want+"\n"
		})
	}
	const fine = `{"database":true,"agentd":true}`
	check("all fine", fine)

	e.agentd.mu.Lock()
	e.agentd.old = true
	e.agentd.mu.Unlock()
	check("an older agentd", fine)

	e.agentd.mu.Lock() // It takes the call, but does not answer.
	check("a hanging agentd", `{"database":true,"agentd":false}`)
	e.agentd.mu.Unlock()
	check("agentd answering again", fine)

	e.grpc.Stop()
	check("a stopped agentd", `{"database":true,"agentd":false}`)
	e.listen()
	check("agentd back", fine)

	e.store.Close()
	check("a broken database", `{"database":false,"agentd":true}`)
}
