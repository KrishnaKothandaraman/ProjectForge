package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemovedFields(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	path, file, image := filepath.Join(dir, "agentd.db"), filepath.Join(dir, SavedFields), filepath.Join(dir, "p_1.png")
	check := func(err error, want string) {
		t.Helper()
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %q", err, want)
		}
	}
	check(CheckRemoved(ctx, path, file), "") // There is no database yet.
	s, err := Open(path)
	check(err, "")
	check(s.Close(), "")
	check(os.WriteFile(image, []byte("x"), 0o600), "")
	db, err := sql.Open("sqlite", path)
	check(err, "")
	defer db.Close()
	for id, fields := range map[string]string{
		"a_both":    `"personality":"Dry wit","picture":{"id":"p_1","path":"` + image + `"},`,
		"a_deleted": `"picture":{"id":"p_2","path":"` + image + `"},`,
		"a_lost":    `"picture":{"id":"p_3","path":"/does/not/exist.png"},`,
		"a_none":    ``,
	} {
		_, err := db.Exec(`INSERT INTO agents VALUES (?1, ?1, '', 0, ?1 = 'a_deleted', ?2)`, id, `{`+fields+`"id":"`+id+`","description":"helps"}`)
		check(err, "")
	}
	records := func() (all string) {
		t.Helper()
		check(db.QueryRow(`SELECT group_concat(data, ' ') FROM (SELECT data FROM agents ORDER BY id)`).Scan(&all), "")
		return all
	}
	before := records()

	for saved, want := range map[string]string{
		"":  "the personality of a_both (a_both), the picture of a_both (a_both), the picture of a_deleted (a_deleted)",
		"{": "read " + file,
		`{"a_both":{"personality":true,"picture":"p_1"}}`:                               "has the picture of a_deleted (a_deleted). Nothing",
		`{"a_both":{"picture":"p_1"},"a_deleted":{"picture":"p_2"}}`:                    "has the personality of a_both (a_both). Nothing",
		`{"a_both":{"personality":true,"picture":"old"},"a_deleted":{"picture":"p_2"}}`: "has the picture of a_both (a_both). Nothing",
	} {
		if saved != "" {
			check(os.WriteFile(file, []byte(saved), 0o600), "")
		} else {
			os.Remove(file)
		}
		check(CheckRemoved(ctx, path, file), want)
		_, err := Open(path)
		check(err, want)
		if after := records(); after != before {
			t.Fatalf("refused, but changed the database: %s", after)
		}
	}

	check(os.WriteFile(file, []byte(`{"a_both":{"personality":true,"picture":"p_1"},"a_deleted":{"picture":"p_2"}}`), 0o600), "")
	check(CheckRemoved(ctx, path, file), "")
	if records() != before {
		t.Error("the check changed the database")
	}
	// Once they are gone, the file is not needed.
	for range 2 {
		s, err = Open(path)
		check(err, "")
		agents, err := s.Agents(ctx, true)
		check(err, "")
		if len(agents) != 4 || agents[0].Description != "helps" {
			t.Errorf("agents = %v", agents)
		}
		check(s.Close(), "")
		check(os.RemoveAll(file), "")
	}
	if after := records(); strings.Contains(after, "personality") || strings.Contains(after, "picture") {
		t.Error(after)
	}
	check(CheckRemoved(ctx, path, file), "")
	check(CheckRemoved(ctx, dir, file), "error")
	check(os.Mkdir(file, 0o700), "")
	_, err = db.Exec(`UPDATE agents SET data = '{"personality":"x"}'`)
	check(err, "")
	check(CheckRemoved(ctx, path, file), "is a directory")
}
