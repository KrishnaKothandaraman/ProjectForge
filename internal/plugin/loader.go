package plugin

import (
	"fmt"
	"path/filepath"
	"plugin"
	"sort"

	"github.com/KrishnaKothandaraman/ProjectForge/internal/subcommand"
)

func Load(dir string) ([]subcommand.SubCommand, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.so"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	loaded := make([]subcommand.SubCommand, 0, len(paths))
	seen := make(map[string]string)
	for _, path := range paths {
		shared, err := plugin.Open(path)
		if err != nil {
			return nil, fmt.Errorf("load %s: %w", path, err)
		}
		symbol, err := shared.Lookup("New")
		if err != nil {
			return nil, fmt.Errorf("load %s: missing New: %w", path, err)
		}
		factory, ok := symbol.(func() subcommand.SubCommand)
		if !ok {
			return nil, fmt.Errorf("load %s: New has wrong type", path)
		}
		command := factory()
		if len([]rune(command.Prefix())) != 1 {
			return nil, fmt.Errorf("load %s: prefix must be one character", path)
		}
		if previous, exists := seen[command.Prefix()]; exists {
			return nil, fmt.Errorf("duplicate prefix %q in %s and %s", command.Prefix(), previous, path)
		}
		seen[command.Prefix()] = path
		loaded = append(loaded, command)
	}
	return loaded, nil
}
