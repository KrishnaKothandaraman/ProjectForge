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

## Agentboard

Agentboard runs a team of command-line agents that can spawn, find, stop and
message each other. `agentd` is the daemon and `agentctl` its client. See
[the design](modules/agentboard/DESIGN.md).

Install it as a systemd user service:

```bash
bazel build -c opt //cmd/agentd //cmd/agentctl
sudo install -m 755 bazel-bin/cmd/agentd/agentd_/agentd bazel-bin/cmd/agentctl/agentctl_/agentctl /opt/apps/runtime/
cp modules/agentboard/deploy/agentd.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now agentd
/opt/apps/runtime/agentctl prompt "Fleet Chief" "Introduce yourself"
```

Settings are optional and go in `~/.agents/agentboard/config.json`; the fields are
in `modules/agentboard/agentd/config.go`. After changing the `.proto` file, run
`go generate ./modules/agentboard`.

Run the tests with `modules/agentboard/cover.sh`.

## AgentLens

AgentLens is a Slack-like web app for talking to agents. Its backend lives here;
the web app is in
[ProjectForce-UI-Monorepo](https://github.com/KrishnaKothandaraman/ProjectForce-UI-Monorepo).

```text
browser --HTTP, server-sent events--> agentlens --gRPC, unix socket--> agentd
                                       (own SQLite)
```

agentd knows nothing about conversations. AgentLens puts its IDs in message
metadata, which agentd copies onto replies. Messages survive restarts of either
side: AgentLens keeps its place in agentd's event log, and sends each message with
an ID that agentd accepts only once.

It listens on 127.0.0.1 only and refuses requests from other websites, because
agents can run commands on this machine.

Install agentd and the web app first, then:

```bash
bazel build -c opt //cmd/agentlens
sudo install -m 755 bazel-bin/cmd/agentlens/agentlens_/agentlens /opt/apps/runtime/
cp modules/agentlens/deploy/agentlens.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now agentlens
```

Then open http://localhost:7717. Run the tests with `modules/agentlens/cover.sh`.
