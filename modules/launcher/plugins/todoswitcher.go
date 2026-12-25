package plugins

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"projectforge/modules/launcher"
)

type todoSwitcher struct {
	todoDir       string
	workspacesDir string
}

type todo struct {
	ID     string
	Path   string
	Title  string
	Type   string
	Status string
}

func NewTodoSwitcher(todoDir string) launcher.SubCommand {
	if todoDir == "" {
		todoDir = filepath.Join(agentsHome(), "todos")
	}
	return todoSwitcher{
		todoDir:       todoDir,
		workspacesDir: filepath.Join(filepath.Dir(todoDir), "workspaces"),
	}
}
func (todoSwitcher) Prefix() string { return "t" }
func (todoSwitcher) Name() string   { return "TodoLauncher" }

func agentsHome() string {
	if value := os.Getenv("AGENTS_HOME"); value != "" {
		return value
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".agents")
}

func (command todoSwitcher) todos() ([]todo, error) {
	entries, err := os.ReadDir(command.todoDir)
	if err != nil {
		return nil, err
	}
	var result []todo
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".md" {
			continue
		}
		path := filepath.Join(command.todoDir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		item := todo{ID: strings.TrimSuffix(entry.Name(), ".md"), Path: path, Status: "open"}
		inFrontmatter := false
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "---" {
				inFrontmatter = !inFrontmatter
				continue
			}
			if !inFrontmatter {
				continue
			}
			parts := strings.SplitN(line, ":", 2)
			if len(parts) != 2 {
				continue
			}
			value := strings.TrimSpace(parts[1])
			switch strings.TrimSpace(parts[0]) {
			case "id":
				if value != item.ID || !filepath.IsLocal(value) || filepath.Base(value) != value || value == "." {
					return nil, fmt.Errorf("invalid todo ID in %s", path)
				}
			case "title":
				item.Title = value
			case "type":
				item.Type = value
			case "status":
				item.Status = value
			}
		}
		result = append(result, item)
	}
	return result, nil
}

func (command todoSwitcher) Options(_ context.Context, query string) ([]launcher.Option, error) {
	items, err := command.todos()
	if err != nil {
		return nil, err
	}
	query = strings.ToLower(query)
	var result []launcher.Option
	for _, item := range items {
		label := item.Title
		if label == "" {
			label = item.ID
		}
		search := strings.ToLower(strings.Join([]string{item.ID, item.Title, item.Type, item.Status}, " "))
		if strings.Contains(search, query) {
			result = append(result, launcher.Option{ID: item.ID, Label: label, Description: item.Type + " · " + item.Status})
		}
	}
	return result, nil
}

func (command todoSwitcher) findTodo(id string) (todo, error) {
	items, err := command.todos()
	if err != nil {
		return todo{}, err
	}
	for _, item := range items {
		if item.ID == id {
			return item, nil
		}
	}
	return todo{}, fmt.Errorf("todo not found: %s", id)
}

func (command todoSwitcher) Preview(_ context.Context, option launcher.Option) (string, error) {
	item, err := command.findTodo(option.ID)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(item.Path)
	return string(data), err
}

func (command todoSwitcher) Complete(ctx context.Context, option launcher.Option) error {
	item, err := command.findTodo(option.ID)
	if err != nil {
		return err
	}
	workspace := filepath.Join(command.workspacesDir, item.ID)
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		return err
	}
	link := filepath.Join(workspace, "IMPLEMENTATION.md")
	target, err := filepath.Rel(workspace, item.Path)
	if err != nil {
		return err
	}
	if existing, err := os.Lstat(link); err == nil {
		if existing.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("workspace already contains %s", link)
		}
		current, readErr := os.Readlink(link)
		if readErr != nil || current != target {
			return fmt.Errorf("workspace contains an unexpected IMPLEMENTATION.md link")
		}
	} else if !os.IsNotExist(err) {
		return err
	} else if err := os.Symlink(target, link); err != nil {
		return err
	}
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	session := exec.CommandContext(ctx, shell, "-i")
	session.Dir = workspace
	session.Stdin, session.Stdout, session.Stderr = os.Stdin, os.Stdout, os.Stderr
	return session.Run()
}

func (command todoSwitcher) Kill(_ context.Context, option launcher.Option) error {
	item, err := command.findTodo(option.ID)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(item.Path)
	if err != nil {
		return err
	}
	lines := strings.Split(string(data), "\n")
	for index, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "status:") {
			lines[index] = "status: done"
			break
		}
	}
	if err := os.WriteFile(item.Path, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(command.workspacesDir, item.ID))
}
