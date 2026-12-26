package launcher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

type Option struct {
	ID          string
	Label       string
	Description string
}

type SubCommand interface {
	Prefix() string
	Name() string
	Options(context.Context, string) ([]Option, error)
	Preview(context.Context, Option) (string, error)
	Complete(context.Context, Option) error
	Kill(context.Context, Option) error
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

func choosePlugin(commands []SubCommand) (SubCommand, error) {
	var input strings.Builder
	for _, command := range commands {
		fmt.Fprintf(&input, "%s\t%s\n", command.Prefix(), command.Name())
	}
	lines, err := runFZF([]byte(input.String()), "--height=40%", "--layout=reverse", "--border", "--delimiter=\t", "--with-nth=1,2", "--select-1", "--prompt=plugin> ")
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

func optionInput(options []Option) string {
	var input strings.Builder
	for _, option := range options {
		fmt.Fprintf(&input, "%s\t%s\t%s\n", option.ID, option.Label, option.Description)
	}
	return input.String()
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func Preview(commands []SubCommand, prefix, id string) error {
	for _, command := range commands {
		if command.Prefix() == prefix {
			text, err := command.Preview(context.Background(), Option{ID: id})
			if err != nil {
				return err
			}
			fmt.Print(text)
			return nil
		}
	}
	return fmt.Errorf("no plugin matches prefix %q", prefix)
}

func selectOption(commands []SubCommand, command SubCommand, executable string, newTodo func() error) error {
	for {
		options, err := command.Options(context.Background(), "")
		if err != nil {
			return err
		}
		preview := fmt.Sprintf("%s --preview-prefix %s --preview-id {1}", shellQuote(executable), shellQuote(command.Prefix()))
		args := []string{"--height=80%", "--layout=reverse", "--border", "--delimiter=\t", "--with-nth=2,3", "--expect=ctrl-k,ctrl-n,ctrl-s", "--preview="+preview, "--preview-window=right:60%", "--prompt="+command.Prefix()+"> "}
		if command.Prefix() == "s" {
			args = append(args, "--header=Type t for todos", "--with-shell=/bin/sh -c",
				"--bind=change:transform:if [ {q} = t ]; then echo 'print(todo-mode)+accept-or-print-query'; fi")
		}
		lines, err := runFZF([]byte(optionInput(options)), args...)
		if err != nil || len(lines) == 0 {
			return err
		}
		if command.Prefix() == "s" && len(lines) >= 3 && lines[1] == "todo-mode" {
			for _, candidate := range commands {
				if candidate.Prefix() == "t" {
					command = candidate
					break
				}
			}
			continue
		}
		key := "enter"
		selection := lines[len(lines)-1]
		if len(lines) > 1 {
			key = lines[0]
		}
		if key == "ctrl-n" && command.Prefix() == "t" && newTodo != nil {
			if err := newTodo(); err != nil {
				return err
			}
			continue
		}
		if key == "ctrl-s" {
			for _, candidate := range commands {
				if candidate.Prefix() == "s" {
					return selectOption(commands, candidate, executable, newTodo)
				}
			}
			return fmt.Errorf("tmux session plugin is not loaded")
		}
		option := Option{ID: strings.SplitN(selection, "\t", 2)[0]}
		if key == "ctrl-k" {
			return command.Kill(context.Background(), option)
		}
		return command.Complete(context.Background(), option)
	}
}

func Run(commands []SubCommand, executable, preferredPrefix string) error {
	if len(commands) == 0 {
		return errors.New("no launcher plugins registered")
	}
	var command SubCommand
	if preferredPrefix == "" {
		var err error
		command, err = choosePlugin(commands)
		if err != nil {
			return err
		}
	} else {
		for _, candidate := range commands {
			if candidate.Prefix() == preferredPrefix {
				command = candidate
				break
			}
		}
		if command == nil {
			return fmt.Errorf("no plugin matches prefix %q", preferredPrefix)
		}
	}
	return selectOption(commands, command, executable, func() error { return CreateTodo("") })
}

func RunDirect(commands []SubCommand, command SubCommand, executable string, newTodo func() error) error {
	if len(commands) == 0 {
		return errors.New("no launcher plugins registered")
	}
	return selectOption(commands, command, executable, newTodo)
}
