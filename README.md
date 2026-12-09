# intern

`irvc` bridge and ACP runner for coding agents.

`intern daemon` connects to `irvc` over WebSocket, drives a local `agy acp` process with per-thread sessions (`session/new` for new mentions/DMs, `session/resume` for thread follow-ups), attaches `intern mcp` directly to each session, and enforces chat behavior deterministically.

## Architecture

- `intern daemon` holds `INTERN_IRVC_TOKEN` (never exposed to the agent), maintains per-channel read cursors (`channels.json`), a durable event queue (`events.jsonl`, `cursor`), and per-thread ACP session mappings (`sessions.json`) in `$XDG_STATE_HOME/intern`, and serves MCP over `$XDG_RUNTIME_DIR/intern.sock` (`0600`).
- `intern mcp` runs the stdio MCP server attached automatically by `intern daemon` to each ACP session. Tools: `intern_reply`, `intern_upload`, `intern_react`, `intern_catchup`, `intern_history`, `intern_thread`, `intern_channels`, and `intern_status`.
- `intern status` prints daemon connection state, queue counts, and active session count as JSON.

## Deterministic behavior

- **Pickup & context:** `intern daemon` immediately toggles `👍` on the triggering message, sends typing indicators while a turn runs, and injects unread `CONTEXT ... END CONTEXT` blocks directly into each ACP prompt.
- **Threading & quoting:** Channel mentions always thread under the requesting message (and replies inside an existing thread stay locked to that thread). Top-level DMs reply inline by default (with optional `mode: "thread"`), and `reply_to` is computed against live channel state (omitted when the trigger is already the latest message, added when newer messages arrived after it).
- **No silent drops:** If a turn finishes without calling `intern_reply`, `intern_upload`, or `intern_react`, `intern daemon` posts the final response through the deterministic reply path.
- **Privacy & secret guardrails:** Outbound messages containing secrets are blocked everywhere; messages in `scope=shared` channels containing local machine paths or hostnames are rejected with an actionable error so the agent rewrites cleanly.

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

2. Write `$XDG_CONFIG_HOME/intern/config.json`:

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

## Configuration

Precedence is `--flag`, then `$INTERN_*` environment variable, then `$XDG_CONFIG_HOME/intern/config.json`.

| Key | Env var | Flag | Meaning |
| --- | --- | --- | --- |
| `irvc_url` | `INTERN_IRVC_URL` | `--irvc-url` | Base URL of the `irvc` server |
| `repos_dir` | `INTERN_REPOS_DIR` | `--repos-dir` | Root directory of repositories the intern works in |
| `socket_path` | `INTERN_SOCKET` | `--socket` | Local Unix socket path (default `$XDG_RUNTIME_DIR/intern.sock`) |
| `state_dir` | `INTERN_STATE_DIR` | `--state-dir` | State directory for queue, cursors, and ACP sessions |
| `allowed_channels` | `INTERN_ALLOWED_CHANNELS` | none | Allowed channel names, IDs, or `*` globs (such as `*-dev` or `*`); defaults to none (fail-closed) |
| `allowed_dm_users` | `INTERN_ALLOWED_DM_USERS` | none | Allowed DM usernames or `*` globs; defaults to none (fail-closed) |
| `channel_scopes` | none | none | Map of channel ID or name to visibility scope (`private` or `shared`) |
| `acp_command` | `INTERN_ACP_COMMAND` | `--acp-cmd` | ACP server command (default `agy acp`) |
| `acp_model` | `INTERN_ACP_MODEL` | `--model` | Optional model ID for ACP sessions |
| `acp_mode` | `INTERN_ACP_MODE` | `--mode` | ACP permission mode (default `auto`) |
| `session_idle_ttl_sec` | `INTERN_SESSION_IDLE_TTL_SEC` | none | Seconds before idle ACP sessions are closed (default `3600`) |
| `context_initial_limit` | `INTERN_CONTEXT_INITIAL_LIMIT` | none | Max recent top-level messages on a channel's first catch-up (default `50`) |
| `context_max_messages` | `INTERN_CONTEXT_MAX_MESSAGES` | none | Max unread top-level messages paginated per catch-up (default `200`) |
| none | `INTERN_IRVC_TOKEN` | none | Bot bearer token, read from environment only |

## Development

```sh
make check
make build
```
