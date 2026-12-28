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
The todo files and their workspaces are handled by `modules/todos`, which AgentLens
uses too.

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
/opt/apps/runtime/agentctl prompt "Administrator" "Introduce yourself"
```

Later versions of agentd, AgentLens and the web app are installed with
`sh scripts/refresh.sh`, from a directory with the built programs. It can replace
only one part, backs up what it replaces, and restarts only what changed; see
`--help`. `scripts/versions` says which parts fit together. Test the script with
`sh scripts/refresh_test.sh`.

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
metadata, which agentd copies onto replies. Messages between two agents show up as
read-only chats, also after an agent is deleted. Messages survive restarts of either
side: AgentLens keeps its place in agentd's event log, and sends each message with
an ID that agentd accepts only once.

Agents attach files with `agentctl reply ID --file shot.png "..."`. agentd keeps a
copy, and AgentLens serves it by ID at `/api/attachments/ID`. Images are shown;
everything else, including SVG and HTML, is sent as a download. The web app shows HTML
files as text in a frame that runs no scripts and loads nothing.

The operator can send files too: up to 10 with a message, 25 MB each. AgentLens keeps
them in `attachments`, next to its database, and gives agentd their paths.

A channel is a chat with several agents about one agenda item, and the Administrator is
always in it. Creating one also creates its todo in `~/.agents/todos` (`-todos` names
another directory) and its workspace, unless an existing todo is chosen. A message
goes to all members. `@Name` says who should answer; without it, any of them may.
Agents can address you with `@` and the tag in your profile.
Agents write to a channel with `agentctl send --to "A,B" --context "#name"`. Any
message can have a thread, in channels and direct chats alike.

An agent can unsubscribe from a thread or a whole channel, with the command that the
channel's introduction gives it. It then gets none of your messages there, nor the
answers to them, unless you tag it. `PUT` undoes it:

```sh
curl -X DELETE http://127.0.0.1:7717/api/subscriptions/THREAD_OR_CHANNEL_ID/$AGENTD_AGENT_ID
```

Chats show how many messages are unread, and chats with an agent a red dot as well. A
channel has its name in bold and a red dot instead, and lists its threads with unread
replies below it. Reading a channel does not mark its threads as read. A
message counts as read once its chat is the selected one while you use the page.

The icon at the bottom left shows whether everything works, and says what does not when
you point at it. `curl http://127.0.0.1:7717/api/health` answers the same: whether
AgentLens can read its database, and whether agentd answers.

Each direct chat and channel has a to-do list for ideas that can wait, behind a button
at the top of the chat. It is separate from a channel's agenda. Agents can read the
lists of their own chats, add to them and mark to-dos done, but not open them again:

```sh
curl "http://127.0.0.1:7717/api/checklists/CHAT?agent=$AGENTD_AGENT_ID"
curl "http://127.0.0.1:7717/api/checklists/CHAT?agent=$AGENTD_AGENT_ID" --data-urlencode "title=Paint the boat"
curl -X PUT "http://127.0.0.1:7717/api/checklists/CHAT/TODO_ID?agent=$AGENTD_AGENT_ID"
```

`CHAT` is the agent's ID for its chat with you, or a channel's name without `#`.

You can hand an open to-do to another chat: drag it from the list onto the chat, or use
"Send to..." in its menu. It waits in the message box there until you send the message.
Then it moves to the list of that chat, and the agents get its title and the command
that marks it done.

You and each agent have a profile: a tag, a full name, what to call you or it, a
picture, a description, a personality and optionally a date of birth. Profiles are in
AgentLens's database. Yours tells agents who they work for. This changes it, at once
and for all agents:

```sh
/opt/apps/runtime/agentlens profile --name "Sam Example" --call "Sam,Sammy"
```

`--tag` replaces your user name as your tag, and a name in front, as in
`agentlens profile "Project X Lead" --description "..."`, takes an agent's profile. An
agent's tag is always its name in agentd. The web app shows a profile, and lets you
change it, when you click a picture. An agent's date of birth is the day it was created,
unless you set another.

Agents look people and each other up by tag or name:

```sh
curl -sS --get http://127.0.0.1:7717/api/profiles --data-urlencode "name=sam"
```

Every agent can read every profile, so keep private facts out of them. Agents can
change only their own picture, to a built-in face or an image of their own:

```sh
curl -sS -X PUT "http://127.0.0.1:7717/api/agents/$AGENTD_AGENT_ID/picture?agent=$AGENTD_AGENT_ID&face=shades-grin"
curl -sS -T me.png "http://127.0.0.1:7717/api/agents/$AGENTD_AGENT_ID/picture?agent=$AGENTD_AGENT_ID"
```

AgentLens has no login: it refuses other changes unless they come from a browser or from
`agentlens profile`, which stops mistakes but not an agent that pretends to be you.

AgentLens hands agentd the text that agents need, such as your name and their
personality. agentd stores it without knowing about profiles. Versions of agentd before 7
had pictures and personalities themselves. A newer one removes them from its database, but
does not start while there are some that AgentLens has not copied; `refresh.sh` checks
that before it stops anything.

`agentctl list` shows how large each agent's context is. `agentctl compact NAME` makes
it smaller, which makes further turns cheaper.

Only you can rename an agent: `agentctl rename "Old Name" "New Name"`. It keeps
everything else. Whoever still writes to the old name is told the new one.

Agents can have scheduled tasks: a message agentd sends at set times. Create them in
the agent's panel or with `agentctl schedule create`; agents can do so for themselves
and the agents below them. Tasks missed while the computer was off or asleep run
later, unless you choose to skip them.

Every agent has a budget, $20 unless set otherwise, and stops once it has spent it.
Agents cannot give the agents they create more than that default. Only you can change
a budget, in AgentLens at any time or with `agentctl resume --budget`
while no turn runs. Raising it lets a stopped agent go on. So does resetting what the
agent has spent to $0, with `agentctl reset-budget`; its total cost is kept.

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

## NorthStar

NorthStar is a personal finance dashboard that runs only on this machine. Its API lives
here, in Python with Flask; the web app is in
[ProjectForce-UI-Monorepo](https://github.com/KrishnaKothandaraman/ProjectForce-UI-Monorepo).

```bash
bazel run //cmd/northstar              # your data
bazel run //cmd/northstar -- --sample  # invented data, in ~/.agents/northstar-sample
```

It listens on 127.0.0.1:7720 only (`--port` names another port) and refuses requests that
other websites make through your browser. There is no login, so do not expose it to a
network. Then start the web app.

### Data

Your data is private and stays out of this public repository. It belongs in
`~/.agents/northstar`; set `NORTHSTAR_DATA_DIR` to keep it somewhere else.

```bash
mkdir -p -m 700 ~/.agents/northstar
```

| File | Contents |
|---|---|
| `financialData.json` | Required. Planning settings, asset types, profiles, holdings and their dated values |
| `cashflowData.json` | Required. Categories, income, expenses, savings and monthly investments |
| `mfapiHoldings.json` | Optional. Indian mutual funds whose prices `sync_mfapi_holdings` fetches |

The exact fields are in `modules/northstar/backend/models/models.py`; unknown fields are
refused. The files in `~/.agents/northstar-sample` are a complete example. NorthStar
changes the files when you edit something in the web app, so keep a backup. It also
saves the order of categories and holdings there. Only you can read the files it writes.

NorthStar asks api.frankfurter.dev for exchange rates, and `sync_mfapi_holdings` asks
api.mfapi.in for fund prices. They receive currencies, fund codes and dates, but no
amounts.

### Import from spreadsheets

`import_cashflow` reads every `.xlsx` file below a directory. It uses the sheets that have
the headers Date, Amount, Description, Category in row 4, in columns B to E for expenses
and again in G to J for income. It **replaces** `cashflowData.json`. The second and
third commands add the IDs and currencies (GBP) that the server needs; they also need
`financialData.json`.

```bash
bazel run //modules/northstar:import_cashflow -- --data-dir /path/to/spreadsheets
bazel run //modules/northstar:backfill_cashflow_entry_ids
bazel run //modules/northstar:backfill_record_currencies
```

`audit_cashflow_dates` lists dates that do not fit the month in a spreadsheet's name.

Run the tests with `bazel test //modules/northstar:all`.
