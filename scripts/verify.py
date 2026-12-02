import json
import os
import socket
import struct
import subprocess
import tempfile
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

        print("1. creating irvc invite and bot account")
        inv_out = subprocess.check_output([irvc_bin, "--db", irvc_db, "invite"], text=True)
        invite_token = [l.split(":", 1)[1].strip() for l in inv_out.splitlines() if l.startswith("invite token:")][0]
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
            print(f"2. human user claimed id={human['id']} username={human['username']}")

            _, _, users = json_req("GET", f"{irvc_url}/api/users", headers=human_hdrs)
            bot_id = [u["id"] for u in users if u["username"] == "intern"][0]
            _, _, dm_ch = json_req("POST", f"{irvc_url}/api/dms/{bot_id}", headers=human_hdrs)
            dm_id = dm_ch["id"]

            _, _, pre_msg = json_req(
                "POST",
                f"{irvc_url}/api/channels/{dm_id}/messages",
                {"body": "queued before daemon start"},
                headers=human_hdrs,
            )

            xdg_cfg = os.path.join(td, "cfg")
            xdg_state = os.path.join(td, "state")
            xdg_run = os.path.join(td, "run")
            os.makedirs(os.path.join(xdg_cfg, "intern"), exist_ok=True)
            with open(os.path.join(xdg_cfg, "intern", "config.json"), "w") as f:
                json.dump({"irvc_url": irvc_url, "repos_dir": td}, f)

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
                return st if st.get("connected") and st.get("unreadEvents", 0) >= 1 else None

            st = wait_for(connected_status, desc="intern daemon connected with catch-up event")
            boot_ms = (time.monotonic() - d_start) * 1000
            print(f"3. intern daemon connected in {boot_ms:.0f} ms (bot=@{st['botUser']}, unread={st['unreadEvents']})")

            once_out = subprocess.check_output([intern_bin, "watch", "--once"], env=cli_env, text=True).strip()
            assert f'msg={pre_msg["id"]}' in once_out and "queued before daemon start" in once_out, once_out
            print(f"4. watch --once delivered catch-up DM: {once_out}")

            stream_proc = subprocess.Popen(
                [intern_bin, "watch"],
                env=cli_env,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                bufsize=1,
            )
            time.sleep(0.1)

            w_t0 = time.monotonic()
            _, _, mention_msg = json_req(
                "POST",
                f"{irvc_url}/api/channels/1/messages",
                {"body": "hey @intern check this"},
                headers=human_hdrs,
            )
            line = stream_proc.stdout.readline().strip()
            latency_ms = (time.monotonic() - w_t0) * 1000
            assert f'EVENT mention #2 channel=1("general") msg={mention_msg["id"]} by="alice" "hey @intern check this"' == line, line
            print(f"5. streaming watch delivered mention in {latency_ms:.1f} ms")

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
                {"jsonrpc": "2.0", "id": 5, "method": "tools/call", "params": {"name": "intern_react", "arguments": {"message_id": mention_msg["id"], "reaction": "+1"}}},
                {"jsonrpc": "2.0", "id": 6, "method": "tools/call", "params": {"name": "intern_reply", "arguments": {"channel_id": 1, "body": "on it"}}},
                {"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": {"name": "intern_upload", "arguments": {"channel_id": dm_id, "path": png_path, "caption": "proof"}}},
                {"jsonrpc": "2.0", "id": 8, "method": "tools/call", "params": {"name": "intern_typing", "arguments": {"channel_id": 1}}},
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
            assert "intern_reply" in tool_names and "intern_upload" in tool_names, tool_names
            print(f"6. MCP stdio round-trip passed ({len(tool_names)} tools, no token in MCP env)")

            _, _, hist = json_req("GET", f"{irvc_url}/api/channels/1/messages", headers=human_hdrs)
            bodies = [m["body"] for m in hist["messages"]]
            assert "on it" in bodies, bodies
            reacted = [m for m in hist["messages"] if m["id"] == mention_msg["id"]][0]
            assert "intern" in reacted.get("reactions", {}).get("+1", []), reacted

            _, _, dm_hist = json_req("GET", f"{irvc_url}/api/channels/{dm_id}/messages", headers=human_hdrs)
            assert any("/api/media/" in m["body"] and "proof" in m["body"] for m in dm_hist["messages"]), dm_hist

            time.sleep(0.15)
            st2 = json.loads(subprocess.check_output([intern_bin, "status"], env=cli_env, text=True))
            assert st2["totalEvents"] == 2 and st2["unreadEvents"] == 0, st2
            print(f"7. self-messages and non-mentions ignored (totalEvents={st2['totalEvents']}, unread={st2['unreadEvents']})")

            stream_proc.terminate()
            stream_proc.wait(timeout=5)
            stream_proc = None
            intern_proc.terminate()
            intern_stdout, intern_stderr = intern_proc.communicate(timeout=5)
            intern_proc = None
            assert intern_stdout == "", f"daemon wrote to stdout: {intern_stdout!r}"
            assert "connected to" in intern_stderr and "queued dm #1" in intern_stderr, intern_stderr
            print("8. daemon stdout clean, stderr logs clean")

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
