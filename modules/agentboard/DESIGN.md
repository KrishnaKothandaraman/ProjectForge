# Agentboard design

Status: the daemon, `agentctl` and the Claude adapter are built. The Codex and ACP
adapters and AgentLens are not.

Agentboard lets command-line agents work as a team. Its daemon, `agentd`, runs
the agents and lets them spawn, discover, stop and message each other. The API
is in [`agentboard.proto`](proto/agentboard/v1/agentboard.proto).

## Components

```text
browser -> AgentLens server --gRPC, unix socket--> agentd -> adapter -> claude
           (own SQLite)                              |               -> codex
                                                     |               -> any ACP agent
           agents -> agentctl --same socket----------+
```

| Component | Owns |
|---|---|
| `agentd` | Agent tree, sessions, processes, message delivery, usage |
| `agentctl` | Nothing. A thin CLI over the socket, for agents and people |
| AgentLens | Channels, threads, DMs, ticks and everything else in the UI |

agentd knows nothing about channels. A UI sends a message to a list of agents
and puts its own channel and thread IDs in `metadata`, which agentd stores and
copies onto replies without reading.

## Agents

- An **agent** is a durable identity: ID, unique name, parent, settings.
- A **session** is one conversation. An agent has one current session and may
  have older ones.
- agentd creates the root of the tree at first start and calls it
  **Administrator**, or `chief` from its configuration. Afterwards it knows the root
  by having no parent, so a new name never leads to a second one.
- The operator can rename any agent (`UpdateAgent`, or `agentctl rename`). Only the
  name changes. `former_names` keeps the old one, so that `agentctl` can answer
  it with the new one. Agents learn of it without a turn of their own: those with a
  process from a line below the next message they get, others from their
  instructions. The renamed agent gets new instructions, like after any change of
  them.
- Maximum depth is 2: Administrator (0), lead (1), helper (2). Helpers cannot
  spawn.
- Agents can stop or delete only their own descendants. The operator can stop
  or delete anyone. Both cascade to the whole subtree.
- agentd does not touch git. Whoever spawns an agent that writes code gives it
  its own checkout, made with `~/.agents/tools/clone`, as `cwd`.

agentd sets `AGENTD_AGENT_ID` and `AGENTD_SOCKET` for each agent, and `agentctl`
uses them to say who is calling.

## Messages

Each message has one delivery record per recipient:

| State | Meaning | Tick |
|---|---|---|
| `QUEUED` | Stored in SQLite | One |
| `DELIVERED` | Written to the agent's process | Two |
| `READ` | Harness confirmed it is in the agent's context | Two, blue |

A UI shows the lowest state across all recipients.

The harness does the mid-turn queuing. The SQLite queue exists so that messages
survive crashes and reach agents that have no running process. After a crash,
messages that were `DELIVERED` but not `READ` are sent again, so an agent may
occasionally see one twice.

An agent sees each message in an envelope:

```text
<message id="m_7f3a" from="Administrator" from_type="agent" context="#fire-journey" tagged="you">
Where are you blocked?
</message>
```

Files sent with the message are listed after the text, one line each, with the
path of a copy the agent can read:

```text
<attachment name="shot.png" type="image/png" size="12345" path="/home/.../f_9c2e/shot.png" />
```

agentd copies files when the message is sent, because agents often change or
delete them afterwards. If any file cannot be copied, nothing is sent. Replies do
not repeat the files of the message they answer.

It answers with `agentctl reply m_7f3a "..."`. Replies are explicit, rather than
taken from the agent's normal output, for two reasons: one turn can read several
messages, so its output cannot be matched to one of them; and an agent that
should stay quiet simply does not reply. Normal output still streams as session
updates, so a UI can show what an agent is doing.

A message to an idle agent wakes it. Sending never blocks: the sender ends its
turn and is woken by the reply.

### Example: "@Administrator, ask Agent Lead where they are blocked"

1. AgentLens calls `SendMessage` to every agent in the channel.
2. The Administrator runs `agentctl list --filter "agent lead"`, then `agentctl send`.
3. `WatchEvents` reports the new message. AgentLens opens the
   Agent Lead <> Administrator DM.
4. The Lead replies, which wakes the Administrator.
5. The Administrator replies to the first message. Its metadata puts the answer in the
   right channel.

### Channel rules, for AgentLens

Every channel message and thread reply goes to every agent in the channel, except
those that unsubscribed from the thread or the channel. Only AgentLens knows about
that, and leaves them out of the operator's messages unless one tags them. Replies go
to those who have the message, so they skip the same agents, even one that the reply tags.
AgentLens sends the operator's messages to all of them with a `context`. agentd
sends a reply to a message with a `context` to everyone who has that message, and
leaves out agents that have been stopped or deleted since.
Agents ignore messages that tag someone else. An untagged message **from the
operator** is open to all.

agentd works out the `tagged` value (`you`, `others` or `nobody`) from `@Name` in
the text. In trials with Haiku, agents that had to judge this themselves answered
messages meant for others every time.

An untagged message from an **agent** is for information only and must not be
answered. Without this, one untagged question makes every agent reply, each reply
reaches every agent, and they never stop.

## agentctl

```text
agentctl spawn --name "Project X Lead" [--model sonnet] [--cwd DIR] [--message TEXT]
agentctl list [--filter TEXT] [--json]
agentctl send --to NAME_OR_ID [--file PATH]... TEXT
agentctl reply [--file PATH]... MESSAGE_ID TEXT
agentctl show MESSAGE_ID        # a message and who has read it
agentctl prompt NAME_OR_ID TEXT # send a prompt and print the turn
agentctl attach NAME_OR_ID      # follow an agent's output
agentctl cancel NAME_OR_ID
agentctl stop NAME_OR_ID
agentctl resume NAME_OR_ID
agentctl compact NAME_OR_ID     # make its context smaller
agentctl rename NAME_OR_ID NEW_NAME # operator only
agentctl delete NAME_OR_ID
agentctl schedule create|list|show|edit|pause|resume|delete|run|resume-run
```

A short built-in system prompt teaches agents these commands and their place in
the tree.

### Models

| Model | Use |
|---|---|
| `haiku` | Simple, mechanical tasks |
| `sonnet` | Default for spawned agents; suits most work |
| `opus` | Hard tasks |
| `fable` | Only when the human operator explicitly asks for or approves it |

The Administrator uses Claude Code's own default model. `spawn_model` in a harness's
settings changes the default for spawned agents. The rule for `fable` is an
instruction to the agents, not a check in agentd. Enforcing it needs the
permission requests that come later.

## Scheduled tasks

A schedule belongs to one agent: a name, the task's text, a cron expression with a
time zone, and what happens to missed runs. The operator manages all of them, an
agent its own and those of agents below it.

- **When.** agentd stores each schedule's next due time and compares it with the
  clock every second. So stops, crashes and sleep all look the same: a due time that
  has passed. Timers would stand still during sleep.
- **What.** A due run is a message from the client `schedule`, shown to the agent
  with `from_type="schedule"`. It queues, wakes the agent and counts towards its
  budget like any other. It names who wrote the task, so that an agent's own words
  do not pass for the operator's approval.
- **Once.** The run, its message and the next due time are saved in one transaction,
  and a schedule has at most one run per due time. A crash neither loses a run nor
  starts a second one. As with any message, the agent can see it twice if a crash
  falls between handing it over and reading it.
- **Missed runs.** `once` does the latest, `all` the latest 10 one after the other,
  `skip` none. A run more than 5 minutes late is missed. Such runs wait a minute
  after a start or wake-up, until the network is back. The agent is told how late it
  is and how many runs were dropped.
- **Overlap.** While a run is unfinished, the next one is skipped, or waits with `all`.
- **Clock changes.** A time that does not exist in spring runs at the moment the clock
  jumps; one that comes twice in autumn runs once, except
  in hourly schedules. A task for the 31st skips shorter
  months; `L` is the last day of any month. When the clock is set back, the next
  run is computed again.

A run is QUEUED until the agent reads it, RUNNING until that turn ends, then DONE. It
is FAILED if it never started, such as with a stopped agent, and SKIPPED as above. A
turn that was cut off, by an error, a cancel, a stop, a restart or a spent budget,
leaves it INTERRUPTED. agentd does not repeat that by itself, because half the work
may be done. `ResumeRun` asks the agent to check that and do the rest, in the same run.
Stopping an agent fails its queued runs; otherwise they would run whenever it is
resumed.

Replies carry the run's ID in their metadata (`agentd_run`), so the answer is found
even if it comes in a later turn. Without a reply it is the turn's last text. Runs
that one turn worked on share its cost evenly. The latest 100 runs of a schedule are kept.

`modules/agentboard/schedule` computes due times and the words for them, so agentctl
and AgentLens show the same. It uses robfig/cron (MIT) to parse.

## Harness adapters

An adapter starts or resumes a session, sends messages, interrupts turns, and
turns harness output into session updates.

| Harness | Transport | Mid-turn messages | Read signal |
|---|---|---|---|
| Claude | `claude -p` with stream-json both ways | Native | `--replay-user-messages` |
| Codex | `codex app-server` | `turn/steer` | To be confirmed |
| Custom | ACP over stdio | Queued by agentd until the turn ends | Start of turn |

A custom harness, for example one built with Pydantic AI, only has to speak ACP
on stdin and stdout.

Checked on 2026-12-26 with Claude Code 2.1.358: a message sent during a running
tool call was read in the same turn once the call finished, and its replay event
appeared at that moment. Codex 0.180.0 was checked only by reading its generated
schema; the app server is marked experimental.

## Limits

| Setting | Default |
|---|---|
| Depth | 2 |
| Agents running a turn at once | 8; further turns wait |
| Budget per agent | $20, across all its sessions |
| Auto-compact window | 200,000 tokens |
| Files per message | 10, of up to 25 MB each |

- Claude Code compacts well before the window is full: at 60,000 to 75,000 tokens
  with a window of 100,000. That was too small. An agent working on an 80 KB web
  app compacted 10 times in 33 minutes, until Claude Code gave up on the turn.
  Windows under 100,000 are rejected.
- `agentctl resume --context-window` changes an existing agent's window.
- agentd adds up the cost itself, because the budget must cover restarts. At the
  limit it stops the agent with the reason "budget".
- An agent can give the agents it spawns at most the default budget, or less. Only
  the operator can go higher.
- Only the operator can change a budget, at any time (`UpdateAgent`). A running turn
  is not interrupted. Raising it above the cost resumes an agent that was stopped for
  its budget, but not one stopped for another reason. At or below the cost, the agent
  stops at once if idle, otherwise after its turn.
- The operator can reset what an agent has spent (`reset_spent`, or
  `agentctl reset-budget`). The budget then counts from 0, while the usage keeps the
  total: `cost_usd_at_reset` holds the total at the reset. It works during a turn too,
  but a turn's cost is known only at its end, so all of it counts as new.
- Claude Code gets the remaining budget as `--max-budget-usd` when it starts. It
  counts only what that process spends, also when it resumes a session, and once
  there refuses every later turn. A changed or reset budget therefore needs a new
  process, after the turn. If the turn still ends at the old, lower limit, agentd
  starts a new process and tells the agent to carry on.
- A parent gets a notice when a child fails, has a failed turn or spends its
  budget, so that it does not wait forever.
- A process that dies is restarted. After three failures in a row the agent is
  marked failed; the next message tries again.
- Codex may report only tokens, in which case the cost is an estimate.

### Context and account limits

An agent's `context_tokens` is the input of its last model call, cached tokens
included, and changes during a turn. Claude Code reports it with every answer. It is
unknown (0) in another session. After a compaction it is an estimate until the next
call: the size that Claude Code gives for the compaction leaves out the system prompt,
so agentd asks with the `get_context_usage` request, which costs nothing.
`context_window` is the model's own maximum, from the result of a turn. The maximum in
`get_context_usage` is not used, because it is the auto-compact window.

`CompactAgent` (`agentctl compact`) compacts an agent's session. The operator can
compact any agent, an agent only those below it. It is an error for a stopped agent,
one without a session and a harness that cannot do it (`supports_compaction`).

- An idle agent is compacted at once, and the call returns the size before and after.
- An agent in a turn is compacted when the turn ends, and the call returns at once.
- Messages that arrive during the compaction wait and are delivered after it.
- Claude Code compacts on the message `/compact`. It is not a turn: agentd stores no
  message and expects no reply. Its cost counts towards the budget.

`Agent.compaction` says since when a compaction is requested or running, also for one
that Claude Code starts by itself. It is cleared when the compaction ends or fails, the
agent stops, its process dies or agentd restarts. A requested one is not tried again.

The usage limits belong to the one Claude account that all agents share. Each
process asks for them with Claude Code's `get_usage` request, which costs nothing:
when it starts, after every turn and once a minute during one. agentd saves
the latest answer, so that it survives a restart. The numbers do not change while no
agent works. Each limit therefore has the time it was read (`read_time`), and clients
must not show its percentage as current once `reset_time` has passed. The same version of Claude
Code has answered in two shapes: with the fields `five_hour`, `seven_day` and
`model_scoped`, and with a list `limits`. agentd reads the fields first and takes
what they lack from the list. After a process's first model call the answer has only
the 5-hour and weekly limits, so agentd keeps the last known limits of single models
until they reset. Those are therefore only as fresh as the latest process start.

## Storage and restarts

- Socket: `$XDG_RUNTIME_DIR/agentboard/agentd.sock`
- Database: `~/.agents/agentboard/agentd.db` (SQLite, WAL)
- Attached files: `~/.agents/agentboard/attachments/<id>/<name>`. They are kept as
  long as the messages, which are never deleted.
- Tables: `agents`, `sessions`, `messages`, `deliveries`, `events`, `account_limits`,
  `schedules`, `runs`, `shared_instructions`
- Every change is written with its event in one transaction, so a client that
  reconnects with its last `sequence` misses nothing.
- agentd runs as a systemd user unit. Stopping it stops its agents. On start,
  interrupted turns end with `STOP_REASON_ERROR` and agents return to idle.
- A process reads its agent's instructions only when it starts. A change to them
  therefore closes the process once the agent is idle, and the next message resumes
  the session in a new one.
- A program on top of agentd can add to the instructions, without agentd reading what
  it says: `SetSharedInstructions` for all agents, also future ones, and
  `extra_instructions` in `UpdateAgent` for one. Both are optional and only for the
  operator. They are stored, so agents have them while that program is down, and they
  leave the `system_prompt` given at spawn alone.
- Agents have no pictures or personalities here; those belong to programs on top. Older
  databases may still have them. agentd refuses to start on such a database, and leaves
  it unchanged, unless `saved-fields.json` next to it lists every value as copied:
  `{"AGENT_ID": {"personality": true, "picture": "PICTURE_ID"}}`. The program that has
  the copies writes that file. Then agentd removes the values. `agentd -check FILE`
  only tells whether a file is complete, also while agentd is running. Picture files
  in `~/.agents/agentboard/pictures` stay, but nothing uses them any more.
- A resumed agent gets the current instructions, not those it started with, so
  updates to agentd reach existing agents once their process restarts.
- Idle processes are unloaded after a while and resumed by the next message.

## Testing

Target: 90% statement coverage of handwritten code; generated code is excluded.

- A fake harness binary replays scripted output, so tests need no network, no
  tokens and no real CLI. It also simulates crashes and slow turns.
- Integration tests run the real daemon on a temporary socket and database.
- Opt-in tests run real agents on Haiku. They catch changes in Claude Code's
  format and show whether agents still follow the instructions:
  `AGENTBOARD_REAL_CLAUDE=1 go test -run TestReal ./modules/agentboard`
- `modules/agentboard/cover.sh` runs everything else and enforces the target.

## Not in this version

- Sandboxing and permission requests. Until then agents run as the local user,
  Claude in `auto` permission mode with prompts denied instead of left waiting.
  The parent and child rules prevent accidents; they are not a security boundary.
- An ACP bridge for editors.
- Remote access.
- Removing old events. The `events` table grows until this is added.

## Next

1. Codex and generic ACP adapters
2. AgentLens with a single chat
