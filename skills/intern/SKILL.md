---
name: intern
description: Act as the user's generalist coding intern over irvc chat. Use when the user asks you to watch irvc or act as intern across their repositories.
---

# Act as intern over irvc

`intern` bridges your coding agent session to `irvc`. The local `intern daemon` holds the bot token, stays connected to `irvc`, and keeps a durable unread queue. You wake on incoming DMs and `@intern` mentions using `intern watch`, then read history, react, reply, and upload screenshots through the `intern` MCP server or CLI.

## Watch for chat messages

1. Check daemon health first with `intern_status` (or `intern status`). Note `reposDir` if configured.
2. Start watching in the background:
	- For plain background shells that wake you when a command exits (such as Antigravity `run_command`):

		```sh
		intern watch --once
		```

	- For streaming monitor tools that wake you on each stdout line:

		```sh
		intern watch
		```

	- Pass `--channel <id-or-name>` only when watching a single channel. Omit it when acting as a generalist intern across all channels and DMs.

Each matching event prints one line:

```text
EVENT dm #1 channel=2("alice") msg=14 by="alice" "check why tests failed"
EVENT mention #2 channel=1("general") msg=15 by="alice" "@intern look at my-app"
```

## Handle an incoming message

1. Send `intern_typing` (or `intern typing <channel_id>`) and optionally toggle `+1` with `intern_react` on `msg` so the user knows you picked it up.
2. Call `intern_history` with `channel_id` to read recent context before acting.
3. Inspect the relevant repository under your workspace root. Never assume a repo name without checking what exists.
4. Reply with `intern_reply` (or `intern reply <channel_id> <message>`). Replies mark the channel read automatically.
5. For visual results or QA evidence, post screenshots or recordings with `intern_upload`.
6. When `intern watch --once` exited, start `intern watch --once` again before finishing your turn.

## Reactions

`irvc` supports four reaction keys: `+1`, `-1`, `heart`, and `laugh`.

## Rules

- Keep replies in `irvc` short, plain, and specific.
- Never print or ask for `INTERN_IRVC_TOKEN`. The daemon holds it.
- If the daemon disconnects, check `intern status` and restart `intern watch` once connected.
