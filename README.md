# intern

`irvc` bridge and **Space Coordinator + Delegated Worker** ACP runtime for coding agents.

`intern daemon` connects to `irvc` over WebSocket, isolates each allowed channel and DM into its own **Space** (`AGENTS.md`, `MEMORY.md`, `files/`), drives a dedicated ACP subprocess per Space Coordinator and per active Worker (default `agy acp`; other ACP agents such as `opencode acp` are supported via `acp_command`), and persists all state in a local SQLite database (`intern.db`).

## Architecture

- **One Space per allowed channel or DM (`<state_dir>/spaces/<space_id>/`):**
  - `AGENTS.md` (`0444`, read-only): auto-generated standing rules, channel/DM privacy scope, discovered git repositories in `repos_dir`, and concise dispatcher rules. Re-generated automatically when config or repos change (bumping `inputs_rev` and notifying an active Space session).
  - `MEMORY.md` (`0600`): coordinator-owned mutable working memory that survives session resets and idle evictions (soft size warning at 24 KB, hard cap at 256 KB).
  - `files/` (`0700`): coordinator-owned deliverables and reports with symlink-safe relative path access.
  - Separate Spaces per channel and DM naturally isolate `scope=shared` channel memory/artifacts from `scope=private` DMs.
- **Durable SQLite state (`<state_dir>/intern.db`) + Pure Decision Engine:**
  - Pure-Go SQLite (`modernc.org/sqlite`, zero CGO) stores `spaces`, `workers`, `worker_messages`, `inbox` (`waiting -> handed -> heard | withdrawn`), `waits`, and `irvc_seen` (dedup across restarts).
  - **Batched parallel fan-out:** `worker_start`, `worker_send`, and `worker_answer` atomically enroll the worker into the Space's single merged `automatic_wait`. When 1 of N parallel workers finishes cleanly, the wait shrinks silently and wakes the Space Coordinator **once** when all N finish.
  - **Urgent early wakeups:** If any enrolled worker fails or asks a question via `worker_ask`, the Space Coordinator wakes immediately while keeping remaining siblings enrolled and tracking reported question IDs to avoid duplicate wakes.
  - **Quiet autonomous turns:** Autonomous wake turns that only dispatch more workers or answer a worker (`worker_start` / `worker_send` / `worker_answer`) stay silent in `irvc`.
- **Coordinator vs Worker Isolation:**
  - **Per-agent ACP subprocesses:** Every Space Coordinator and every active Worker gets its own lazy-started ACP subprocess, idle-evicted via `session/close` + process shutdown and cancelled cleanly via `session/cancel` on stop or daemon shutdown.
  - **Space Coordinator (`cwd = <space_dir>`):** Runs with role-scoped `intern mcp --role=coordinator --space=<id>`. On `agy acp`, default `acp_mode: "auto"` automatically runs the coordinator in `"default"` permission mode so shell commands and edits outside `<space_dir>` are structurally denied while `intern_*`, `worker_*`, `space_*`, and `<space_dir>` memory/file operations are approved.
  - **Delegated Workers:**
    - **Repo worker (`project` specified):** Runs in an isolated git worktree under `<state_dir>/worktrees/<worker_id>` on branch `intern/<worker_id>-<slug>` without touching primary checkouts in `repos_dir`.
    - **Scratch worker (`project` omitted):** Runs in an isolated empty directory under `<state_dir>/scratch/<worker_id>`.
    - Runs with role-scoped `intern mcp --role=worker --space=<id> --worker=<id>` exposing **only** read-only `space_context`, `space_file_read`, `skill_list`, `skill_load`, and `worker_ask` (no `intern_*` write tools, no nested `worker_start`).
    - Enforces `max_concurrent_workers` per Space (default `6`).

## MCP tools

### Coordinator (`intern mcp --role=coordinator`)

| Tool | Arguments | Behavior |
| --- | --- | --- |
| `intern_reply` | `body`, `turn?`, `mode?`, `thread_root_id?`, `reply_to?`, `channel_id?` | Post Markdown to this Space's `irvc` channel/DM and mark it read |
| `intern_upload` | `path`, `turn?`, `caption?`, `mode?`, `thread_root_id?`, `reply_to?`, `channel_id?` | Upload a relative symlink-free file from Space `files/` with optional caption |
| `intern_react` | `reaction`, `turn?`, `message_id?` | Toggle a Unicode emoji, `:custom:` name, or alias (`+1`, `-1`, `heart`, `laugh`) |
| `intern_catchup` | `turn?`, `since?`, `limit?`, `peek?` | Read unread messages and active thread replies since the stored cursor |
| `intern_history` | `turn?`, `limit?`, `before?`, `since?` | Read recent channel or DM messages |
| `intern_thread` | `turn?`, `message_id?` | Read a thread root message and all replies |
| `intern_channels` | none | List allowed channels and DMs with unread counts |
| `intern_status` | none | Return daemon status, Spaces, active workers, pending inbox, and session counts |
| `space_context` | `memory_offset?`, `memory_limit?` | Read Space metadata, discovered repos, paginated `MEMORY.md`, and `files/` listing |
| `space_memory_write` | `content`, `mode?` | Replace or append to `MEMORY.md` (24 KB soft warning, 256 KB hard cap) |
| `space_file_read` | `path`, `offset?`, `limit?` | Read UTF-8 text files inside `<space_dir>/files/` (symlink-safe) |
| `space_file_write` | `path`, `content` | Write UTF-8 text/Markdown artifacts inside `<space_dir>/files/` |
| `worker_start` | `title`, `prompt`, `project?`, `files?`, `turn?` | Spawn an isolated repo-worktree or scratch worker and enroll it in `automatic_wait` |
| `worker_send` | `worker`, `message`, `files?`, `turn?` | Send follow-up instructions to a reusable worker and re-enroll it in `automatic_wait` |
| `worker_read` | `worker`, `limit?`, `offset?` | Read byte-budgeted worker transcript (default 3 msgs, 4 KB/msg, 20 KB total) |
| `worker_list` | `include_archived?` | List workers in this Space |
| `worker_search` | `query?`, `file?` | Search open and archived workers by text or changed worktree files |
| `worker_answer` | `worker`, `question_id`, `answer`, `turn?` | Answer a worker's `worker_ask` question and re-enroll it |
| `worker_stop` | `worker`, `turn?` | Cancel an active worker's current turn |
| `worker_archive` | `worker` | Archive an idle/stopped/failed worker and safely clean up its worktree/scratch dir |
| `skill_list` | none | List configured skills (`name`, `description`, relative helper `files`; no host paths) |
| `skill_load` | `name`, `file?` | Read a skill's `SKILL.md` or a symlink-safe relative UTF-8 helper file (<= 256 KB) |

### Worker (`intern mcp --role=worker`)

| Tool | Arguments | Behavior |
| --- | --- | --- |
| `space_context` | `memory_offset?`, `memory_limit?` | Read-only Space brief, paginated `MEMORY.md`, and `files/` listing |
| `space_file_read` | `path`, `offset?`, `limit?` | Read-only UTF-8 files inside `<space_dir>/files/` |
| `worker_ask` | `question`, `choices?` | Record a question and wake the Space Coordinator urgently |
| `skill_list` | none | List configured skills (`name`, `description`, relative helper `files`; no host paths) |
| `skill_load` | `name`, `file?` | Read a skill's `SKILL.md` or a symlink-safe relative UTF-8 helper file (<= 256 KB) |

## Deterministic behavior

- **Pickup and typing:** `intern daemon` immediately toggles `👍` on each triggering IRVC message and sends typing indicators every 4 seconds during user-triggered turns.
- **AGY-first wiring:** When driving `agy acp`, `intern` automatically passes `--include-default-customizations=false` (unless explicitly overridden in `acp_command`) and attaches `_meta.antigravity` (`eagerMcpServers: ["intern"]` and `systemPrompt.append`) on `session/new` and `session/resume`; for non-AGY ACP agents, fresh sessions receive an `INSTRUCTIONS` block.
- **Zero-symlink Skills Manager:** Configure `skill_dirs` (or `INTERN_SKILL_DIRS`) to point at skill directories (`<dir>/SKILL.md` or `<dir>/<name>/SKILL.md`). Skills are re-scanned fresh on demand without symlinks or restarts, deduplicated by `name` (first directory wins), exposed progressively via compact `Available skills` blocks in coordinator `AGENTS.md` and fresh worker prompts, and loaded on demand via read-only `skill_list` / `skill_load` MCP tools without ever exposing host filesystem paths.
- **Threading and quoting:** Channel replies always thread under the requesting message (or stay inside an existing thread). Top-level DMs reply inline by default (`mode: "thread"` opens a work thread). Autonomous worker wakeups inherit the originating worker's IRVC thread automatically and also accept explicit `thread_root_id` / `reply_to`.
- **Privacy and secret guardrails:** Outbound replies and upload captions block `INTERN_IRVC_TOKEN`, active per-agent MCP tokens, and common secret token patterns everywhere. In `scope=shared` channels, local machine paths (`repos_dir`, `state_dir`, `socket_path`, home directories, `/home/<user>`, `/users/<user>`) and local hostnames are rejected so the coordinator rewrites cleanly.
- **Allowlists:** Both `allowed_channels` and `allowed_dm_users` are fail-closed (empty by default).

## Install & Usage

Requires Go 1.27 or newer (zero CGO).

```sh
make build
export INTERN_IRVC_TOKEN="irvc_..."
./intern daemon
```

### CLI

- Global flags (before `<command>`): `--config`, `--irvc-url`, `--repos-dir`, `--socket`, `--state-dir`
- `intern daemon [--acp-cmd CMD] [--model MODEL] [--thought-level LEVEL] [--mode MODE] [--ui-addr ADDR]`
- `intern mcp [--role coordinator|worker] [--space ID] [--worker ID]`
- `intern status`

### Local Web UI

`intern daemon` includes an optional single-binary local web UI (embedded via `//go:embed`, zero external network requests) for inspecting Spaces, live workers, diffs, `MEMORY.md`, `files/`, activity/guardrail blocks, and active ACP subprocesses, as well as stopping, archiving, answering, or following up with workers.

Enable it by setting `ui_addr` in `config.json`, `INTERN_UI_ADDR` in the environment, or `--ui-addr` on `intern daemon` (for example `127.0.0.1:7842`). It is opt-in (disabled by default) and strictly restricted to loopback bind addresses (`127.0.0.1`, `::1`, or `localhost`), with loopback `Host` header validation (DNS-rebinding protection) and same-origin CSRF checks on all mutations. When enabled, `intern status` includes `uiUrl`.

## Configuration

| Key | Env var | Default / Meaning |
| --- | --- | --- |
| `irvc_url` | `INTERN_IRVC_URL` | Base URL of the `irvc` server (required for `daemon`) |
| `repos_dir` | `INTERN_REPOS_DIR` | Directory containing git repositories for repo workers |
| `socket_path` | `INTERN_SOCKET` | Daemon Unix socket (`$XDG_RUNTIME_DIR/intern.sock` or `<state_dir>/intern.sock`) |
| `state_dir` | `INTERN_STATE_DIR` | State directory for `intern.db`, `spaces/`, `worktrees/`, `scratch/` |
| `allowed_channels` | `INTERN_ALLOWED_CHANNELS` | Fail-closed allowlist of channel names, IDs, or `*` globs |
| `allowed_dm_users` | `INTERN_ALLOWED_DM_USERS` | Fail-closed allowlist of DM usernames or `*` globs |
| `channel_scopes` | none | Map of channel ID/name to `private` or `shared` |
| `skill_dirs` | `INTERN_SKILL_DIRS` | Optional list (comma-separated in env, supports `~/`) of skill directories (`<dir>/SKILL.md` or `<dir>/<name>/SKILL.md`) |
| `acp_command` | `INTERN_ACP_COMMAND` | Default `["agy", "acp"]` |
| `acp_model` | `INTERN_ACP_MODEL` | Optional model ID |
| `acp_thought_level` | `INTERN_ACP_THOUGHT_LEVEL` | Optional reasoning effort (`low`, `medium`, `high`, `xhigh`) |
| `acp_mode` | `INTERN_ACP_MODE` | Default `"auto"` (workers use `"auto"`; AGY coordinators downgrade `"auto"` -> `"default"` for structural shell/repo isolation) |
| `session_idle_ttl_sec` | `INTERN_SESSION_IDLE_TTL_SEC` | Idle ACP eviction timeout in seconds (default `3600`) |
| `max_concurrent_workers` | `INTERN_MAX_CONCURRENT_WORKERS` | Max active workers per Space (default `6`) |
| `context_initial_limit` | `INTERN_CONTEXT_INITIAL_LIMIT` | Initial catch-up message limit (default `50`) |
| `context_max_messages` | `INTERN_CONTEXT_MAX_MESSAGES` | Max unread messages paginated per catch-up (default `200`) |
| `ui_addr` | `INTERN_UI_ADDR` | Optional loopback bind address for the local web UI (e.g. `127.0.0.1:7842`; default `""` / disabled; rejects non-loopback addresses) |

## Development

```sh
make check  # gofmt check, go vet, go test -race
make build  # build ./intern
make verify # end-to-end verification against local irvc + agy acp
```
