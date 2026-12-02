# intern

Headless chat bridge and MCP sidecar that lets any coding agent act as a generalist intern over `irvc`.

`intern` does not run a coding agent or bill an LLM API. You run your own coding agent (Claude Code, Codex, Antigravity, OpenCode) in a terminal at your repos folder and point it at `intern`.

## Architecture

- `intern daemon` holds `INTERN_IRVC_TOKEN`, stays connected to `irvc` over `/api/ws`, catches up unread DMs and direct `@intern` mentions on start and reconnect, appends each event to `$XDG_STATE_HOME/intern/events.jsonl`, and serves a local Unix socket at `$XDG_RUNTIME_DIR/intern.sock` (`0600`).
- `intern watch` streams one `EVENT` line per incoming message (`--once` exits after the first event for plain background shells). A cursor file (`$XDG_STATE_HOME/intern/cursor`) tracks delivery so events arriving between `--once` runs are never dropped.
- `intern mcp` runs a stdio MCP server over the daemon socket, and `intern reply`, `react`, `history`, `upload`, `channels`, `read`, `typing`, and `status` expose the same actions on the CLI. The coding agent never sees `INTERN_IRVC_TOKEN`.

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
     "repos_dir": "/home/you/repos"
   }
   ```

3. Start the daemon with the token in the environment:

   ```sh
   export INTERN_IRVC_TOKEN="irvc_..."
   ./intern daemon
   ```

4. Register `./intern mcp` in your coding agent (or use the CLI commands directly), install [skills/intern/SKILL.md](skills/intern/SKILL.md), open your coding agent in your repos folder, and tell it to use the `intern` skill.

## Configuration

Precedence is `--flag`, then `$INTERN_*` environment variable, then `$XDG_CONFIG_HOME/intern/config.json`.

| Key | Env var | Flag | Meaning |
| --- | --- | --- | --- |
| `irvc_url` | `INTERN_IRVC_URL` | `--irvc-url` | Base URL of the `irvc` server |
| `repos_dir` | `INTERN_REPOS_DIR` | `--repos-dir` | Root directory of repositories the intern works in |
| `socket_path` | `INTERN_SOCKET` | `--socket` | Local Unix socket path (default `$XDG_RUNTIME_DIR/intern.sock`) |
| `state_dir` | `INTERN_STATE_DIR` | `--state-dir` | Directory for `events.jsonl` and `cursor` |
| `allowed_channels` | `INTERN_ALLOWED_CHANNELS` | none | Optional list of allowed channel names or IDs (unset allows all, `[]` allows none) |
| `allowed_dm_users` | `INTERN_ALLOWED_DM_USERS` | none | Optional list of allowed DM usernames (unset allows all, `[]` allows none) |
| none | `INTERN_IRVC_TOKEN` | none | Bot bearer token, read from environment only |

## Development

```sh
make check
make build
python3 scripts/verify.py
```
