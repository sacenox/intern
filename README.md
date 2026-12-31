# intern

`irvc` bridge and ACP runner for coding agents.

`intern daemon` connects to `irvc` over WebSocket, drives a single long-lived ACP subprocess (default `agy acp`; other ACP agents such as `opencode acp` are supported via `acp_command`) with per-thread sessions, attaches `intern mcp` to each session, and enforces chat behavior deterministically.

## Architecture

- **`intern daemon`** holds `INTERN_IRVC_TOKEN` (stripped from the ACP subprocess environment), connects to `irvc` over `/api/ws` (reconnecting with exponential backoff up to 30s and catching up unread DMs and direct mentions on connect), persists state under `state_dir` (`0700` dir, `0600` files), and serves a local HTTP JSON API over a Unix socket (`0600`).
  - `events.jsonl` and `cursor`: durable, deduplicated event queue. `cursor` holds the contiguous ack position followed by any out-of-order acks, so a restart replays only unfinished events. Stopping the daemon sends `session/cancel` for running turns and retries them on the next start.
  - `channels.json`: per-channel `lastSeenId`, `lastSeenAt`, and active thread reply tracking.
  - `sessions.json`: per-thread ACP session mappings (`<channelId>:<threadRootId>` for thread replies, `<channelId>:<messageId>` for new top-level DMs and mentions).
  - Events for the same thread run sequentially while distinct threads run concurrently. Already-loaded sessions are reused directly; saved sessions not yet loaded in the ACP process use `session/resume` or `session/load`, whichever the agent advertises (falling back to `session/new`). Idle non-busy sessions are closed once past `session_idle_ttl_sec`, checked at that interval or every 5 minutes, whichever is shorter.
  - Permission requests from ACP are approved only for `intern` MCP tools (exact tool name match, including `agy`'s `mcp_intern_*` and `call_mcp_tool` for the `intern` server) and denied otherwise (no interactive approval handler). Grant other tools in the agent's own configuration or mode (default `acp_mode: "auto"` for `agy`).
- **`intern mcp`** runs the stdio JSON-RPC MCP server attached automatically by `intern daemon` to each ACP session. Every session gets the same server definition so agents that share one MCP server between sessions in a directory (such as `opencode`) work cleanly too. The daemon puts `turn=<channelId>:<messageId>` in each `EVENT` header, the agent passes it as the `turn` argument, and the daemon rejects calls whose turn is not active. Run one daemon per `repos_dir` for the same reason.
- **`intern status`** queries the daemon Unix socket and prints connection state, bot identity, `repos_dir`, allowlists, queue counts (`totalEvents`, `unreadEvents`, `cursor`), active session count, and `lastError` as JSON.

## MCP tools

| Tool | Arguments | Behavior |
| --- | --- | --- |
| `intern_reply` | `turn`, `body`, `mode?`, `channel_id?` | Post Markdown to `irvc` and mark the channel read |
| `intern_upload` | `turn`, `path`, `caption?`, `mode?`, `channel_id?` | Upload an image or video and post it with an optional caption |
| `intern_react` | `turn`, `reaction`, `message_id?` | Toggle a Unicode emoji, `:custom:` name, or alias (`+1`/`thumbsup`, `-1`/`thumbsdown`, `heart`, `laugh`/`joy`) |
| `intern_catchup` | `turn`, `channel_id?`, `since?`, `limit?`, `peek?` | Read unread messages and active thread replies since the stored cursor |
| `intern_history` | `turn`, `channel_id?`, `limit?`, `before?`, `since?` | Read recent channel or DM messages (default limit 30, or `context_max_messages` with `since`; max 500) |
| `intern_thread` | `turn`, `message_id?` | Read a thread root message and all replies |
| `intern_channels` | none | List allowed channels and DMs with unread counts |
| `intern_status` | none | Return daemon connection state, bot identity, repos dir, queue counts, and session count |

Optional `channel_id` and `message_id` parameters default to the active turn's channel, thread, or triggering message.

## Deterministic behavior

- **Pickup and typing:** `intern daemon` immediately toggles `👍` on the triggering message when a turn starts and sends typing indicators every 4 seconds until the turn finishes.
- **Prompt context:** When driving `agy acp`, `intern` attaches `_meta.antigravity` (`eagerMcpServers: ["intern"]` and `systemPrompt.append`) on `session/new` and `session/resume`; for other ACP agents, fresh sessions start with an `INSTRUCTIONS` block holding the chat contract. Each turn sends an `EVENT` header and body, followed by a `CONTEXT ... END CONTEXT` block when additional context exists. Fresh sessions get a bounded window of up to 15 recent top-level messages and up to 5 most recently active threads (plus the triggering thread); resumed sessions get unread messages and active thread replies since `channels.json`'s `lastSeenId` (up to `context_max_messages`).
- **Threading and quoting:** Replies and uploads inside an existing thread stay locked to that thread. Top-level channel mentions always thread under the requesting message. Top-level DMs reply inline by default, adding `reply_to` only when newer messages arrived in the DM after the triggering message; passing `mode: "thread"` opens a work thread on the requesting message and keeps subsequent calls in that turn in the thread. Replies and uploads also mark the channel read and advance `channels.json`.
- **No silent drops:** If a turn finishes without calling `intern_reply`, `intern_upload`, or `intern_react`, `intern daemon` posts the agent's final message through the reply path. If the turn fails, is cancelled by a denied permission, or produces no text, the daemon posts a failure notice (without agent error details in shared channels). Repeating an identical reply within a turn posts it once. If guardrails block that fallback reply, the daemon prompts the session once to rewrite it and call `intern_reply`.
- **Privacy and secret guardrails:** Outbound reply bodies and upload captions are checked before sending. The configured `INTERN_IRVC_TOKEN` and common secret token patterns (`irvc_`, `ghp_`, `github_pat_`, `AIza`, `sk-`) are blocked everywhere. In `scope=shared` channels (default for all non-DM channels; DMs default to `private`), `repos_dir`, the user's home directory, `/home/<user>` or `/users/<user>` paths, and the local hostname (when at least 5 characters and not `localhost`) are rejected with an error so the agent rewrites cleanly.
- **Allowlists:** Both `allowed_channels` and `allowed_dm_users` are fail-closed (empty by default). Channel matching ignores leading `#`, is case-insensitive, and accepts channel names, numeric IDs, or `*` globs. `/me` actions do not trigger mentions.

## Install

Requires Go 1.27 or newer. Zero third-party dependencies.

```sh
make build
```

## Setup

1. Create a bot account on your `irvc` server:

   ```sh
   irvc bot create intern
   ```

2. Write `$XDG_CONFIG_HOME/intern/config.json` (defaults to `~/.config/intern/config.json`):

   ```json
   {
     "irvc_url": "https://irvc.example.com",
     "repos_dir": "/home/you/workbench",
     "allowed_channels": ["*-dev"],
     "allowed_dm_users": ["alice"]
   }
   ```

3. Run the daemon with the token in the environment:

   ```sh
   export INTERN_IRVC_TOKEN="irvc_..."
   ./intern daemon
   ```

## CLI usage

```sh
intern [global flags] <command> [args]
```

- Global flags (before `<command>`): `--config`, `--irvc-url`, `--repos-dir`, `--socket`, `--state-dir`
- `intern daemon [--acp-cmd CMD] [--model MODEL] [--thought-level LEVEL] [--mode MODE]`
- `intern mcp`
- `intern status`

## Configuration

Precedence is CLI flag, then `$INTERN_*` environment variable, then the config file (`--config`, `$INTERN_CONFIG`, or `$XDG_CONFIG_HOME/intern/config.json`).

| Key | Env var | Flag | Meaning |
| --- | --- | --- | --- |
| none | `INTERN_CONFIG` | `--config` (global) | Config file path (default `$XDG_CONFIG_HOME/intern/config.json`) |
| `irvc_url` | `INTERN_IRVC_URL` | `--irvc-url` (global) | Base URL of the `irvc` server (required for `daemon`) |
| `repos_dir` | `INTERN_REPOS_DIR` | `--repos-dir` (global) | Root directory of repositories; used as ACP `cwd` and blocked in shared channels (default: current working directory) |
| `socket_path` | `INTERN_SOCKET` | `--socket` (global) | Local Unix socket path (default `$XDG_RUNTIME_DIR/intern.sock`, fallback `<state_dir>/intern.sock`) |
| `state_dir` | `INTERN_STATE_DIR` | `--state-dir` (global) | State directory for queue, cursors, and ACP sessions (default `$XDG_STATE_HOME/intern`) |
| `allowed_channels` | `INTERN_ALLOWED_CHANNELS` | none | Allowed channel names, IDs, or `*` globs (comma-separated in env); defaults to empty (fail-closed) |
| `allowed_dm_users` | `INTERN_ALLOWED_DM_USERS` | none | Allowed DM usernames or `*` globs (comma-separated in env); defaults to empty (fail-closed) |
| `channel_scopes` | none | none | Map of channel ID or name to `private` or `shared` (defaults: `private` for DMs, `shared` for channels) |
| `acp_command` | `INTERN_ACP_COMMAND` | `--acp-cmd` (`daemon`) | ACP server command (JSON string array in config, whitespace-separated in env/flag; default `["agy", "acp"]`; supports other ACP agents such as `["opencode", "acp"]`) |
| `acp_model` | `INTERN_ACP_MODEL` | `--model` (`daemon`) | Optional model ID, applied through the agent's `model` session config option (e.g. `gemini-4-neon` for `agy`; `opencode models` lists values for `opencode`) |
| `acp_thought_level` | `INTERN_ACP_THOUGHT_LEVEL` | `--thought-level` (`daemon`) | Optional reasoning effort, applied through the agent's `thought_level` session config option (e.g. `low`, `medium`, `high`, `xhigh`) |
| `acp_mode` | `INTERN_ACP_MODE` | `--mode` (`daemon`) | Agent mode, applied through the agent's `mode` session config option or `session/set_mode` (default `auto` for `agy`; use `none` to leave a non-AGY agent's own default mode, or pass an explicit mode such as `plan` or `build`) |
| `session_idle_ttl_sec` | `INTERN_SESSION_IDLE_TTL_SEC` | none | Seconds before idle ACP sessions are closed (default `3600`) |
| `context_initial_limit` | `INTERN_CONTEXT_INITIAL_LIMIT` | none | Max recent top-level messages returned by `intern_catchup` when a channel has no cursor (default `50`) |
| `context_max_messages` | `INTERN_CONTEXT_MAX_MESSAGES` | none | Max unread top-level messages paginated per catch-up and default `intern_history` limit with `since` (default `200`) |
| none | `INTERN_IRVC_TOKEN` | none | Bot bearer token, read from environment only (required for `daemon`) |

## Development

```sh
make check  # gofmt check, go vet, go test -race
make build  # build ./intern
make test   # go test ./...
make fmt    # gofmt -w .
make verify # end to end with a real irvc and agy acp (or another ACP agent via --acp-cmd) in a throwaway HOME
```

`make verify` needs a built `../irvc/irvc` and an authenticated `agy` (or another ACP harness via `--acp-cmd`). Pass options with `make verify ARGS="routing --model gemini-4-neon --keep"` (or `ARGS="--acp-cmd 'opencode acp' --mode none --model <id>"`).
