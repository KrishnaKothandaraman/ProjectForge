package main

import (
	"flag"
	"fmt"
	"os"

	"projectforge/modules/launcher"
)

func main() {
	previewPrefix := flag.String("preview-prefix", "", "plugin prefix used by fzf preview")
	previewID := flag.String("preview-id", "", "option ID used by fzf preview")
	flag.Parse()

	command := launcher.NewTmuxSwitcher()
	commands := []launcher.SubCommand{command}
	executable, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if *previewPrefix != "" {
		err = launcher.Preview(commands, *previewPrefix, *previewID)
	} else {
		err = launcher.RunDirect(commands, command, executable, nil)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
