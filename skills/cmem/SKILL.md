---
name: cmem
description: Search and read past Claude Code and OpenCode conversations with cmem (SQLite full-text search). Use it when you need to recall earlier discussions, decisions or investigations ("we decided this before", "what did we try last time?", "why did we drop option B?"), or when you need the part of the current session that compaction removed from context.
---

# Recall past conversations with cmem

Claude Code sessions are imported into `~/.local/share/cmem/cmem.db` by hooks (`Stop` and `SessionEnd`). OpenCode sessions are imported via its API by a plugin after each execution. The database keeps the conversations even after the source transcripts are removed.
Run `cmem` from Bash. Its output is size-limited, so you can read it directly.

## Steps

1. **Search**: `cmem search <terms...>`. Terms are ANDed, and the 20 newest hits are shown.
   - Filters:
     - `-p <part of the project name>`: matches the working directory.
     - `--since 2026-01-01` and `--until`: limit the dates.
     - `--role user`: only user messages.
   - Git branches are not stored. If the work had its own worktree, `-p <directory name>` matches the working directory.
   - Only `text` (message bodies) is searched by default:
     - `-t tool_use` for commands and file paths
     - `-t tool_result` for command output such as errors
     - `-t all` for everything
   - The index is trigram-based. Terms of 3 or more characters use it, including in languages written without spaces (Japanese, Chinese, Korean). A shorter term makes the search scan every message. The results are the same, only slower.
   - If nothing matches, rephrase, drop terms, or try `-t all`.
2. **Read around a hit**: `cmem show <id>`, with the `[id]` at the start of a hit.
   - It follows the parent links and shows only the branch of the conversation the message is on.
   - `-B` / `-A` set how many messages to show before and after. `-t text` shows message bodies only. `-w` sets the characters per message.
   - To continue, run the `cmem show <id> -B 0 -A N` printed at the end.
3. **Find sessions by attribute**: a session can carry `key=value` attributes, for example `topic=login`.
   - `cmem sessions -a topic=login` lists the sessions that have it.
   - `cmem attr list --key topic` shows the values in use.
   - Attributes exist only on sessions someone tagged. If this finds nothing, fall back to full-text search.
   - To restrict a search to those sessions: `cmem search <terms> -a topic=login`.
   - To tag the current session: `cmem attr set key=value`. Do this only when the user or another skill asks for it.
4. **Browse sessions**:
   - `cmem sessions -p <project> --title <words>` lists sessions.
   - `cmem log <session-id prefix> --tail 30` shows one session's conversation in order.

## When reading results

- A message marked `[abandoned-by-rewind]` is on a branch a rewind discarded. It is an approach that was not kept, so do not treat it as a decision. `--live` excludes these messages from search.
- `compact_summary` is the automatic summary written at compaction, not the original conversation. Check details against the original messages.
- When you report what you found, say which session it came from: the date, the project and the session title. A decision may have been reversed later.
- Imports run at the end of every turn. The database holds the current session up to the previous turn.

## Troubleshooting

- `cmem stats` shows the counts and the database location.
- Import errors are logged to `~/.local/share/cmem/cmem.log`. The log never contains conversation content.
- If an import seems to be missing, run `cmem import --all`. Unchanged files are skipped, so it is safe to run at any time.
- For OpenCode, run `cmem import --opencode` to backfill or repair missing sessions. Check `cmem integration status opencode` for the automatic importer.
