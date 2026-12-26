package plugins

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"projectforge/modules/launcher"
	"projectforge/modules/todos"
)

type todoSwitcher struct{ home todos.Home }

func NewTodoSwitcher(todoDir string) launcher.SubCommand {
	return todoSwitcher{todos.At(todoDir)}
}
func (todoSwitcher) Prefix() string { return "t" }
func (todoSwitcher) Name() string   { return "TodoLauncher" }

func (command todoSwitcher) Options(_ context.Context, query string) ([]launcher.Option, error) {
	items, err := command.home.List()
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

func (command todoSwitcher) findTodo(id string) (todos.Todo, error) {
	items, err := command.home.List()
	if err != nil {
		return todos.Todo{}, err
	}
	for _, item := range items {
		if item.ID == id {
			return item, nil
		}
	}
	return todos.Todo{}, fmt.Errorf("todo not found: %s", id)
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
	workspace, err := command.home.OpenWorkspace(item)
	if err != nil {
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
	return os.RemoveAll(command.home.Workspace(item.ID))
}
