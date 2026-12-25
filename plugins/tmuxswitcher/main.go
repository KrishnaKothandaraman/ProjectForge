package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/KrishnaKothandaraman/ProjectForge/internal/subcommand"
)

type command struct{}

func New() subcommand.SubCommand { return command{} }
func (command) Prefix() string   { return "s" }
func (command) Name() string     { return "TmuxSession" }

func (command) Complete(ctx context.Context, query string) ([]subcommand.Option, error) {
	output, err := exec.CommandContext(ctx, "tmux", "list-sessions", "-F", "#{session_name}\t#{session_windows} windows").CombinedOutput()
	if err != nil {
		if strings.Contains(string(output), "no server running") {
			return nil, nil
		}
		return nil, fmt.Errorf("list tmux sessions: %w: %s", err, strings.TrimSpace(string(output)))
	}
	query = strings.ToLower(query)
	var options []subcommand.Option
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 || !strings.Contains(strings.ToLower(line), query) {
			continue
		}
		options = append(options, subcommand.Option{ID: parts[0], Label: parts[0], Description: parts[1]})
	}
	return options, nil
}

func (command) Preview(ctx context.Context, option subcommand.Option) (string, error) {
	output, err := exec.CommandContext(ctx, "tmux", "list-windows", "-t", option.ID, "-F", "#{window_index}: #{window_name} (#{pane_current_command})").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("preview tmux session: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return string(output), nil
}

func (command) Run(ctx context.Context, option subcommand.Option) error {
	args := []string{"switch-client", "-t", option.ID}
	if os.Getenv("TMUX") == "" {
		args = []string{"attach-session", "-t", option.ID}
	}
	return exec.CommandContext(ctx, "tmux", args...).Run()
}

func (command) Kill(ctx context.Context, option subcommand.Option) error {
	return exec.CommandContext(ctx, "tmux", "kill-session", "-t", option.ID).Run()
}
