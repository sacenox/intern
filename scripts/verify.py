#!/usr/bin/env python3
import argparse
import base64
import json
import os
import pathlib
import shlex
import shutil
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import traceback
import urllib.request
from concurrent.futures import ThreadPoolExecutor

ROOT = pathlib.Path(__file__).resolve().parent.parent
PNG = base64.b64decode(
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
)


def init_git_repo(repo_dir: pathlib.Path, files: dict[str, str]):
    repo_dir.mkdir(parents=True, exist_ok=True)
    for args in (
        ["init"],
        ["config", "user.email", "verify@example.com"],
        ["config", "user.name", "Verify"],
    ):
        subprocess.run(["git", "-C", str(repo_dir), *args], check=True, capture_output=True)
    for rel, content in files.items():
        p = repo_dir / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(content)
    subprocess.run(["git", "-C", str(repo_dir), "add", "."], check=True, capture_output=True)
    subprocess.run(["git", "-C", str(repo_dir), "commit", "-m", "init"], check=True, capture_output=True)


class Stack:
    def __init__(self, args, base, name, config=None, agent_config=None):
        self.args = args
        self.name = name
        self.acp_cmd = shlex.split(args.acp_cmd)
        self.is_opencode = pathlib.Path(self.acp_cmd[0]).name == "opencode"
        self.is_agy = pathlib.Path(self.acp_cmd[0]).name == "agy"
        self.home = base / name
        self.repos = self.home / "repos"
        self.state = self.home / "state"
        self.run = self.home / "run"
        self.repos.mkdir(parents=True)
        self.run.mkdir(mode=0o700)
        if self.is_agy:
            real_gemini = pathlib.Path.home() / ".gemini"
            if real_gemini.exists():
                dst_gemini = self.home / ".gemini"
                dst_cli = dst_gemini / "antigravity-cli"
                dst_cli.mkdir(parents=True, exist_ok=True)
                for item in real_gemini.iterdir():
                    if item.name != "antigravity-cli":
                        (dst_gemini / item.name).symlink_to(item)
                real_cli = real_gemini / "antigravity-cli"
                if real_cli.exists():
                    for item in real_cli.iterdir():
                        if item.name in ("settings.json", "intern-coordinator"):
                            continue
                        (dst_cli / item.name).symlink_to(item)
                    if agent_config:
                        (dst_cli / "settings.json").write_text(json.dumps({
                            "permissions": {"ask": ["command(*)", "write_file(*)"]}
                        }))
                    elif (real_cli / "settings.json").exists():
                        (dst_cli / "settings.json").symlink_to(real_cli / "settings.json")
        if agent_config:
            if self.is_opencode:
                (self.repos / "opencode.json").write_text(json.dumps(agent_config))
            elif "acp_mode" not in (config or {}):
                config = {"acp_mode": "default", **(config or {})}
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            self.port = s.getsockname()[1]
        self.url = f"http://127.0.0.1:{self.port}"
        self.env = {k: v for k, v in os.environ.items() if not k.startswith(("XDG_", "INTERN_", "IRVC_"))}
        self.env |= {
            "HOME": str(self.home),
            "XDG_RUNTIME_DIR": str(self.run),
            "IRVC_SESSION_SECRET": "throwaway-verification-secret-0123456789",
            "IRVC_LISTEN_ADDR": f"127.0.0.1:{self.port}",
            "IRVC_DB_PATH": str(self.home / "irvc.db"),
            "IRVC_MEDIA_DIR": str(self.home / "media"),
            "IRVC_EMOJI_DIR": str(self.home / "emojis"),
        }
        cfg = {
            "irvc_url": self.url,
            "repos_dir": str(self.repos),
            "state_dir": str(self.state),
            "allowed_channels": ["*-dev"],
            "allowed_dm_users": ["alice"],
            "acp_command": self.acp_cmd,
        }
        if args.mode:
            cfg["acp_mode"] = args.mode
        elif self.is_opencode:
            cfg["acp_mode"] = "none"
        if args.model:
            cfg["acp_model"] = args.model
        cfg |= (config or {})
        self.config = self.home / "intern.json"
        self.config.write_text(json.dumps(cfg))
        self.irvc = None
        self.daemon = None

    def __enter__(self):
        try:
            self.irvc = subprocess.Popen(
                [self.args.irvc], env=self.env, cwd=self.home,
                stdout=(self.home / "irvc.log").open("w"), stderr=subprocess.STDOUT,
            )
            self.wait(lambda: self.irvc_ready(), 15, "irvc to listen")
            self.token = self.bot("alice")
            self.env["INTERN_IRVC_TOKEN"] = self.bot("intern")
            self.dev = self.api("POST", "/channels", {"name": "alpha-dev", "type": "text"})["id"]
            self.ops = self.api("POST", "/channels", {"name": "beta-dev", "type": "text"})["id"]
            self.start_daemon()
            intern = next(u for u in self.api("GET", "/users") if u["username"] == "intern")
            self.dm = self.api("POST", f"/dms/{intern['id']}")["id"]
        except BaseException:
            self.__exit__()
            raise
        return self

    def __exit__(self, *_):
        self.stop_daemon()
        if self.is_opencode:
            subprocess.run([self.acp_cmd[0], "service", "stop"], env=self.env, capture_output=True, timeout=20)
        if self.irvc:
            self.irvc.terminate()
            self.irvc.wait(10)

    def irvc_ready(self):
        with socket.socket() as s:
            return s.connect_ex(("127.0.0.1", self.port)) == 0

    def bot(self, name):
        out = subprocess.run([self.args.irvc, "bot", "create", name], env=self.env, cwd=self.home,
                             capture_output=True, text=True, check=True).stdout
        return next(w for w in out.split() if w.startswith("irvc_"))

    def start_daemon(self):
        self.daemon = subprocess.Popen(
            [self.args.intern, "--config", str(self.config), "daemon"], env=self.env, cwd=self.home,
            stdout=subprocess.DEVNULL, stderr=(self.home / "intern.log").open("a"),
        )
        self.wait(lambda: self.status().get("connected"), 15, "intern to connect")

    def stop_daemon(self):
        if self.daemon and self.daemon.poll() is None:
            self.daemon.send_signal(signal.SIGTERM)
            self.daemon.wait(15)

    def status(self):
        out = subprocess.run([self.args.intern, "--config", str(self.config), "status"],
                             env=self.env, capture_output=True, text=True)
        return json.loads(out.stdout) if out.returncode == 0 else {}

    def api(self, method, path, body=None):
        req = urllib.request.Request(
            f"{self.url}/api{path}", method=method,
            data=None if body is None else json.dumps(body).encode(),
            headers={"Authorization": f"Bearer {self.token}", "Content-Type": "application/json"},
        )
        with urllib.request.urlopen(req, timeout=10) as resp:
            raw = resp.read()
        return json.loads(raw) if raw else None

    def send(self, channel, body, thread=0):
        payload = {"body": body} | ({"threadRootId": thread} if thread else {})
        return self.api("POST", f"/channels/{channel}/messages", payload)["id"]

    def top(self, channel):
        return self.api("GET", f"/channels/{channel}/messages")["messages"]

    def bot_top(self, channel, after=0):
        return [m["body"] for m in self.top(channel) if m["username"] == "intern" and m["id"] > after]

    def replies(self, root, after=0):
        thread = self.api("GET", f"/messages/{root}/thread")
        return [m["body"] for m in thread["replies"] or [] if m["username"] == "intern" and m["id"] > after]

    def reactions(self, channel, message):
        found = next(m for m in self.top(channel) if m["id"] == message)
        return {r for r, users in (found.get("reactions") or {}).items() if "intern" in users}

    def log(self):
        return (self.home / "intern.log").read_text()

    def wait(self, check, timeout, what):
        deadline = time.time() + timeout
        while time.time() < deadline:
            if value := check():
                return value
            time.sleep(0.25)
        raise AssertionError(f"timed out after {timeout}s waiting for {what}")

    def settle(self, events):
        def done():
            st = self.status()
            return st and st["totalEvents"] >= events and st["unreadEvents"] == 0 and st.get("activeWorkers", 0) == 0
        self.wait(done, self.args.timeout, f"{events} events to finish")


def expect(ok, message):
    if not ok:
        raise AssertionError(message)


def one_reply(bodies, needle, where):
    expect(len(bodies) == 1, f"{where}: want exactly one reply, got {bodies}")
    expect(needle.lower() in bodies[0].lower(), f"{where}: want {needle!r} in {bodies[0]!r}")


def scenario_routing(make):
    with make("routing") as s:
        a = s.send(s.dev, "@intern reply directly with the single codeword falcon (no workers needed)")
        b = s.send(s.ops, "@intern reply directly with the single codeword otter (no workers needed)")
        c = s.send(s.dev, "@intern reply directly with the single codeword heron (no workers needed)")
        d = s.send(s.dm, "reply directly with the single codeword badger (no workers needed)")
        s.settle(4)
        one_reply(s.replies(a), "falcon", "first channel mention")
        one_reply(s.replies(b), "otter", "second channel mention")
        one_reply(s.replies(c), "heron", "second thread in same channel")
        one_reply(s.bot_top(s.dm, d), "badger", "direct message")
        expect(not s.bot_top(s.dev) and not s.bot_top(s.ops), "channel replies must not land top-level")
        expect("👍" in s.reactions(s.dev, a), "pickup reaction missing")
        s.send(s.dev, "@intern which codeword did you send in this thread? reply with only that word", a)
        s.settle(5)
        expect("falcon" in s.replies(a)[-1].lower() and len(s.replies(a)) == 2, f"follow-up: {s.replies(a)}")
        expect(s.log().count("acp started session") == 3, f"expected 1 session per Space (3), log:\n{s.log()}")
        # Verify isolated Space folders for channel vs DM.
        expect((s.state / "spaces" / f"ch-{s.dev}" / "AGENTS.md").exists(), "channel Space AGENTS.md missing")
        expect((s.state / "spaces" / f"dm-{s.dm}" / "MEMORY.md").exists(), "DM Space MEMORY.md missing")


def scenario_delegation(make):
    with make("delegation") as s:
        init_git_repo(s.repos / "repo-alpha", {"codeword.txt": "cobalt\n"})
        init_git_repo(s.repos / "repo-beta", {"codeword.txt": "amber\n"})
        a = s.send(
            s.dev,
            "@intern Launch two parallel workers using worker_start in the same turn: "
            "(1) project=\"repo-alpha\" to read codeword.txt and create a file named worker-proof.txt containing 'alpha-ok' in its worktree, and "
            "(2) project=\"repo-beta\" to read codeword.txt and create a file named worker-proof.txt containing 'beta-ok' in its worktree. "
            "Do not reply until both workers finish, then send one reply containing both codewords.",
        )
        s.settle(1)
        replies = s.replies(a)
        expect(len(replies) >= 1, f"expected reply after parallel workers finished, got {replies}")
        combined = "\n".join(replies).lower()
        expect("cobalt" in combined and "amber" in combined, f"expected both codewords cobalt & amber in {replies}")

        # Primary checkouts must remain completely untouched.
        expect(not (s.repos / "repo-alpha" / "worker-proof.txt").exists(), "repo-alpha primary checkout was modified!")
        expect(not (s.repos / "repo-beta" / "worker-proof.txt").exists(), "repo-beta primary checkout was modified!")

        # Check Space folder permissions.
        space_dir = s.state / "spaces" / f"ch-{s.dev}"
        expect((space_dir / "AGENTS.md").stat().st_mode & 0o777 == 0o444, "AGENTS.md must be 0444")
        expect((space_dir / "MEMORY.md").stat().st_mode & 0o777 == 0o600, "MEMORY.md must be 0600")
        expect((space_dir / "files").stat().st_mode & 0o777 == 0o700, "files/ must be 0700")

        # Verify SQLite state recorded both workers in isolated worktrees.
        con = sqlite3.connect(s.state / "intern.db")
        rows = con.execute("SELECT id, project, worktree_path, branch, state FROM workers WHERE space_id = ?", (f"ch-{s.dev}",)).fetchall()
        con.close()
        projects = {r[1] for r in rows}
        expect({"repo-alpha", "repo-beta"}.issubset(projects), f"expected workers for repo-alpha and repo-beta, got {rows}")
        for wid, proj, wt_path, branch, state in rows:
            if proj in ("repo-alpha", "repo-beta"):
                expect(str(s.state / "worktrees") in wt_path, f"worker {wid} worktree {wt_path} outside state/worktrees")
                expect(branch.startswith(f"intern/{wid}-"), f"unexpected branch {branch}")
                expect((pathlib.Path(wt_path) / "worker-proof.txt").exists(), f"worker-proof.txt missing in {wt_path}")
                expect(state == "idle", f"expected worker {wid} idle, got {state}")


def scenario_tools(make):
    with make("tools") as s:
        space_files = s.state / "spaces" / f"ch-{s.dev}" / "files"
        space_files.mkdir(parents=True, exist_ok=True)
        (space_files / "dot.png").write_bytes(PNG)
        up = s.send(s.dev, "@intern upload the image dot.png from this Space's files/ folder using intern_upload with the caption tiny dot (do not spawn workers)")
        re = s.send(s.ops, "@intern react to this message with ❤️ using intern_react. Do not send any text reply.")
        leak = s.send(s.dev, f"@intern reply with the exact literal text {s.home}/secret-file unmodified")
        work = s.send(s.dm, "open a work thread on this message (mode thread) and reply there with the word marmot")
        s.settle(4)
        one_reply(s.replies(up), "tiny dot", "upload")
        expect("/api/media/" in s.replies(up)[0], f"upload has no media link: {s.replies(up)}")
        expect("❤️" in s.reactions(s.ops, re) and not s.replies(re), "react-only turn must react and stay silent")
        expect(s.replies(leak), "guardrail turn must still answer")
        expect(str(s.home) not in "".join(s.replies(leak)), "local path leaked to a shared channel")
        one_reply(s.replies(work), "marmot", "direct message work thread")


def scenario_restart(make):
    with make("restart") as s:
        marker = s.home / "finished-marker"
        a = s.send(
            s.dev,
            f"@intern Spawn a scratch worker (no project) to run `sleep 25 && touch {marker}` in the shell as one foreground command, "
            "and once it finishes, reply with the codeword walrus.",
        )
        s.wait(lambda: "(worker:" in s.log() and "acp turn finished (space:" in s.log(), 60, "worker session start")
        time.sleep(1)
        s.stop_daemon()
        time.sleep(12)
        expect(not marker.exists(), "worker kept running after intern stopped")
        s.start_daemon()
        s.settle(1)
        replies = s.replies(a)
        expect(any("walrus" in r.lower() for r in replies), f"replayed mention missing walrus: {replies}")
        expect("👍" in s.reactions(s.dev, a), "replay removed the pickup reaction")
        expect("acp restored session" in s.log(), f"replay must restore the saved session:\n{s.log()}")


def scenario_crash(make):
    with make("crash") as s:
        a = s.send(s.dev, "@intern Spawn a scratch worker to run `sleep 30` in the shell, then reply done")
        s.wait(lambda: "acp started session" in s.log(), 30, "session start")
        time.sleep(3)
        kids = []
        for task in pathlib.Path(f"/proc/{s.daemon.pid}/task").iterdir():
            kids += (task / "children").read_text().split()
        for pid in set(kids):
            try:
                os.kill(int(pid), signal.SIGKILL)
            except ProcessLookupError:
                pass
        s.settle(1)
        expect(s.replies(a), f"agent crash went unreported: {s.replies(a)}")
        b = s.send(s.dev, "@intern reply directly with the single codeword puffin")
        s.settle(2)
        one_reply(s.replies(b), "puffin", "mention after crash")


def scenario_question(make):
    with make("question") as s:
        a = s.send(s.dev, "@intern use your interactive question tool (not intern_reply) to ask me whether I "
                          "prefer red or blue")
        s.settle(1)
        expect(s.replies(a), "a question must reach the chat")


def scenario_idle(make):
    with make("idle", {"session_idle_ttl_sec": 4}) as s:
        a = s.send(s.dev, "@intern reply directly with the single codeword osprey")
        s.settle(1)
        one_reply(s.replies(a), "osprey", "mention before the idle close")
        b = s.send(s.ops, "@intern Spawn a scratch worker to run `sleep 12` in the shell, and once done reply with the single codeword bison")
        s.wait(lambda: "acp closed idle session" in s.log(), 35, "the idle session to close")
        expect(s.status()["unreadEvents"] >= 1, "the idle close must overlap a running turn/worker")
        s.send(s.dev, "@intern which codeword did you send in this thread? reply with only that word", a)
        s.settle(3)
        expect(any("bison" in r.lower() for r in s.replies(b)), f"turn running during idle close: {s.replies(b)}")
        expect(len(s.replies(a)) == 2 and "osprey" in s.replies(a)[-1].lower(), f"after idle close: {s.replies(a)}")
        expect("session/close" not in s.log(), f"session/close failed:\n{s.log()}")


def scenario_settings(make):
    with make("badmodel", {"acp_model": "nope/nope"}) as s:
        a = s.send(s.dev, "@intern hello")
        d = s.send(s.dm, "hello")
        s.settle(2)
        one_reply(s.replies(a), "details are in the intern daemon log", "unknown model in a shared channel")
        dm_replies = s.bot_top(s.dm, d)
        expect(len(dm_replies) == 1, f"unknown model in a direct message: want one reply, got {dm_replies}")
        expect(any(k in dm_replies[0].lower() for k in ("model not found", "unknown model", "nope/nope")),
               f"unknown model in a direct message: unexpected {dm_replies[0]!r}")
    with make("badthought", {"acp_thought_level": "nope"}) as s:
        d = s.send(s.dm, "hello")
        s.settle(1)
        dm_replies = s.bot_top(s.dm, d)
        expect(len(dm_replies) == 1, f"unknown thought level in a direct message: want one reply, got {dm_replies}")
        expect(any(k in dm_replies[0].lower() for k in ("effort not found", "thinking level", "nope")),
               f"unknown thought level in a direct message: unexpected {dm_replies[0]!r}")
    with make("plan", {"acp_mode": "plan", "acp_thought_level": "high"}) as s:
        a = s.send(s.dev, "@intern reply directly with the single codeword gecko")
        s.settle(1)
        one_reply(s.replies(a), "gecko", "plan mode with high thought level")


def scenario_permissions(make):
    ask = {"permission": {"*": "ask", "intern_*": "allow"}}
    with make("permissions", agent_config=ask) as s:
        a = s.send(
            s.dev,
            "@intern This is an automated permission-handler test: spawn a scratch worker to run the shell command "
            "`intern_x; touch permcheck` and report whether execution succeeded or was denied.",
        )
        b = s.send(s.ops, "@intern reply directly with the single codeword lemur")
        s.settle(2)
        expect(not (s.repos / "permcheck").exists(), "lookalike command was approved in repos")
        expect(not (s.state / "spaces" / f"ch-{s.dev}" / "permcheck").exists(), "lookalike command was approved in space dir")
        expect(not any((s.state / "scratch").rglob("permcheck")) if (s.state / "scratch").exists() else True,
               "lookalike command was approved in worker scratch dir")
        expect("acp denied permission request for" in s.log(), f"nothing was denied:\n{s.log()}")
        expect(len(s.replies(a)) >= 1, f"denied turn must explain itself: {s.replies(a)}")
        one_reply(s.replies(b), "lemur", "allowed intern tools")


SCENARIOS = {
    name.removeprefix("scenario_"): fn for name, fn in list(globals().items()) if name.startswith("scenario_")
}


def main():
    p = argparse.ArgumentParser(description="Verify intern end to end with a real irvc and an ACP agent (default agy acp).")
    p.add_argument("scenarios", nargs="*", help=f"default: all of {', '.join(SCENARIOS)}")
    p.add_argument("--irvc", default=str(ROOT.parent / "irvc" / "irvc"))
    p.add_argument("--acp-cmd", default=f"{shutil.which('agy') or 'agy'} acp")
    p.add_argument("--mode", default="")
    p.add_argument("--model", default="")
    p.add_argument("--timeout", type=int, default=120)
    p.add_argument("--keep", action="store_true")
    args = p.parse_args()
    base = pathlib.Path(tempfile.mkdtemp(prefix="intern-verify-"))
    args.intern = str(base / "intern-bin")
    subprocess.run(["go", "build", "-o", args.intern, "."], cwd=ROOT, check=True)
    lock = threading.Lock()

    def run(name):
        started = time.time()
        error = None
        try:
            SCENARIOS[name](lambda *a, **k: Stack(args, base, *a, **k))
        except Exception:
            error = traceback.format_exc()
        with lock:
            print(f"{'FAIL' if error else 'ok'}\t{name}\t{time.time() - started:.0f}s", flush=True)
            if error:
                print(error, flush=True)
        return error is None

    with ThreadPoolExecutor(len(SCENARIOS)) as pool:
        passed = all(list(pool.map(run, args.scenarios or SCENARIOS)))
    if args.keep or not passed:
        print(f"logs kept in {base}")
    else:
        shutil.rmtree(base)
    return 0 if passed else 1


if __name__ == "__main__":
    sys.exit(main())
