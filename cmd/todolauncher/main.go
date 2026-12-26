package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"projectforge/modules/launcher"
	"projectforge/modules/launcher/plugins"
)

func defaultTodoDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".agents", "todos")
}

func main() {
	todoDir := flag.String("todo-dir", defaultTodoDir(), "directory containing Markdown todos")
	previewPrefix := flag.String("preview-prefix", "", "plugin prefix used by fzf preview")
	previewID := flag.String("preview-id", "", "option ID used by fzf preview")
	flag.Parse()

	command := plugins.NewTodoSwitcher(*todoDir)
	commands := []launcher.SubCommand{command}
	executable, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	var runErr error
	if *previewPrefix != "" {
		runErr = launcher.Preview(commands, *previewPrefix, *previewID)
	} else {
		runErr = launcher.RunDirect(commands, command, executable, func() error { return launcher.CreateTodo(*todoDir) })
	}
	if runErr != nil {
		fmt.Fprintln(os.Stderr, runErr)
		os.Exit(1)
	}
}
