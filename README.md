# cmem

**cmem** stands for **Conversation Memory**.

Full-text recall of past Claude Code and OpenCode conversations, for agents.

cmem copies Claude Code session transcripts (`~/.claude/projects/<project>/<session>.jsonl`) into a SQLite database with an FTS5 trigram index. An agent can then search and read past conversations from the command line: earlier decisions, approaches that were tried and dropped, and why.

There is no cmem resident process and no MCP server. Claude Code hooks import transcripts as they grow; an OpenCode plugin imports sessions via the OpenCode V2 API after each execution. Agents read the database through the `cmem` CLI, which a skill tells them how to use.

## Why

- **Transcripts expire.** Claude Code deletes transcripts after `cleanupPeriodDays` (30 days by default). The database keeps them after that.
- **Raw JSONL is hard to grep.** Most lines are request records, attachments and file-history snapshots, and a hit is a large JSON blob. cmem stores only the conversation. Each session has its title and working directory.
- **Rewinds leave dead branches.** A rewind appends the new conversation after the old one, and the abandoned branch stays in the file. cmem follows the parent links, so an agent can tell an abandoned approach from the one that was kept.

Compaction does not lose data: the JSONL keeps everything before the `compact_boundary` line. Recovering compacted context is not the motivation here, but `cmem log` and `cmem show` can read it.

## Requirements

- Go 1.25+
- Linux or macOS. The hook detaches the import with `setsid`.

The SQLite driver is `modernc.org/sqlite`, which needs no cgo. Its first build compiles a large amount of generated code and is heavy on CPU and disk I/O. To keep the machine usable during it, lower the priority:

```sh
# Linux
nice -n 19 ionice -c3 env GOMAXPROCS=2 GOFLAGS=-p=1 go build -o cmem .
# macOS
taskpolicy -b env GOMAXPROCS=2 GOFLAGS=-p=1 go build -o cmem .
```

Later builds use the build cache and take a few seconds.

## Install

Installing cmem takes three steps: the binary, the integration, and the skill.

### 1. Binary

Install from GitHub (the executable is placed in `$(go env GOBIN)`, or in `$(go env GOPATH)/bin` when that is empty; the directory must be on your `PATH`):

```sh
go install github.com/natsuki-engr/cmem@latest
```

Or build from a local checkout:

```sh
go build -o cmem .
install -m 755 cmem ~/.local/bin/cmem
```

Import existing Claude Code transcripts once:

```sh
cmem import --all
```

### 2. Hooks

```sh
cmem integration install claude
```

This registers two hooks and one permission rule in `~/.claude/settings.json` (or `$CLAUDE_CONFIG_DIR/settings.json`):

- a `Stop` hook, which imports after every turn, so the database is at most one turn behind
- a `SessionEnd` hook, which covers sessions that end without a final `Stop`
- the `Bash(cmem:*)` permission rule, so agents can run the CLI without a prompt

Both hooks run `<absolute path of this binary> hook --integration=N`. `cmem hook` reads `transcript_path` from the hook input on stdin, starts `cmem import` in a detached process and returns at once. It never fails the hook and never delays the turn.

How the command edits the file:

- It is idempotent. It removes every earlier cmem hook entry before adding the current ones.
- It leaves other hooks and settings untouched, and keeps the order of keys.
- Before writing, it copies the previous file to `settings.json.cmem-backup`.

To check or remove the setup:

```sh
cmem integration status      # current / outdated / not installed, and whether the skill is installed
cmem integration uninstall   # removes the cmem hooks and the permission rule
```

`N` is the integration version. When a new release changes the hook entries, `status` reports `outdated` until `install` is run again. Run `install` again also after moving the binary, because the hooks use its absolute path.

### 3. Skill

The agent skill is [`skills/cmem`](skills/cmem). It tells agents when to use cmem (for example, "we decided this before" or "what did we try last time") and how: `search`, then `show`. A skill loads only when it is relevant, so it adds nothing to the context of unrelated sessions.

Install it with the GitHub CLI (`gh skill` is in preview):

```sh
gh skill install natsuki-engr/cmem cmem --agent claude-code --scope user
# or from a local checkout:
gh skill install ./cmem cmem --from-local --agent claude-code --scope user
```

A local install copies the files. After you change `skills/cmem/SKILL.md`, run the command again with `-f`.

### OpenCode

With the binary installed in its final location:

```sh
cmem integration install opencode
cmem import --opencode                 # one-time backfill of existing sessions
cmem integration status opencode
```

The install writes a global plugin to `~/.config/opencode/plugins/cmem.ts` (or `$XDG_CONFIG_HOME/opencode/plugins/cmem.ts`). It subscribes to execution-completion events and runs `cmem import --opencode --session <id>` in the background. It does not send conversation content to an external service: the `opencode api` command reads from your local OpenCode service. If the binary moves, rerun install. `cmem integration uninstall opencode` removes only the cmem plugin; it does not delete imported data.

OpenCode discovers the same skill from `~/.claude/skills/cmem` if you have already installed it for Claude Code. Alternatively, install it in `~/.config/opencode/skills/cmem/SKILL.md` using your preferred skill installer. OpenCode sessions are stored as `opencode:ses_…` in the shared database so IDs do not collide. The OpenCode import stores user text, assistant text/reasoning, and tool inputs/results; it deliberately excludes attached skill bodies, binary media, and model-native metadata. Session snapshots may be replaced as they change, but manual attributes remain.

## Usage

```
search                   Full-text search across past conversations, newest first.
show                     Show the conversation around a message, along its own branch.
log                      Show a session's conversation in order.
sessions                 List sessions, most recently active first.
attr set|rm|list         Manage key=value attributes attached to sessions.
stats                    Show database counts.
import                   Import transcripts into the database.
integration install|uninstall|status
                         Register or remove the Claude Code hooks and permission.
```

`cmem --help` and `cmem <command> --help` list every flag. The help is generated from the flag definitions in `cli.go` with [kong](https://github.com/alecthomas/kong). The most used flags:

- `search <query...>`
  - `-p` project
  - `-a K=V` attribute (repeatable)
  - `--since` and `--until`
  - `-t` block types (comma-separated)
  - `--live`
  - `-n` limit
  - `-w` snippet width
- `show <message-id>`
  - `-B` and `-A` (messages before and after)
  - `-t` block types
  - `-w` width
- `log <session>`
  - `--head` or `--tail`
  - `--all`
- `sessions`
  - `-p` project
  - `-a K=V` attribute
  - `--title`
  - `--since` and `--until`
- `attr set [-s SESSION] KEY=VALUE...`. The default session is `$CLAUDE_CODE_SESSION_ID`.

A typical lookup:

```sh
$ cmem search timeout -p my-repo -n 3
[1545] 2026-01-15 10:20 9f1c2b7a assistant/text | my-repo "Retry on timeout"
    …raised the timeout to 30 s and added one retry…
-- 1 of 1 hits (newest first, fts). Read around a hit: cmem show <id>

$ cmem show 1545 -B 4 -A 4
```

Flags may come before or after the positional arguments. Output is plain text with size limits, so an agent can read it directly. Usage errors exit with status 80, and other errors exit with status 1.

### Session attributes

A session can carry `key=value` attributes, so that a workflow can record facts that are not in the transcript, such as the topic of a session or the branch it was for:

```sh
cmem attr set topic=login branch=fix/login-timeout   # the current session ($CLAUDE_CODE_SESSION_ID)
cmem attr set -s 9f1c2b7a topic=billing              # an earlier session, by id prefix
cmem sessions -a topic=login                         # sessions on a topic
cmem sessions -a branch=fix/login-timeout            # sessions recorded with a branch
cmem search timeout -a topic=billing                 # full-text search within them
cmem attr list --key topic                           # the values in use, with session counts
```

- A key can have several values, for example a session that covered two topics.
- Keys use `a-z`, `0-9`, `_`, `.` and `-`. Values are free text.
- `sessions`, `show` and `log` print a session's attributes. Search hits do not, to keep the output short.
- The current session can get attributes during its first turn, before its transcript is imported.
- Git branches are not recorded automatically, because a session can switch branches partway through (see Caveats). When the branch matters, record it as an attribute, like `branch=` above.

### Search behaviour

- Terms separated by spaces are ANDed.
- With the trigram index, terms of 3 or more characters, Japanese included, use FTS5. A term shorter than 3 characters, or a type that is not indexed (`tool_result`, `meta`), switches the search to `LIKE`, which scans every row. The last line of the output says which method was used.
- Only `text` is searched by default. Use `-t tool_use` for commands and file paths, `-t tool_result` for command output, and `-t all` for everything.
- A message left behind by a rewind is marked `[abandoned-by-rewind]`. `--live` leaves those messages out.

## What is stored

The scope follows [claude-recall](https://github.com/babarot/claude-recall):

| Stored | Not stored |
|---|---|
| User and assistant text | Request records, attachments, file-history snapshots and other bookkeeping lines |
| Thinking | Subagent conversations (`isSidechain`; `<session>/subagents/*.jsonl`) |
| Tool calls (name and full input JSON) | |
| Tool results, capped at 10,000 characters | |
| Slash command and skill expansions, injected context (`meta`) | |
| Compaction summaries (`compact_summary`) | |
| Images (decoded BLOBs) | |

The FTS index covers `text`, `thinking`, `tool_use` and `compact_summary`.

Per session, cmem keeps:

- the project directory name and the working directory (`cwd`)
- the Claude Code version, taken from the first line that has it
- the start and end times
- the first prompt
- the title: the `/rename` title (`custom-title`) or the automatic one (`ai-title`). For each, the last value in the transcript wins.

Session attributes (`cmem attr`) are stored only in the database. They cannot be rebuilt from transcripts, and re-imports never touch them.

The database is `~/.local/share/cmem/cmem.db`, created with mode 0600. It holds full conversations, including tool output, so treat it as sensitive. Errors go to `~/.local/share/cmem/cmem.log`. The log never contains conversation content.

Environment variables:

| Variable | Default |
|---|---|
| `CMEM_HOME` | `~/.local/share/cmem` |
| `CMEM_DB` | `$CMEM_HOME/cmem.db` |
| `CLAUDE_CONFIG_DIR` | `~/.claude`; transcripts are read from `$CLAUDE_CONFIG_DIR/projects` |

The database has no retention limit. You do not need to change `cleanupPeriodDays`: a session is imported every turn, long before its transcript expires.

## Design

### Incremental import

For each session, cmem records how far it has read (a byte offset and a line number) and a SHA-256 hash of the file's first 4 KiB.

- An import reads only the complete lines appended since the last one. A partly written last line is left for the next run.
- If the file is smaller than the recorded offset, or its first bytes changed, the file was replaced (for example, Claude Code set the old transcript aside as `*.jsonl.superseded-*`). The session's rows are then deleted and the whole file is imported again.
- Rows are keyed by `(session_id, uuid, block_index)` and inserted with `INSERT OR IGNORE`. Running an import twice gives the same rows.

### Concurrency

The `Stop` and `SessionEnd` hooks can import the same session at the same time.

- Every transaction is `BEGIN IMMEDIATE` (`_txlock=immediate`), with a `busy_timeout` of 60 s.
- An import reads the stored offset only after it holds the write lock, so concurrent imports run one after another and never read the same lines twice.
- On a new database, switching to WAL can return `SQLITE_BUSY` without waiting for `busy_timeout`, so the schema setup is retried.

### Rewinds and the conversation tree

Each transcript line carries a `uuid` and a `parentUuid`. After compaction, `compact_boundary` has a null `parentUuid` and links back through `logicalParentUuid`, which cmem treats as the parent. Every line that has a uuid goes into `nodes`, so the tree can be walked through lines that are not stored as messages.

One parent can have several children for two different reasons:

- **Parallel tool calls.** The next `tool_use` and the first `tool_result` share a parent. This is not a branch.
- **A rewind.** The new prompt is sent from the same parent as the prompt it replaces.

So the rule is: when one parent has two or more *prompt* children (user text, not a tool result), every prompt but the last in file order starts an abandoned branch. Each message's `abandoned_root` is the nearest abandoned prompt above it, or NULL when the message is on the live conversation. The labels are recomputed whenever a new prompt is imported.

`cmem show` uses the tree. Before the hit, it walks up the parent chain. After the hit, it lists the hit's descendants in file order that share the hit's `abandoned_root`. The result is the conversation as it happened on that branch, without the other branches mixed in.

### Schema (summary)

- `sessions`: one row per transcript, with its metadata and import state (`file_offset`, `next_line`, `head_hash`).
- `nodes`: `(session_id, uuid, parent_uuid, line_no, is_prompt)` for every line that has a uuid.
- `messages`: one row per content block, with `role`, `block_type`, `content`, `tool_name`, `tool_use_id`, `is_error`, `timestamp` and `abandoned_root`.
- `images`: decoded image data.
- `attrs`: `(session_id, key, value, source, created_at)`. `source` is `manual` for `cmem attr set`. It leaves room for attributes extracted automatically later.
- `messages_fts`: an external-content FTS5 table over `messages.content`, `tokenize='trigram'`, kept in sync by triggers.

## Caveats

- The transcript format is internal to Claude Code and can change in any release. Lines that cannot be parsed are counted and logged. If a release changes the line structure, check `cmem import` and `cmem.log`.
- Git branches are not stored. A session can switch branches partway through, so one branch per session would be misleading. When the branch matters, record it as a session attribute (`cmem attr set branch=...`). When work had its own worktree, `-p` matches the worktree's directory name.
- Sessions are told apart only by their folder and transcript. cmem does not track git remotes or group worktrees.
- `LIKE` searches scan every message. They are fast enough for tens of thousands of rows, but they do not use the index.

## License

[MIT](LICENSE)
