# ProjectForge

ProjectForge is the central monorepo for the local, model-agnostic agent
playground.

## Launcher plugin contract

The launcher discovers Go plugins from a directory of `.so` files. Each plugin
exports a `New` symbol with this signature.

```go
func New() subcommand.SubCommand
```

Every `SubCommand` has a single-character prefix and implements `Complete`,
`Preview`, `Run`, and `Kill`. The launcher uses the prefix to select one
plugin from the fzf command palette, then delegates the dropdown lifecycle to
that plugin.

The initial plugins are `TodoLauncher` with prefix `t` and `TmuxSession` with
prefix `s`. Todo selection creates the corresponding workspace and its
`IMPLEMENTATION.md` symlink. Killing a todo marks it done and removes its
workspace. The tmux plugin switches to a selected session and kills it through
the same lifecycle.

Build plugins with Go's plugin mode on the target Arch Linux machine.

```bash
mkdir -p ~/.agents/tools/plugins
go build -buildmode=plugin -o ~/.agents/tools/plugins/todo.so ./plugins/todo
go build -buildmode=plugin -o ~/.agents/tools/plugins/tmuxswitcher.so ./plugins/tmuxswitcher
go build -o ~/.agents/tools/forge-launcher ./cmd/forge-launcher
```
