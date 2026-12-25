# ProjectForge

ProjectForge is the central Go monorepo for the local, model-agnostic agent
playground.

## Launcher structure

The launcher is one logical module with a reusable core package, a plugin
package, and an executable entrypoint.

```text
modules/launcher/
  main.go
  todolauncher.go
  plugins/
    tmuxswitcher.go
    todoswitcher.go
cmd/launcher/
  main.go
cmd/todolauncher/
  main.go
```

The `SubCommand` interface lives in `modules/launcher`. The executable in
`cmd/launcher` is the tmux session browser and starts the fzf command palette.
The only launcher plugin is `TodoSwitcher`, used by `cmd/todolauncher`.

Each plugin implements `Complete`, `Preview`, `Run`, and `Kill`. Todo selection
creates the corresponding workspace and its `IMPLEMENTATION.md` symlink.
Killing a todo marks it done and removes its workspace. The launcher core
switches to a selected tmux session and kills it directly.

## Building

The root `go.mod` defines the Go module. Bazel BUILD files describe the package
graph and executable targets.

```bash
go build -o ~/.agents/tools/forge-launcher ./cmd/launcher
bazel build //cmd/launcher:launcher
bazel build //cmd/todolauncher:todolauncher
```

`bazel build //cmd/launcher:launcher` builds the launcher and its transitive
dependencies. `bazel build //...` builds every Bazel target in the repository.
