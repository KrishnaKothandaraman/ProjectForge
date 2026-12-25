package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/KrishnaKothandaraman/ProjectForge/modules/launcher"
	"github.com/KrishnaKothandaraman/ProjectForge/modules/launcher/plugins"
)

func main() {
	previewPrefix := flag.String("preview-prefix", "", "plugin prefix used by fzf preview")
	previewID := flag.String("preview-id", "", "option ID used by fzf preview")
	flag.Parse()

	commands := []launcher.SubCommand{
		plugins.NewTodoSwitcher(),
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
		err = launcher.Run(commands, executable)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
