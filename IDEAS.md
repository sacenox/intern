# Ideas

Unbuilt ideas for `intern`, collected as we use it.

- **Scheduled automations.** Cron rules in `config.json` that append a `schedule` event into `events.jsonl` on a cadence, waking the agent through `intern watch` to run a recurring task (such as backups or checks) and report the result in a configured chat channel.
- **Deterministic commit co-authoring and PR footers.** Route PR creation and commits through `intern` tools or hooks so every commit includes a `Co-Authored-By` trailer for the user who requested the work and every PR body includes a standard footer linking back to the triggering chat message.
- **PR and CI watches.** When `intern` opens a PR, automatically subscribe to review comments, requested changes, failing CI checks, and merges (via `gh event listen` or webhooks) and feed them into `events.jsonl` so the agent reacts without polling or manual nudges.
- **Tool-routing and permission boundaries.** Keep external credentials in `intern daemon` (or a local egress proxy) and reject disallowed actions (such as self-approving a PR or bypassing the guarded PR tool with raw `gh pr create`), returning a clear error telling the agent which `intern` tool to call instead.
- **Workspace routing.** Map known repositories to configured local paths or isolated worktrees so a generalist intern works in the right checkout without colliding across concurrent tasks.
- **Automatic visual QA.** Detect UI changes before opening a PR and enforce capturing desktop and mobile screenshots to attach to both the PR description and the chat thread.
- **Channel-member approvals.** Add an option (or per-channel policy) allowing any member of an allowed channel to approve or deny a command posted in that channel, rather than restricting approvals only to `approval_users`.
