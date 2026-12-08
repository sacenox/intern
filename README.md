# intern

Headless chat bridge and MCP sidecar that lets any coding agent act as a generalist intern over `irvc`.

`intern` does not run a coding agent or bill an LLM API. You run your own coding agent (Claude Code, Codex, Antigravity, OpenCode) in a terminal at your repos folder and point it at `intern`.

## Architecture

- `intern daemon` holds `INTERN_IRVC_TOKEN`, stays connected to `irvc` over `/api/ws`, catches up unread DMs and direct `@intern` mentions on start and reconnect, tracks per-channel read cursors and active thread replies in `$XDG_STATE_HOME/intern/channels.json`, appends each event to `$XDG_STATE_HOME/intern/events.jsonl` and each trace to `$XDG_STATE_HOME/intern/traces.jsonl`, and serves a local Unix socket at `$XDG_RUNTIME_DIR/intern.sock` (`0600`).
- `intern watch` streams one `EVENT` line per incoming message followed by a `CONTEXT ... END CONTEXT` block whenever unread channel messages, active thread replies, an older thread root, or a truncated message body exist since the channel's last-seen cursor (`--once` drains any unread backlog as a batch or waits for the next event, then exits; `--no-context` omits context blocks). A cursor file (`$XDG_STATE_HOME/intern/cursor`) tracks event delivery so events arriving between `--once` runs are never dropped.
- `intern acp` runs `agy acp --sandbox` (or another ACP server via `acp_command`) directly against `intern daemon`, attaching `intern mcp` automatically, persisting the ACP session ID in `$XDG_STATE_HOME/intern/acp_session.json`, feeding drained `EVENT` and `CONTEXT` batches as turns, recording tool call traces, auto-allowing `intern`'s own chat MCP tools, and routing every other `session/request_permission` (including outside-sandbox host commands) to `irvc` for human approval (`👍` or `👎`, or `y` or `n`).
- `intern mcp` runs a stdio MCP server over the daemon socket, and `intern catchup`, `reply`, `thread`, `react`, `history`, `upload`, `channels`, `read`, `typing`, `approve`, `active`, `commit`, `pr`, `hook`, `ui`, and `status` expose the same actions on the CLI. The coding agent never sees `INTERN_IRVC_TOKEN`.
- `intern ui` serves a local read-only web view (default `127.0.0.1:7337`) that groups `traces.jsonl` under their triggering `events.jsonl` chat requests, promotes external side effects (GitHub PRs and issues, git pushes and commits, SSH commands, MCP calls, approvals, chat replies, and failures), and streams live updates over SSE when the daemon is running. It also works offline directly against `$XDG_STATE_HOME/intern`.

## Install

Requires Go 1.27 or newer. Zero third-party dependencies.

```sh
make build
```

## First steps

1. Create a bot account on your `irvc` server:

   ```sh
   irvc bot create intern
   ```

2. Write `$XDG_CONFIG_HOME/intern/config.json`:

   ```json
   {
     "irvc_url": "https://chat.example.com",
     "repos_dir": "/home/you/repos",
     "allowed_channels": ["dev"],
     "allowed_dm_users": ["alice"]
   }
   ```

3. Start both `intern daemon` and `intern acp` together with the token in the environment (`make run` strips `INTERN_IRVC_TOKEN` before launching `intern acp`):

   ```sh
   export INTERN_IRVC_TOKEN="irvc_..."
   make run
   ```

   Pass extra ACP flags with `make run ACP_ARGS="--new-session --cwd /home/you/repos"`.

4. To run the two processes separately or use another agent with MCP, run `./intern daemon` in one terminal and either `./intern acp` or register `./intern mcp` with [skills/intern/SKILL.md](skills/intern/SKILL.md).

## Agent lifecycle hooks

`intern` includes three hook commands compatible with agent `hooks.json` (`PreToolUse`, `PostToolUse`, and `Stop`):

- `intern hook pre-tool` gates unsandboxed `run_command` calls (`BypassSandbox: true`) by posting the command to the active channel or thread (falling back to your approval DM). React `👍` (or reply `y`) to approve, `👎` (or `n`) to deny, or let it time out to fall back to the local terminal prompt. When `enforce_git_tools` is enabled, it also denies raw `git commit` and `gh pr create` calls and directs the agent to `intern commit` and `intern pr` so `Co-Authored-By` trailers and PR footers are added deterministically.
- `intern hook post-tool` reads the `PostToolUse` stdin payload, scrubs secret values, classifies external effects and links, and appends a trace entry to `$XDG_STATE_HOME/intern/traces.jsonl` linked to the active chat event.
- `intern hook stop` checks `watchers` in `intern status` and asks the agent to re-arm `intern watch --once` if the daemon is connected with zero active watchers.

## Observability and trace review

- `intern daemon` appends structured trace entries to `$XDG_STATE_HOME/intern/traces.jsonl` (`0600`) for chat replies, uploads, reactions, approvals, `intern commit`, `intern pr`, MCP tool calls, `PreToolUse` denials, and `PostToolUse` hook records. Secrets (`INTERN_IRVC_TOKEN`, bearer tokens, GitHub PATs, and `TOKEN=` or `API_KEY=` assignments) are redacted before writing to disk.
- Run `intern ui [--listen 127.0.0.1:7337]` to inspect tasks, promoted external effects, failures, and timelines in a browser, or set `ui_listen` in `config.json` to have `intern daemon` serve the UI automatically.

## Deterministic commits and PRs

- `intern active` prints the current active chat context (event sequence, channel, message ID, thread root, author, and resolved `coAuthor`) from the daemon.
- `intern commit [--repo DIR] [--co-author "Name <email>"] [--no-co-author] [git commit args...]` looks up the active requester in `users` and appends `--trailer "Co-Authored-By: Name <email>"` automatically.
- `intern pr [--repo-dir DIR] [gh pr create args...]` wraps `gh pr create` and appends a footer referencing the requesting user, channel or DM, thread, and message ID.

Example `.agents/hooks.json`:

```json
{
  "intern-bridge": {
    "PreToolUse": [
      {
        "matcher": "run_command",
        "hooks": [
          {
            "type": "command",
            "command": "intern hook pre-tool --timeout 180",
            "timeout": 190
          }
        ]
      }
    ],
    "PostToolUse": [
      {
        "matcher": "*",
        "hooks": [
          {
            "type": "command",
            "command": "intern hook post-tool",
            "timeout": 5
          }
        ]
      }
    ],
    "Stop": [
      {
        "type": "command",
        "command": "intern hook stop",
        "timeout": 5
      }
    ]
  }
}
```

## Configuration

Precedence is `--flag`, then `$INTERN_*` environment variable, then `$XDG_CONFIG_HOME/intern/config.json`.

| Key | Env var | Flag | Meaning |
| --- | --- | --- | --- |
| `irvc_url` | `INTERN_IRVC_URL` | `--irvc-url` | Base URL of the `irvc` server |
| `repos_dir` | `INTERN_REPOS_DIR` | `--repos-dir` | Root directory of repositories the intern works in |
| `socket_path` | `INTERN_SOCKET` | `--socket` | Local Unix socket path (default `$XDG_RUNTIME_DIR/intern.sock`) |
| `state_dir` | `INTERN_STATE_DIR` | `--state-dir` | Directory for `events.jsonl`, `traces.jsonl`, and `cursor` |
| `ui_listen` | `INTERN_UI_LISTEN` | none | Optional HTTP listen address (such as `127.0.0.1:7337`) for `intern daemon` to serve the local observability UI |
| `allowed_channels` | `INTERN_ALLOWED_CHANNELS` | none | Optional list of allowed channel names or IDs (unset allows all, `[]` allows none) |
| `allowed_dm_users` | `INTERN_ALLOWED_DM_USERS` | none | Optional list of allowed DM usernames (unset allows all, `[]` allows none) |
| `channel_scopes` | none | none | Optional map of channel ID or name to visibility scope (`private` or `shared`) |
| `approval_routing` | `INTERN_APPROVAL_ROUTING` | none | Approval target routing: `active` (default, active channel/thread with DM fallback) or `dm` |
| `approval_channel` | `INTERN_APPROVAL_CHANNEL` | none | Fallback DM username or channel ID for `intern approve` (defaults to first approver DM) |
| `approval_users` | `INTERN_APPROVAL_USERS` | none | Usernames authorized to approve commands (defaults to `allowed_dm_users`) |
| `approval_allow_channel_members` | `INTERN_APPROVAL_ALLOW_CHANNEL_MEMBERS` | none | Allow any non-bot member of an allowed shared channel to approve or deny commands posted in that channel |
| `approval_allow` | `INTERN_APPROVAL_ALLOW` | none | Command prefixes or `*` globs auto-allowed by `intern hook pre-tool` without prompting in chat |
| `approval_ask` | `INTERN_APPROVAL_ASK` | none | Command prefixes or `*` globs that always prompt in chat (overrides `approval_allow`) |
| `approval_timeout_sec` | `INTERN_APPROVAL_TIMEOUT_SEC` | none | Default seconds to wait for chat approval (default `180`) |
| `users` | none | none | Map of chat usernames to `{"name", "email"}` used by `intern commit` for `Co-Authored-By` trailers |
| `enforce_git_tools` | `INTERN_ENFORCE_GIT_TOOLS` | none | When true, `intern hook pre-tool` denies raw `git commit` and `gh pr create` in favor of `intern commit` and `intern pr` |
| `watch_context` | `INTERN_WATCH_CONTEXT` | `--no-context` | Attach unread channel and thread context blocks to `intern watch` events (default `true`) |
| `context_initial_limit` | `INTERN_CONTEXT_INITIAL_LIMIT` | none | Max recent top-level messages loaded on a channel's first catch-up before a cursor exists (default `50`) |
| `context_max_messages` | `INTERN_CONTEXT_MAX_MESSAGES` | none | Max unread top-level messages paginated per catch-up once a cursor exists (default `200`) |
| `acp_command` | `INTERN_ACP_COMMAND` | `--cmd` | Command and args for `intern acp` (default `["agy", "acp", "--sandbox"]`) |
| `acp_model` | `INTERN_ACP_MODEL` | `--model` | Optional ACP model ID selected via `session/set_model` |
| none | `INTERN_IRVC_TOKEN` | none | Bot bearer token, read from environment only |

## Development

```sh
make check
make build
python3 scripts/verify.py
```
