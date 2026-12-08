import http.client
import json
import os
import socket
import struct
import subprocess
import tempfile
import threading
import time
import urllib.request
import zlib


def pick_port():
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def make_png(path):
    def chunk(tag, data):
        crc = zlib.crc32(tag + data) & 0xFFFFFFFF
        return struct.pack(">I", len(data)) + tag + data + struct.pack(">I", crc)

    raw = b"\x00\xff\x00\x00\xff"
    ihdr = struct.pack(">IIBBBBB", 1, 1, 8, 6, 0, 0, 0)
    png = (
        b"\x89PNG\r\n\x1a\n"
        + chunk(b"IHDR", ihdr)
        + chunk(b"IDAT", zlib.compress(raw))
        + chunk(b"IEND", b"")
    )
    with open(path, "wb") as f:
        f.write(png)


def json_req(method, url, body=None, headers=None):
    data = None if body is None else json.dumps(body).encode()
    hdrs = dict(headers or {})
    if data is not None:
        hdrs["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, method=method, headers=hdrs)
    with urllib.request.urlopen(req, timeout=5) as resp:
        raw = resp.read()
        return resp.status, resp.headers, (json.loads(raw) if raw else None)


def unix_json_get(sock_path, path):
    class UnixHTTPConnection(http.client.HTTPConnection):
        def connect(self):
            self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            self.sock.settimeout(5.0)
            self.sock.connect(sock_path)

    conn = UnixHTTPConnection("intern")
    try:
        conn.request("GET", path)
        resp = conn.getresponse()
        raw = resp.read()
        assert resp.status == 200, (resp.status, raw)
        return json.loads(raw.decode())
    finally:
        conn.close()


def wait_for(fn, timeout=5.0, desc="condition"):
    deadline = time.monotonic() + timeout
    last_err = None
    while time.monotonic() < deadline:
        try:
            val = fn()
            if val:
                return val
        except Exception as exc:
            last_err = exc
        time.sleep(0.05)
    raise RuntimeError(f"timed out waiting for {desc}: {last_err}")


def main():
    repo_root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    intern_bin = os.path.join(repo_root, "intern")
    irvc_bin = os.environ.get("IRVC_BIN", os.path.abspath(os.path.join(repo_root, "..", "irvc", "irvc")))
    if not os.path.exists(intern_bin):
        raise SystemExit(f"missing intern binary at {intern_bin}; run make build")
    if not os.path.exists(irvc_bin):
        raise SystemExit(f"missing irvc binary at {irvc_bin}; build irvc first or set IRVC_BIN")

    t0 = time.monotonic()
    with tempfile.TemporaryDirectory(prefix="intern-verify-") as td:
        irvc_db = os.path.join(td, "irvc.db")
        irvc_media = os.path.join(td, "media")
        port = pick_port()
        irvc_url = f"http://127.0.0.1:{port}"

        print("1. creating irvc invites and bot account")
        inv_out = subprocess.check_output([irvc_bin, "--db", irvc_db, "invite"], text=True)
        invite_token = [l.split(":", 1)[1].strip() for l in inv_out.splitlines() if l.startswith("invite token:")][0]
        inv2_out = subprocess.check_output([irvc_bin, "--db", irvc_db, "invite"], text=True)
        invite2_token = [l.split(":", 1)[1].strip() for l in inv2_out.splitlines() if l.startswith("invite token:")][0]
        bot_out = subprocess.check_output([irvc_bin, "--db", irvc_db, "bot", "create", "intern"], text=True)
        bot_token = [l.split(":", 1)[1].strip() for l in bot_out.splitlines() if l.startswith("token:")][0]

        irvc_env = dict(os.environ, IRVC_SESSION_SECRET="verify-secret")
        irvc_proc = subprocess.Popen(
            [irvc_bin, "--db", irvc_db, "--media-dir", irvc_media, "--listen", f"127.0.0.1:{port}"],
            env=irvc_env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )

        intern_proc = None
        stream_proc = None
        try:
            def claim():
                status, hdrs, data = json_req(
                    "POST",
                    f"{irvc_url}/api/claim",
                    {"token": invite_token, "username": "alice", "password": "password123"},
                )
                cookie = hdrs.get("Set-Cookie", "").split(";", 1)[0]
                return (data, {"Cookie": cookie}) if status == 200 and cookie else None

            human, human_hdrs = wait_for(claim, desc="irvc claim")
            _, bob_hdrs_raw, bob_user = json_req(
                "POST",
                f"{irvc_url}/api/claim",
                {"token": invite2_token, "username": "bob", "password": "password123"},
            )
            bob_hdrs = {"Cookie": bob_hdrs_raw.get("Set-Cookie", "").split(";", 1)[0]}
            print(f"2. human users claimed: alice(id={human['id']}), bob(id={bob_user['id']})")

            _, _, users = json_req("GET", f"{irvc_url}/api/users", headers=human_hdrs)
            bot_id = [u["id"] for u in users if u["username"] == "intern"][0]
            _, _, dm_ch = json_req("POST", f"{irvc_url}/api/dms/{bot_id}", headers=human_hdrs)
            dm_id = dm_ch["id"]

            _, _, pre_msg1 = json_req(
                "POST",
                f"{irvc_url}/api/channels/{dm_id}/messages",
                {"body": "queued before daemon start 1"},
                headers=human_hdrs,
            )
            _, _, pre_msg2 = json_req(
                "POST",
                f"{irvc_url}/api/channels/{dm_id}/messages",
                {"body": "queued before daemon start 2"},
                headers=human_hdrs,
            )

            xdg_cfg = os.path.join(td, "cfg")
            xdg_state = os.path.join(td, "state")
            xdg_run = os.path.join(td, "run")
            os.makedirs(os.path.join(xdg_cfg, "intern"), exist_ok=True)
            with open(os.path.join(xdg_cfg, "intern", "config.json"), "w") as f:
                json.dump(
                    {
                        "irvc_url": irvc_url,
                        "repos_dir": td,
                        "allowed_channels": ["general"],
                        "allowed_dm_users": ["alice"],
                        "approval_allow_channel_members": True,
                        "enforce_git_tools": True,
                        "users": {
                            "alice": {"name": "Alice Example", "email": "alice@example.com"},
                        },
                    },
                    f,
                )

            daemon_env = {
                "PATH": os.environ.get("PATH", ""),
                "HOME": td,
                "XDG_CONFIG_HOME": xdg_cfg,
                "XDG_STATE_HOME": xdg_state,
                "XDG_RUNTIME_DIR": xdg_run,
                "INTERN_IRVC_TOKEN": bot_token,
            }
            cli_env = {
                "PATH": os.environ.get("PATH", ""),
                "HOME": td,
                "XDG_CONFIG_HOME": xdg_cfg,
                "XDG_STATE_HOME": xdg_state,
                "XDG_RUNTIME_DIR": xdg_run,
            }

            d_start = time.monotonic()
            intern_proc = subprocess.Popen(
                [intern_bin, "daemon"],
                env=daemon_env,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
            )

            def connected_status():
                out = subprocess.check_output([intern_bin, "status"], env=cli_env, text=True)
                st = json.loads(out)
                return st if st.get("connected") and st.get("unreadEvents", 0) >= 2 else None

            st = wait_for(connected_status, desc="intern daemon connected with catch-up events")
            boot_ms = (time.monotonic() - d_start) * 1000
            print(f"3. intern daemon connected in {boot_ms:.0f} ms (bot=@{st['botUser']}, unread={st['unreadEvents']})")

            once_lines = subprocess.check_output([intern_bin, "watch", "--once"], env=cli_env, text=True).strip().splitlines()
            assert len(once_lines) == 2, once_lines
            assert f'scope=private msg={pre_msg1["id"]}' in once_lines[0], once_lines
            assert f'scope=private msg={pre_msg2["id"]}' in once_lines[1], once_lines
            print(f"4. watch --once drained {len(once_lines)} queued DMs in one batch")

            stop_no_watch = json.loads(
                subprocess.check_output(
                    [intern_bin, "hook", "stop"],
                    env=cli_env,
                    input=json.dumps({"terminationReason": "NO_TOOL_CALL", "fullyIdle": True, "continuationActive": False}),
                    text=True,
                )
            )
            assert stop_no_watch.get("decision") == "continue", stop_no_watch

            stream_proc = subprocess.Popen(
                [intern_bin, "watch"],
                env=cli_env,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                bufsize=1,
            )
            wait_for(
                lambda: json.loads(subprocess.check_output([intern_bin, "status"], env=cli_env, text=True)).get("watchers", 0) >= 1,
                desc="active watcher count",
            )
            stop_with_watch = json.loads(
                subprocess.check_output(
                    [intern_bin, "hook", "stop"],
                    env=cli_env,
                    input=json.dumps({"terminationReason": "NO_TOOL_CALL", "fullyIdle": True, "continuationActive": False}),
                    text=True,
                )
            )
            assert stop_with_watch == {}, stop_with_watch
            print("5. Stop hook verified (continue when watchers=0, allow when watchers=1)")

            w_t0 = time.monotonic()
            _, _, mention_msg = json_req(
                "POST",
                f"{irvc_url}/api/channels/1/messages",
                {"body": "hey @intern check this"},
                headers=human_hdrs,
            )
            line = stream_proc.stdout.readline().strip()
            latency_ms = (time.monotonic() - w_t0) * 1000
            want_line = f'EVENT mention #3 channel=1("general") scope=shared msg={mention_msg["id"]} by="alice" "hey @intern check this"'
            assert want_line == line, f"\n got: {line}\nwant: {want_line}"
            print(f"6. streaming watch delivered mention in {latency_ms:.1f} ms")

            _, _, thread_mention = json_req(
                "POST",
                f"{irvc_url}/api/channels/1/messages",
                {"body": "@intern inside thread", "threadRootId": mention_msg["id"]},
                headers=human_hdrs,
            )
            tline = stream_proc.stdout.readline().strip()
            assert f'thread={mention_msg["id"]}' in tline and f'msg={thread_mention["id"]}' in tline, tline

            subprocess.check_output(
                [intern_bin, "reply", "1", "--thread", str(mention_msg["id"]), "--reply-to", str(thread_mention["id"]), "thread ack"],
                env=cli_env,
                text=True,
            )
            thread_cli = subprocess.check_output([intern_bin, "thread", str(mention_msg["id"])], env=cli_env, text=True)
            assert "thread ack" in thread_cli and f"reply_to={thread_mention['id']}" in thread_cli, thread_cli
            print("7. inline reply and thread round-trip passed")

            _, _, non_mention = json_req(
                "POST",
                f"{irvc_url}/api/channels/1/messages",
                {"body": "regular chat without mention"},
                headers=human_hdrs,
            )
            assert non_mention["id"] > mention_msg["id"]

            mcp_proc = subprocess.Popen(
                [intern_bin, "mcp"],
                env=cli_env,
                stdin=subprocess.PIPE,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
            )
            png_path = os.path.join(td, "shot.png")
            make_png(png_path)
            requests = [
                {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {}},
                {"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
                {"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "intern_channels", "arguments": {}}},
                {"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": {"name": "intern_history", "arguments": {"channel_id": 1, "limit": 5}}},
                {"jsonrpc": "2.0", "id": 5, "method": "tools/call", "params": {"name": "intern_thread", "arguments": {"message_id": mention_msg["id"]}}},
                {"jsonrpc": "2.0", "id": 6, "method": "tools/call", "params": {"name": "intern_react", "arguments": {"message_id": mention_msg["id"], "reaction": "👍"}}},
                {"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": {"name": "intern_reply", "arguments": {"channel_id": 1, "body": "on it", "reply_to_id": mention_msg["id"]}}},
                {"jsonrpc": "2.0", "id": 8, "method": "tools/call", "params": {"name": "intern_upload", "arguments": {"channel_id": dm_id, "path": png_path, "caption": "proof"}}},
                {"jsonrpc": "2.0", "id": 9, "method": "tools/call", "params": {"name": "intern_typing", "arguments": {"channel_id": 1}}},
                {"jsonrpc": "2.0", "id": 10, "method": "tools/call", "params": {"name": "intern_catchup", "arguments": {"channel_id": 1, "peek": True}}},
            ]
            mcp_in = "\n".join(json.dumps(r) for r in requests) + "\n"
            mcp_out, mcp_err = mcp_proc.communicate(mcp_in, timeout=10)
            assert mcp_proc.returncode == 0, mcp_err
            responses = [json.loads(l) for l in mcp_out.splitlines() if l.strip()]
            assert len(responses) == len(requests), responses
            for resp in responses:
                assert "error" not in resp, resp
                if "result" in resp and isinstance(resp["result"], dict):
                    assert not resp["result"].get("isError", False), resp
            tool_names = [t["name"] for t in responses[1]["result"]["tools"]]
            assert "intern_thread" in tool_names and "intern_reply" in tool_names and "intern_catchup" in tool_names, tool_names
            catchup_payload = json.loads(responses[9]["result"]["content"][0]["text"])
            assert any(m["id"] == non_mention["id"] for m in catchup_payload["messages"]), catchup_payload
            print(f"8. MCP stdio round-trip passed ({len(tool_names)} tools, no token in MCP env)")

            pre_tool_payload = json.dumps(
                {
                    "toolCall": {
                        "id": "call_1",
                        "name": "run_command",
                        "args": {"CommandLine": "git push origin staging", "BypassSandbox": True, "toolSummary": "Push branch"},
                    },
                    "cwd": td,
                }
            )
            hook_result = {}

            def run_hook():
                out = subprocess.check_output(
                    [intern_bin, "hook", "pre-tool", "--timeout", "10"],
                    env=cli_env,
                    input=pre_tool_payload,
                    text=True,
                )
                hook_result["out"] = json.loads(out)

            th = threading.Thread(target=run_hook)
            th.start()

            def find_approval_msg():
                _, _, th_data = json_req("GET", f"{irvc_url}/api/messages/{mention_msg['id']}/thread", headers=human_hdrs)
                for m in reversed(th_data["replies"]):
                    if "git push origin staging" in m["body"]:
                        return m
                return None

            app_msg = wait_for(find_approval_msg, desc="approval prompt routed to active channel thread")
            json_req("POST", f"{irvc_url}/api/messages/{app_msg['id']}/reactions", {"reaction": "👍"}, headers=bob_hdrs)
            th.join(timeout=5)
            assert not th.is_alive(), "hook pre-tool did not finish after channel member 👍 reaction"
            assert hook_result["out"]["decision"] == "allow", hook_result
            assert "bob" in hook_result["out"]["reason"], hook_result
            assert hook_result["out"]["permissionOverrides"] == ["command(git push origin staging)"], hook_result

            raw_commit_hook = json.loads(
                subprocess.check_output(
                    [intern_bin, "hook", "pre-tool"],
                    env=cli_env,
                    input=json.dumps(
                        {
                            "toolCall": {
                                "name": "run_command",
                                "args": {"CommandLine": "git commit -m bypass", "BypassSandbox": False},
                            }
                        }
                    ),
                    text=True,
                )
            )
            assert raw_commit_hook["decision"] == "deny" and "intern commit" in raw_commit_hook["reason"], raw_commit_hook

            active_ctx = json.loads(subprocess.check_output([intern_bin, "active"], env=cli_env, text=True))
            assert active_ctx["hasEvent"] and active_ctx["author"] == "alice", active_ctx
            assert active_ctx["eventSeq"] > 0, active_ctx
            assert active_ctx["coAuthor"] == "Alice Example <alice@example.com>", active_ctx

            demo_repo = os.path.join(td, "demo-repo")
            os.makedirs(demo_repo, exist_ok=True)
            subprocess.check_call(["git", "-C", demo_repo, "init"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.check_call(["git", "-C", demo_repo, "config", "user.name", "Intern Bot"])
            subprocess.check_call(["git", "-C", demo_repo, "config", "user.email", "intern@example.com"])
            with open(os.path.join(demo_repo, "a.txt"), "w") as f:
                f.write("ok\n")
            subprocess.check_call(["git", "-C", demo_repo, "add", "a.txt"])
            subprocess.check_call([intern_bin, "commit", "--repo", demo_repo, "-m", "Add file"], env=cli_env, stdout=subprocess.DEVNULL)
            commit_msg = subprocess.check_output(["git", "-C", demo_repo, "log", "-1", "--format=%B"], text=True)
            assert "Co-Authored-By: Alice Example <alice@example.com>" in commit_msg, commit_msg
            print("9a. active context, intern commit trailer, and PreToolUse git enforcement passed")

            post_tool_out = json.loads(
                subprocess.check_output(
                    [intern_bin, "hook", "post-tool"],
                    env=cli_env,
                    input=json.dumps(
                        {
                            "toolCall": {
                                "id": "call_pr_1",
                                "name": "run_command",
                                "args": {"CommandLine": "gh pr create --title Add-trace-view"},
                            },
                            "toolResponse": {"output": "https://github.com/acme/intern/pull/31\n"},
                            "cwd": demo_repo,
                        }
                    ),
                    text=True,
                )
            )
            assert post_tool_out == {}, post_tool_out

            sock_path = os.path.join(xdg_run, "intern.sock")
            trace_data = unix_json_get(sock_path, "/traces")
            pr_traces = [
                tr for tr in trace_data["traces"]
                if tr.get("source") == "hook:post"
                and tr.get("eventSeq") == active_ctx["eventSeq"]
                and any(l.get("url") == "https://github.com/acme/intern/pull/31" for l in tr.get("links", []))
            ]
            assert len(pr_traces) == 1, trace_data["traces"]
            assert pr_traces[0]["category"] == "effect" and pr_traces[0]["kind"] == "github", pr_traces[0]
            assert any(tr.get("source") == "commit" for tr in trace_data["traces"]), trace_data["traces"]
            assert any(tr.get("source") == "hook:pre" and tr.get("status") == "denied" for tr in trace_data["traces"]), trace_data["traces"]

            ui_port = pick_port()
            ui_proc = subprocess.Popen(
                [intern_bin, "ui", "--listen", f"127.0.0.1:{ui_port}"],
                env=cli_env,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
            )
            try:
                ui_state = wait_for(
                    lambda: json_req("GET", f"http://127.0.0.1:{ui_port}/api/state")[2],
                    desc="intern ui /api/state",
                )
                assert ui_state["live"] and len(ui_state["traces"]) >= 3, ui_state
            finally:
                ui_proc.terminate()
                ui_proc.wait(timeout=5)
            print("9b. PostToolUse trace, active event linkage, GitHub PR link extraction, and intern ui passed")

            deny_res = {}

            def run_deny():
                p = subprocess.run(
                    [intern_bin, "approve", "--channel", "alice", "--timeout", "10", "rm -rf /tmp/demo"],
                    env=cli_env,
                    capture_output=True,
                    text=True,
                )
                deny_res["rc"] = p.returncode
                deny_res["out"] = json.loads(p.stdout)

            th2 = threading.Thread(target=run_deny)
            th2.start()

            def find_deny_msg():
                _, _, dm_hist = json_req("GET", f"{irvc_url}/api/channels/{dm_id}/messages", headers=human_hdrs)
                for m in reversed(dm_hist["messages"]):
                    if "rm -rf /tmp/demo" in m["body"]:
                        return m
                return None

            wait_for(find_deny_msg, desc="second approval prompt in DM")
            json_req("POST", f"{irvc_url}/api/channels/{dm_id}/messages", {"body": "n"}, headers=human_hdrs)
            th2.join(timeout=5)
            assert not th2.is_alive(), "approve did not finish after DM 'n' reply"
            assert deny_res["rc"] == 2 and deny_res["out"]["status"] == "denied", deny_res
            print("9c. chat approval verified (channel-member 👍 allow by @bob, DM override 'n' deny)")

            time.sleep(0.15)
            st2 = json.loads(subprocess.check_output([intern_bin, "status"], env=cli_env, text=True))
            assert st2["totalEvents"] == 4 and st2["unreadEvents"] == 0, st2
            print(f"10. self-messages, non-mentions, and approval replies ignored (totalEvents={st2['totalEvents']}, unread={st2['unreadEvents']})")

            stream_proc.terminate()
            stream_proc.wait(timeout=5)
            stream_proc = None

            peek_json = json.loads(subprocess.check_output([intern_bin, "catchup", "1", "--peek", "--json"], env=cli_env, text=True))
            assert any(m["id"] == non_mention["id"] for m in peek_json["messages"]), peek_json

            _, _, chat_a = json_req(
                "POST",
                f"{irvc_url}/api/channels/1/messages",
                {"body": "missed context message A"},
                headers=human_hdrs,
            )
            _, _, old_thread_reply = json_req(
                "POST",
                f"{irvc_url}/api/channels/1/messages",
                {"body": "new reply on older thread", "threadRootId": mention_msg["id"]},
                headers=bob_hdrs,
            )
            _, _, wakeup_mention = json_req(
                "POST",
                f"{irvc_url}/api/channels/1/messages",
                {"body": "@intern catch up on everything above"},
                headers=human_hdrs,
            )
            _, _, post_mention_followup = json_req(
                "POST",
                f"{irvc_url}/api/channels/1/messages",
                {"body": "follow-up right after mention without ping"},
                headers=human_hdrs,
            )
            wait_for(
                lambda: json.loads(subprocess.check_output([intern_bin, "status"], env=cli_env, text=True)).get("unreadEvents", 0) >= 1,
                desc="wakeup mention queued",
            )
            ctx_out = subprocess.check_output([intern_bin, "watch", "--once"], env=cli_env, text=True)
            assert f'EVENT mention #5 channel=1("general") scope=shared msg={wakeup_mention["id"]}' in ctx_out, ctx_out
            assert "CONTEXT channel=1(" in ctx_out and "END CONTEXT" in ctx_out, ctx_out
            assert "regular chat without mention" in ctx_out, ctx_out
            assert "missed context message A" in ctx_out, ctx_out
            assert "new reply on older thread" in ctx_out, ctx_out
            assert "follow-up right after mention without ping" in ctx_out, ctx_out

            empty_catchup = json.loads(subprocess.check_output([intern_bin, "catchup", "1", "--json"], env=cli_env, text=True))
            assert empty_catchup["totalMessages"] == 0 and empty_catchup["latestId"] >= post_mention_followup["id"], empty_catchup

            bulk_ids = []
            for i in range(115):
                _, _, bm = json_req(
                    "POST",
                    f"{irvc_url}/api/channels/1/messages",
                    {"body": f"bulk page test {i}"},
                    headers=human_hdrs,
                )
                bulk_ids.append(bm["id"])
            paginated = json.loads(subprocess.check_output([intern_bin, "catchup", "1", "--json"], env=cli_env, text=True))
            assert len(paginated["messages"]) == 115, len(paginated["messages"])
            assert paginated["messages"][0]["id"] == bulk_ids[0] and paginated["messages"][-1]["id"] == bulk_ids[-1], paginated
            hist_since = subprocess.check_output(
                [intern_bin, "history", "1", "--since", str(bulk_ids[0]), "--limit", "120"],
                env=cli_env,
                text=True,
            ).strip().splitlines()
            assert len(hist_since) == 114, len(hist_since)
            print("11. conversation tracking, active thread catch-up, watch CONTEXT block, and >100-msg pagination passed")

            intern_proc.terminate()
            intern_stdout, intern_stderr = intern_proc.communicate(timeout=5)
            intern_proc = None
            assert intern_stdout == "", f"daemon wrote to stdout: {intern_stdout!r}"
            assert "connected to" in intern_stderr and "queued dm #1" in intern_stderr, intern_stderr

            intern_proc = subprocess.Popen(
                [intern_bin, "daemon"],
                env=daemon_env,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
            )
            wait_for(
                lambda: json.loads(subprocess.check_output([intern_bin, "status"], env=cli_env, text=True)).get("connected"),
                desc="intern daemon reconnected after restart",
            )
            after_restart = json.loads(subprocess.check_output([intern_bin, "catchup", "1", "--json"], env=cli_env, text=True))
            assert after_restart["sinceId"] == bulk_ids[-1] and after_restart["totalMessages"] == 0, after_restart

            _, _, root_eq = json_req(
                "POST",
                f"{irvc_url}/api/channels/1/messages",
                {"body": "root equal to since"},
                headers=human_hdrs,
            )
            subprocess.check_output([intern_bin, "catchup", "1"], env=cli_env, text=True)
            json_req(
                "POST",
                f"{irvc_url}/api/channels/1/messages",
                {"body": "@intern check root equal to since", "threadRootId": root_eq["id"]},
                headers=human_hdrs,
            )
            json_req(
                "POST",
                f"{irvc_url}/api/channels/{dm_id}/messages",
                {"body": "channel filter dm check"},
                headers=human_hdrs,
            )
            wait_for(
                lambda: json.loads(subprocess.check_output([intern_bin, "status"], env=cli_env, text=True)).get("unreadEvents", 0) >= 2,
                desc="channel filter events queued",
            )
            dm_filtered = subprocess.check_output([intern_bin, "watch", "--channel", "alice", "--once"], env=cli_env, text=True)
            assert "channel filter dm check" in dm_filtered, dm_filtered
            st_mid = json.loads(subprocess.check_output([intern_bin, "status"], env=cli_env, text=True))
            assert st_mid["unreadEvents"] == 1, st_mid
            gen_filtered = subprocess.check_output([intern_bin, "watch", "--channel", "general", "--once"], env=cli_env, text=True)
            assert "CONTEXT" in gen_filtered and "root equal to since" in gen_filtered, gen_filtered
            st_done = json.loads(subprocess.check_output([intern_bin, "status"], env=cli_env, text=True))
            assert st_done["unreadEvents"] == 0, st_done
            print("12. daemon restart, out-of-order channel watch ack, and root==since thread context passed")

            intern_proc.terminate()
            intern_proc.communicate(timeout=5)
            intern_proc = None

            login_out = subprocess.check_output([intern_bin, "login", "--stdin"], env=cli_env, input=bot_token + "\n", text=True)
            assert "logged in as @intern" in login_out, login_out
            tok_file = os.path.join(xdg_cfg, "intern", "token")
            assert (os.stat(tok_file).st_mode & 0o777) == 0o600, oct(os.stat(tok_file).st_mode)

            acp_script = os.path.join(td, "acp_stub.py")
            with open(acp_script, "w") as f:
                f.write(
                    "import json, sys\n"
                    "for line in sys.stdin:\n"
                    "    line = line.strip()\n"
                    "    if not line: continue\n"
                    "    m = json.loads(line)\n"
                    "    mid, meth = m.get('id'), m.get('method')\n"
                    "    if meth == 'initialize': print(json.dumps({'jsonrpc':'2.0','id':mid,'result':{'protocolVersion':1}}), flush=True)\n"
                    "    elif meth == 'session/new': print(json.dumps({'jsonrpc':'2.0','id':mid,'result':{'sessionId':'v-sess'}}), flush=True)\n"
                    "    elif meth in ('session/set_mode','session/set_model'): print(json.dumps({'jsonrpc':'2.0','id':mid,'result':{}}), flush=True)\n"
                    "    elif meth == 'session/prompt':\n"
                    "        print(json.dumps({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'v-sess','update':{'sessionUpdate':'tool_call','toolCallId':'t1','name':'run_command','args':{'CommandLine':'git push origin main'}}}}), flush=True)\n"
                    "        print(json.dumps({'jsonrpc':'2.0','method':'session/update','params':{'sessionId':'v-sess','update':{'sessionUpdate':'tool_call_update','toolCallId':'t1','status':'completed','rawOutput':{'output':'ok'}}}}), flush=True)\n"
                    "        print(json.dumps({'jsonrpc':'2.0','id':mid,'result':{'stopReason':'end_turn'}}), flush=True)\n"
                )
            intern_proc = subprocess.Popen(
                [intern_bin, "acp", "--cmd", f"python3 {acp_script}", "--timeout", "5"],
                env=cli_env,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
            )
            wait_for(
                lambda: json.loads(subprocess.check_output([intern_bin, "status"], env=cli_env, text=True)).get("connected"),
                desc="intern acp in-process daemon connected",
            )
            json_req("POST", f"{irvc_url}/api/channels/{dm_id}/messages", {"body": "acp verify turn"}, headers=human_hdrs)
            wait_for(
                lambda: any(
                    tr.get("source") == "acp" and tr.get("category") == "effect" and tr.get("kind") == "git"
                    for tr in unix_json_get(sock_path, "/traces")["traces"]
                ),
                desc="acp classified git effect trace",
            )
            wait_for(
                lambda: json.loads(subprocess.check_output([intern_bin, "status"], env=cli_env, text=True)).get("unreadEvents") == 0,
                desc="acp event acked",
            )
            intern_proc.terminate()
            intern_proc.communicate(timeout=5)
            intern_proc = None
            print("13. token file login (0600) and intern acp in-process daemon, trace classification, and ack passed")

            size_mb = os.path.getsize(intern_bin) / (1024 * 1024)
            total_s = time.monotonic() - t0
            print(f"PASS: verified in {total_s:.2f}s (intern binary {size_mb:.2f} MB)")
        finally:
            for p in (stream_proc, intern_proc, irvc_proc):
                if p is not None and p.poll() is None:
                    p.terminate()
                    try:
                        p.wait(timeout=5)
                    except subprocess.TimeoutExpired:
                        p.kill()


if __name__ == "__main__":
    main()
