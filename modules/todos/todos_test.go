package todos

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCreateAndList(t *testing.T) {
	t.Setenv("AGENTS_HOME", t.TempDir())
	home := At("")
	created, err := home.Create("  Ship\nit: now ", "First line\n---\nstatus: done\n")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(created.Path)
	want := "---\nid: " + created.ID + "\ntitle: Ship it: now\ntype: build\nstatus: open\ncreated_at: " +
		time.Now().Format(time.DateOnly) + "\n---\n\n# Agenda\n\nFirst line\n---\nstatus: done\n"
	if err != nil || string(data) != want {
		t.Fatalf("got %q, %v", data, err)
	}
	os.WriteFile(filepath.Join(home.Todos, "bare.md"), []byte("No front matter\n---\nstatus: done"), 0o644)
	os.WriteFile(filepath.Join(home.Todos, "other.txt"), nil, 0o644)
	list, err := home.List()
	if err != nil || len(list) != 2 {
		t.Fatalf("got %v, %v", list, err)
	}
	for _, todo := range list {
		if todo.ID == "bare" && (todo.Status != "open" || !strings.HasPrefix(todo.Body, "No front matter\n---")) || todo.ID != "bare" && todo != created {
			t.Errorf("got %+v", todo)
		}
	}

	// One bad todo does not hide the others.
	os.WriteFile(filepath.Join(home.Todos, "bad.md"), []byte("---\nid: ../x\n---\n"), 0o644)
	if list, err := home.List(); len(list) != 2 || err == nil || !strings.Contains(err.Error(), "bad.md") {
		t.Errorf("got %v, %v", list, err)
	}
	if _, err := At(filepath.Join(t.TempDir(), "missing")).List(); err == nil {
		t.Error("a missing directory is not an error")
	}
}

func TestWorkspace(t *testing.T) {
	home := At(filepath.Join(t.TempDir(), "todos"))
	todo, err := home.Create("", "")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // The second time it is there already.
		workspace, err := home.OpenWorkspace(todo)
		if err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(workspace, "IMPLEMENTATION.md")
		if target, _ := os.Readlink(link); target != "../../todos/"+todo.ID+".md" {
			t.Errorf("linked to %q", target)
		}
		if data, err := os.ReadFile(link); err != nil || !strings.Contains(string(data), todo.ID) {
			t.Errorf("read %q, %v", data, err)
		}
	}
	link := filepath.Join(home.Workspace(todo.ID), "IMPLEMENTATION.md")
	os.Remove(link)
	os.Symlink("elsewhere", link)
	if _, err := home.OpenWorkspace(todo); err == nil {
		t.Error("accepted a link to another file")
	}
	os.Remove(link)
	os.WriteFile(link, []byte("notes"), 0o644)
	if _, err := home.OpenWorkspace(todo); err == nil {
		t.Error("accepted a file in place of the link")
	}
}
