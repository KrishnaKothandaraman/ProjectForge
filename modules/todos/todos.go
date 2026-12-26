// Package todos reads and creates agenda items and their workspaces. Every front
// end, such as the launcher and AgentLens, shares it.
package todos

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Todo struct {
	ID     string
	Path   string
	Title  string
	Type   string
	Status string
	Body   string // The Markdown below the front matter.
}

// Home is a directory of agent data: the todos and their workspaces.
type Home struct {
	Todos      string
	Workspaces string
}

// DefaultDir returns AGENTS_HOME, or ~/.agents when that is not set.
func DefaultDir() string {
	if value := os.Getenv("AGENTS_HOME"); value != "" {
		return value
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".agents")
}

// At returns the home whose todos are in todoDir. Its workspaces are next to
// them. An empty todoDir means the one in DefaultDir.
func At(todoDir string) Home {
	if todoDir == "" {
		todoDir = filepath.Join(DefaultDir(), "todos")
	}
	return Home{todoDir, filepath.Join(filepath.Dir(todoDir), "workspaces")}
}

func parse(path, text string) (Todo, error) {
	todo := Todo{ID: strings.TrimSuffix(filepath.Base(path), ".md"), Path: path, Status: "open"}
	lines := strings.Split(text, "\n")
	if strings.TrimSpace(lines[0]) != "---" {
		todo.Body = strings.TrimSpace(text)
		return todo, nil
	}
	for index, line := range lines[1:] {
		if strings.TrimSpace(line) == "---" {
			todo.Body = strings.TrimSpace(strings.Join(lines[index+2:], "\n"))
			break
		}
		key, value, _ := strings.Cut(line, ":")
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(key) {
		case "id":
			if value != todo.ID {
				return Todo{}, fmt.Errorf("invalid todo ID in %s", path)
			}
		case "title":
			todo.Title = value
		case "type":
			todo.Type = value
		case "status":
			todo.Status = value
		}
	}
	return todo, nil
}

// List returns all todos. When some cannot be read, it returns the others and an
// error.
func (h Home) List() ([]Todo, error) {
	entries, err := os.ReadDir(h.Todos)
	if err != nil {
		return nil, err
	}
	var list []Todo
	var failed error
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".md" {
			continue
		}
		path := filepath.Join(h.Todos, entry.Name())
		data, err := os.ReadFile(path)
		var todo Todo
		if err == nil {
			todo, err = parse(path, string(data))
		}
		if err != nil {
			failed = errors.Join(failed, err)
			continue
		}
		list = append(list, todo)
	}
	return list, failed
}

func randomID() string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	values := make([]byte, 5)
	rand.Read(values) // Never fails.
	for index, value := range values {
		values[index] = alphabet[int(value)%len(alphabet)]
	}
	return string(values)
}

// Create writes a new open todo. The title and the agenda may be empty.
func (h Home) Create(title, agenda string) (Todo, error) {
	if err := os.MkdirAll(h.Todos, 0o755); err != nil {
		return Todo{}, err
	}
	title = strings.Join(strings.Fields(title), " ") // It must stay on its line.
	for range 20 {
		todo := Todo{ID: randomID(), Title: title, Type: "build", Status: "open", Body: strings.TrimSpace("# Agenda\n\n" + agenda)}
		todo.Path = filepath.Join(h.Todos, todo.ID+".md")
		file, err := os.OpenFile(todo.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return Todo{}, err
		}
		_, err = fmt.Fprintf(file, "---\nid: %s\ntitle: %s\ntype: %s\nstatus: %s\ncreated_at: %s\n---\n\n%s\n",
			todo.ID, title, todo.Type, todo.Status, time.Now().Format(time.DateOnly), todo.Body)
		return todo, errors.Join(err, file.Close())
	}
	return Todo{}, errors.New("could not allocate a unique todo ID")
}

// Workspace returns the directory for work on a todo, whether it exists or not.
func (h Home) Workspace(id string) string { return filepath.Join(h.Workspaces, id) }

// OpenWorkspace makes sure that the todo's workspace exists and that its
// IMPLEMENTATION.md points to the todo. It returns the directory.
func (h Home) OpenWorkspace(todo Todo) (string, error) {
	workspace := h.Workspace(todo.ID)
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		return "", err
	}
	link := filepath.Join(workspace, "IMPLEMENTATION.md")
	target, err := filepath.Rel(workspace, todo.Path)
	if err != nil {
		return "", err
	}
	existing, err := os.Lstat(link)
	switch {
	case os.IsNotExist(err):
		return workspace, os.Symlink(target, link)
	case err != nil:
		return "", err
	case existing.Mode()&os.ModeSymlink == 0:
		return "", fmt.Errorf("workspace already contains %s", link)
	}
	if current, err := os.Readlink(link); err != nil || current != target {
		return "", errors.New("workspace contains an unexpected IMPLEMENTATION.md link")
	}
	return workspace, nil
}
