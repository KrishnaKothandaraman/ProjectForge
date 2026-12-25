package main

import (
	"flag"
	"fmt"
	"os"

	"projectforge/modules/launcher"
	"projectforge/modules/launcher/plugins"
)

func main() {
	previewPrefix := flag.String("preview-prefix", "", "plugin prefix used by fzf preview")
	previewID := flag.String("preview-id", "", "option ID used by fzf preview")
	preferredPrefix := flag.String("prefix", "", "open a plugin directly instead of showing the plugin chooser")
	flag.Parse()

	commands := []launcher.SubCommand{
		plugins.NewTodoSwitcher(""),
		plugins.NewTmuxSwitcher(),
	}
	executable, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if *previewPrefix != "" {
		err = launcher.Preview(commands, *previewPrefix, *previewID)
	} else {
		err = launcher.Run(commands, executable, *preferredPrefix)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
