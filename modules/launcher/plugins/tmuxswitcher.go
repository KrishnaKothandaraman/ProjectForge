package plugins

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/KrishnaKothandaraman/ProjectForge/modules/launcher"
)

type tmuxSwitcher struct{}

func NewTmuxSwitcher() launcher.SubCommand { return tmuxSwitcher{} }
func (tmuxSwitcher) Prefix() string        { return "s" }
func (tmuxSwitcher) Name() string          { return "TmuxSession" }

func (tmuxSwitcher) Complete(ctx context.Context, query string) ([]launcher.Option, error) {
	output, err := exec.CommandContext(ctx, "tmux", "list-sessions", "-F", "#{session_name}\t#{session_windows} windows").CombinedOutput()
	if err != nil {
		if strings.Contains(string(output), "no server running") {
			return nil, nil
		}
		return nil, fmt.Errorf("list tmux sessions: %w: %s", err, strings.TrimSpace(string(output)))
	}
	query = strings.ToLower(query)
	var options []launcher.Option
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 || !strings.Contains(strings.ToLower(line), query) {
			continue
		}
		options = append(options, launcher.Option{ID: parts[0], Label: parts[0], Description: parts[1]})
	}
	return options, nil
}

func (tmuxSwitcher) Preview(ctx context.Context, option launcher.Option) (string, error) {
	output, err := exec.CommandContext(ctx, "tmux", "list-windows", "-t", option.ID, "-F", "#{window_index}: #{window_name} (#{pane_current_command})").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("preview tmux session: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return string(output), nil
}

func (tmuxSwitcher) Run(ctx context.Context, option launcher.Option) error {
	args := []string{"switch-client", "-t", option.ID}
	if os.Getenv("TMUX") == "" {
		args = []string{"attach-session", "-t", option.ID}
	}
	return exec.CommandContext(ctx, "tmux", args...).Run()
}

func (tmuxSwitcher) Kill(ctx context.Context, option launcher.Option) error {
	return exec.CommandContext(ctx, "tmux", "kill-session", "-t", option.ID).Run()
}
