package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/KrishnaKothandaraman/ProjectForge/internal/plugin"
	"github.com/KrishnaKothandaraman/ProjectForge/internal/subcommand"
)

func agentsHome() string {
	if value := os.Getenv("AGENTS_HOME"); value != "" {
		return value
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".agents")
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func runFZF(input []byte, args ...string) ([]string, error) {
	command := exec.Command("fzf", args...)
	command.Stdin = bytes.NewReader(input)
	command.Stderr = os.Stderr
	output, err := command.Output()
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) && exitError.ExitCode() == 1 {
			return nil, nil
		}
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(string(output), "\n"), "\n"), nil
}

func choosePlugin(commands []subcommand.SubCommand) (subcommand.SubCommand, error) {
	var input strings.Builder
	for _, command := range commands {
		fmt.Fprintf(&input, "%s\t%s\n", command.Prefix(), command.Name())
	}
	lines, err := runFZF([]byte(input.String()), "--height=40%", "--layout=reverse", "--border", "--delimiter=\t", "--with-nth=1,2", "--prompt=plugin> ")
	if err != nil || len(lines) == 0 {
		return nil, err
	}
	prefix := strings.SplitN(lines[len(lines)-1], "\t", 2)[0]
	for _, command := range commands {
		if command.Prefix() == prefix {
			return command, nil
		}
	}
	return nil, fmt.Errorf("no plugin matches prefix %q", prefix)
}

func optionInput(options []subcommand.Option) string {
	var input strings.Builder
	for _, option := range options {
		fmt.Fprintf(&input, "%s\t%s\t%s\n", option.ID, option.Label, option.Description)
	}
	return input.String()
}

func previewMode(dir, prefix, id string) error {
	commands, err := plugin.Load(dir)
	if err != nil {
		return err
	}
	for _, command := range commands {
		if command.Prefix() == prefix {
			text, previewErr := command.Preview(context.Background(), subcommand.Option{ID: id})
			if previewErr != nil {
				return previewErr
			}
			fmt.Print(text)
			return nil
		}
	}
	return fmt.Errorf("no plugin matches prefix %q", prefix)
}

func randomID() (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	bytes := make([]byte, 5)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	for index, value := range bytes {
		bytes[index] = alphabet[int(value)%len(alphabet)]
	}
	return string(bytes), nil
}

func createTodo() error {
	for attempt := 0; attempt < 20; attempt++ {
		id, err := randomID()
		if err != nil {
			return err
		}
		path := filepath.Join(agentsHome(), "todos", id+".md")
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		_, _ = file.WriteString("---\nid: " + id + "\ntitle: \ntype: build\nstatus: open\ncreated_at: \n---\n\n# Agenda\n\n")
		if err := file.Close(); err != nil {
			return err
		}
		editor := os.Getenv("EDITOR")
		if editor == "" {
			editor = "vi"
		}
		command := exec.Command(editor, path)
		command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
		return command.Run()
	}
	return fmt.Errorf("could not allocate a unique todo ID")
}

func selectOption(dir string, command subcommand.SubCommand) error {
	for {
		options, err := command.Complete(context.Background(), "")
		if err != nil {
			return err
		}
		if len(options) == 0 {
			return fmt.Errorf("%s has no options", command.Name())
		}
		self, err := os.Executable()
		if err != nil {
			return err
		}
		preview := fmt.Sprintf("%s --plugin-dir %s --preview-plugin %s --preview-id {1}", shellQuote(self), shellQuote(dir), shellQuote(command.Prefix()))
		lines, err := runFZF([]byte(optionInput(options)), "--height=80%", "--layout=reverse", "--border", "--delimiter=\t", "--with-nth=2,3", "--expect=ctrl-k,alt-n,alt-s", "--preview="+preview, "--preview-window=right:60%", "--prompt="+command.Prefix()+"> ")
		if err != nil || len(lines) == 0 {
			return err
		}
		key := "enter"
		selection := lines[len(lines)-1]
		if len(lines) > 1 {
			key = lines[0]
		}
		if key == "alt-n" && command.Prefix() == "t" {
			if err := createTodo(); err != nil {
				return err
			}
			continue
		}
		if key == "alt-s" {
			commands, loadErr := plugin.Load(dir)
			if loadErr != nil {
				return loadErr
			}
			for _, candidate := range commands {
				if candidate.Prefix() == "s" {
					return selectOption(dir, candidate)
				}
			}
			return fmt.Errorf("tmux session plugin is not loaded")
		}
		option := subcommand.Option{ID: strings.SplitN(selection, "\t", 2)[0]}
		if key == "ctrl-k" {
			return command.Kill(context.Background(), option)
		}
		return command.Run(context.Background(), option)
	}
}

func main() {
	pluginDir := flag.String("plugin-dir", filepath.Join(agentsHome(), "tools", "plugins"), "directory containing launcher plugins")
	previewPlugin := flag.String("preview-plugin", "", "internal preview plugin prefix")
	previewID := flag.String("preview-id", "", "internal preview option ID")
	flag.Parse()

	if *previewPlugin != "" {
		if err := previewMode(*pluginDir, *previewPlugin, *previewID); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	commands, err := plugin.Load(*pluginDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if len(commands) == 0 {
		fmt.Fprintf(os.Stderr, "no plugins found in %s\n", *pluginDir)
		os.Exit(1)
	}
	command, err := choosePlugin(commands)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := selectOption(*pluginDir, command); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
