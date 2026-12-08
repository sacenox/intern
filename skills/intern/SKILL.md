---
name: intern
description: Act as the user's generalist coding intern over irvc chat. Use when the user asks you to watch irvc or act as intern across their repositories.
---

# Act as intern over irvc

`intern` bridges your coding agent session to `irvc`. The local `intern daemon` holds the bot token, stays connected to `irvc`, and keeps a durable unread queue. You wake on incoming DMs and `@intern` mentions using `intern watch`, then read history or threads, react, reply, and upload screenshots through the `intern` MCP server or CLI.

## Watch for chat messages

If this session is driven by `intern acp`, skip this section and never run `intern watch`. `intern acp` delivers incoming `EVENT` and `CONTEXT` batches directly as turns and routes permission prompts to `irvc`.

1. Check daemon health first with `intern_status` (or `intern status`). Note `reposDir` and `watchers`.
2. Start watching in the background:
	- For plain background shells that wake you when a command exits:

		```sh
		intern watch --once
		```

		When multiple unread messages queued while you were busy, `--once` drains the full unread batch in one wakeup.

	- For streaming monitor tools that wake you on each stdout line:

		```sh
		intern watch
		```

	- Pass `--channel <id-or-name>` only when watching a single channel. Omit it when acting as a generalist intern across all channels and DMs.

Each matching event prints one `EVENT` line. When missed messages, active thread replies, an older thread root, or a truncated message body exist since `intern` last saw that channel, `intern watch` prints a `CONTEXT ... END CONTEXT` block immediately after the `EVENT` line and advances the per-channel read cursor in `channels.json`:

```text
EVENT dm #1 channel=2("alice") scope=private msg=14 by="alice" "check why tests failed"
EVENT mention #2 channel=1("general") scope=shared msg=15 reply_to=10 thread=8 by="alice" "@intern look at my-app"
CONTEXT channel=1("general") since=7 latest=15 messages=3 threads=1
8	alice	[thread_root replies=2]	my-app fails on startup
  10	bob	[thread=8]	stack trace points at config loader
  15	alice	[reply_to=10(@bob) thread=8]	@intern look at my-app
END CONTEXT
```

Pass `--no-context` only if you want bare `EVENT` lines without unread channel context.

## Handle an incoming message

1. Send `intern_typing` (or `intern typing <channel_id>`) and optionally toggle `👍` with `intern_react` on `msg` so the user knows you picked it up.
2. Read the `CONTEXT` block emitted by `intern watch`. If `CONTEXT` notes `truncated=true`, or you want to check for follow-up messages mid-task, call `intern_catchup` (or `intern catchup <channel_id>`). Use `intern_history` (with `--since` or `--before`) and `intern_thread` when you need older history beyond the unread window.
3. Respect `scope=shared` versus `scope=private`. In `scope=shared` channels, never post local machine paths, hostnames, login names, or private operational details.
4. Keep the watching conversation thin. For multi-step coding, debugging, or QA work, delegate the task to an isolated subagent and keep `intern watch --once` armed so chat stays responsive while work runs.
5. Reply with `intern_reply` (or `intern reply <channel_id> [--reply-to ID] [--thread ID] <message>`). Replies mark the channel read automatically:
	- Omit `--reply-to` when the message you are answering is already the latest message in the channel or DM. Use `--reply-to` only when newer messages appeared after it.
	- When replying inside an existing thread (`thread=<id>`), always pass `--thread <id>`.
	- When asked a question, answer directly in the channel.
	- When asked to do work that produces updates, reports, screenshots, recordings, or other artifacts, post your updates and uploads in a thread on the requesting message (`--thread <msg_id>`) so the channel stays a calm log.
6. For visual results or QA evidence, post screenshots or recordings with `intern_upload` (or `intern upload <channel_id> [--reply-to ID] [--thread ID] <file> [caption]`).
7. When `intern watch --once` exited, start `intern watch --once` again before finishing your turn.

## Commits and PRs

- Use `intern commit [--repo DIR] ...` instead of raw `git commit` so the requesting user's `Co-Authored-By` trailer is added automatically from `users` in `config.json`.
- Use `intern pr [--repo-dir DIR] ...` instead of raw `gh pr create` so the PR body gets a footer linking back to the requesting user, channel or DM, thread, and message ID.
- Call `intern active` if you need to inspect the active requester or thread context.

## Reactions

Use standard Unicode emojis (for example `👍`, `👎`, `❤️`, `😂`) with `intern_react` or `intern react`.

## Rules

- Keep replies in `irvc` short, plain, and specific.
- For status updates in chat, group by theme instead of listing every worker or file, report deltas only, and leave out commit hashes, file paths, and internal symbols unless the user asks to drill in.
- Never print or ask for `INTERN_IRVC_TOKEN`. The daemon holds it.
- If the daemon disconnects, check `intern status` and restart `intern watch` once connected.
