# Ideas

Unbuilt ideas for `intern`, collected as we use it.

- **Scheduled automations.** Cron rules in `config.json` that append a `schedule` event into `events.jsonl` on a cadence, waking the agent through `intern watch` to run a recurring task (such as backups or checks) and report the result in a configured chat channel.
- **PR and CI watches.** When `intern` opens a PR, automatically subscribe to review comments, requested changes, failing CI checks, and merges (via `gh event listen` or webhooks) and feed them into `events.jsonl` so the agent reacts without polling or manual nudges.
- **Tool-routing and permission boundaries.** Keep external credentials in `intern daemon` (or a local egress proxy) and reject disallowed actions (such as self-approving a PR), returning a clear error telling the agent which `intern` tool to call instead.
- **Workspace routing.** Map known repositories to configured local paths or isolated worktrees so a generalist intern works in the right checkout without colliding across concurrent tasks.
- **Automatic visual QA.** Detect UI changes before opening a PR and enforce capturing desktop and mobile screenshots to attach to both the PR description and the chat thread.
- **Expanded intern behavioral skill.** Grow `skills/intern/SKILL.md` beyond CLI mechanics into a full operating playbook covering thread etiquette, tracking and following up on thread replies, monitoring GitHub PRs and issues, delegating heavy tasks to subagents while keeping chat responsive, verifying changes before reporting done, and recommending complementary skills (for example from `skills.sh`) so fresh agent harnesses work as effectively out of the box.
- **Observability v2.** Build on v1 (`traces.jsonl`, `intern hook post-tool`, and `intern ui`) with diff previews for edited files, subagent tree nesting, and saved filter views across historical runs.
