"""Offline smoke tests against the compiled executable. Python 3, no dependencies."""

from contextlib import contextmanager
import json
import os
from pathlib import Path
import secrets
import select
import signal
import socket
import subprocess
import sys
import tempfile
import threading


WINDOWS = os.name == "nt"
TEMP_ROOT = None if WINDOWS else "/tmp"
DEFAULT_BINARY = "bin/whatscli.exe" if WINDOWS else "bin/whatscli"
BINARY = Path(sys.argv[1] if len(sys.argv) > 1 else DEFAULT_BINARY).resolve()
ID = "12025550101@s.whatsapp.net"


def read_line(stream):
    if WINDOWS:
        # Windows select() can only wait on sockets. A timed-out process is
        # stopped by process(), which also releases its pipe reader.
        result = []
        reader = threading.Thread(target=lambda: result.append(stream.readline()), daemon=True)
        reader.start()
        reader.join(10)
        if reader.is_alive():
            raise TimeoutError("No response from WhatsCLI")
        line = result[0]
    else:
        if not select.select([stream], [], [], 10)[0]:
            raise TimeoutError("No response from WhatsCLI")
        line = stream.readline()
    if not line:
        raise RuntimeError("WhatsCLI exited early")
    return line


@contextmanager
def process(base, *args):
    with subprocess.Popen(
        [*base, *args],
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        bufsize=0,
        creationflags=subprocess.CREATE_NEW_PROCESS_GROUP if WINDOWS else 0,
    ) as proc:
        try:
            yield proc
        finally:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    raise


def stop_server(host):
    if WINDOWS:
        import ctypes
        if not ctypes.windll.kernel32.GetConsoleCP():
            # A headless runner cannot send a console control event.
            # Exercise abrupt exit here. The ConPTY test covers Ctrl+C.
            host.terminate()
            host.wait(timeout=5)
            return
        host.send_signal(signal.CTRL_BREAK_EVENT)
    else:
        host.send_signal(signal.SIGINT)
    assert host.wait(timeout=5) == 0


def cli(base, *args, text="", expected=0):
    p = subprocess.run(
        [*base, *args, "--json"], input=text, capture_output=True,
        encoding="utf-8", timeout=10,
    )
    assert p.returncode == expected and not p.stderr, (args, p.returncode, p.stderr)
    record = json.loads(p.stdout)
    assert record["v"] == 1 and record["ok"] == (expected == 0)
    assert record["demo"]
    return record["data" if expected == 0 else "error"]


def check_text_only(page):
    """Image messages expose the normal message fields on every public API."""
    items = [m for m in page["items"] if m["kind"] in ("image", "sticker")]
    assert {m["kind"] for m in items} == {"image", "sticker"}
    allowed = {"id", "chat_id", "sender_id", "sender", "kind", "text", "status",
               "reply_to", "timestamp", "expires_at", "from_me", "edited"}
    assert all(m.keys() <= allowed and len(m["text"]) < 128 for m in items)


def mcp(base, writable):
    args = ["mcp", "--allow-chat", ID]
    if writable:
        args.append("--allow-send")
    with process(base, *args) as p:
        serial = 0

        def request(method, params, notification=False):
            nonlocal serial
            serial += 1
            r = {"jsonrpc": "2.0", "method": method, "params": params}
            if not notification:
                r["id"] = serial
            p.stdin.write(json.dumps(r).encode() + b"\n")
            if notification:
                return
            result = json.loads(read_line(p.stdout))
            assert result["id"] == serial and "error" not in result, result
            return result["result"]

        def call(name, **kwargs):
            return request("tools/call", {"name": name, "arguments": kwargs})

        init = request("initialize", {
            "protocolVersion": "2025-11-25",
            "capabilities": {}, "clientInfo": {"name": "checks", "version": "1"},
        })
        assert init["serverInfo"]["name"] == "whatscli"
        request("notifications/initialized", {}, notification=True)
        methods = {t["name"] for t in request("tools/list", {})["tools"]}
        assert ("send_text" in methods) == writable
        assert call("status")["structuredContent"]["demo"]
        chats = call("list_chats")["structuredContent"]["items"]
        assert len(chats) == 1 and chats[0]["id"] == ID and "preview" not in chats[0]
        assert call("read_messages", chat_id="10002@lid")["isError"]
        assert call("search_messages", query="café")["isError"]
        page = call("read_messages", chat_id=ID, limit=1)["structuredContent"]
        assert len(page["items"]) == 1
        earlier = call("read_messages", chat_id=ID, limit=1, cursor=page["next"])
        assert earlier["structuredContent"]["items"][0]["id"] != page["items"][0]["id"]
        check_text_only(call("read_messages", chat_id=ID, limit=3)["structuredContent"])
        if writable:
            payload = dict(chat_id=ID, text="Comprobación de escritorio", key="integration-key")
            assert call("send_text", **payload, confirm=False)["isError"]
            sent = call("send_text", **payload, confirm=True)["structuredContent"]
            assert sent["demo"] and sent["status"] == "sent"
            retry = cli(base, "send", "--to", ID, "--stdin", "--confirm",
                        "--key", payload["key"], text=payload["text"])
            assert sent["id"] == retry["id"]
            matches = cli(base, "search", "comprobacion", "--chat", ID)
            assert len(matches["items"]) == 1
        p.stdin.close()
        assert p.wait(timeout=5) == 0
        assert not p.stderr.read()


def mcp_legacy_batch(base):
    # Older negotiated protocols allow an array of calls in one frame.
    with process(base, "mcp", "--allow-chat", ID) as p:
        def send(message):
            p.stdin.write(json.dumps(message).encode() + b"\n")

        send({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {
            "protocolVersion": "2025-03-26", "capabilities": {},
            "clientInfo": {"name": "checks", "version": "1"},
        }})
        assert json.loads(read_line(p.stdout))["result"]["protocolVersion"] == "2025-03-26"
        send({"jsonrpc": "2.0", "method": "notifications/initialized"})
        send([{"jsonrpc": "2.0", "id": i, "method": "ping"} for i in (2, 3)])
        replies = json.loads(read_line(p.stdout))
        assert {r["id"] for r in replies if "result" in r} == {2, 3}
        p.stdin.close()
        assert p.wait(timeout=5) == 0 and not p.stderr.read()


def blocked_keyring():
    if not sys.platform.startswith("linux"):
        return
    with tempfile.TemporaryDirectory(prefix="wc-", dir=TEMP_ROOT) as directory:
        # A private, silent D-Bus endpoint simulates an unanswered desktop
        # dialog. Never talk to the user's real keyring during the test.
        path = Path(directory)
        metadata = path / "vault"
        marker = "keyring-v1:" + secrets.token_hex(16)
        metadata.write_text(marker)
        metadata.chmod(0o600)
        endpoint = str(path / "bus")
        env = dict(os.environ, DBUS_SESSION_BUS_ADDRESS="unix:path=" + endpoint)
        with socket.socket(socket.AF_UNIX) as bus:
            bus.bind(endpoint)
            bus.listen(1)
            p = subprocess.run(
                [BINARY, "--data-dir", directory, "status", "--timeout", "250ms", "--json"],
                capture_output=True, timeout=3, env=env,
            )
            assert p.returncode == 4 and not p.stderr
            assert json.loads(p.stdout)["error"]["code"] == "timeout"
            assert metadata.read_text() == marker and not (path / "session.db").exists()


def offline_profile(directory):
    # Reuse the private, empty directory after the last demo owner closed.
    # A synthetic vault allows testing the actual OS handle without pairing.
    path = Path(directory) / "demo"
    assert not list(path.iterdir())
    vault = path / "vault"
    vault.write_text("argon2id-v1:" + secrets.token_hex(16), encoding="ascii")
    vault.chmod(0o600)
    password = ("Prueba sintética " + secrets.token_hex(12)).encode()
    base = [BINARY, "--data-dir", path, "--json"]

    def status(phrase, expected):
        read, write = os.pipe()
        try:
            with os.fdopen(write, "wb") as stream:
                stream.write(phrase + b"\r\n")
            if WINDOWS:
                import msvcrt
                fd = msvcrt.get_osfhandle(read)
                os.set_handle_inheritable(fd, True)
                info = subprocess.STARTUPINFO()
                info.lpAttributeList = {"handle_list": [fd]}
                options = {"startupinfo": info, "close_fds": True}
            else:
                fd = read
                options = {"pass_fds": (fd,)}
            p = subprocess.run(
                [*base, "status", "--passphrase-fd", str(fd)], capture_output=True,
                timeout=10, **options,
            )
        finally:
            os.close(read)
        assert p.returncode == expected and not p.stderr and phrase not in p.stdout
        response = json.loads(p.stdout)
        if expected == 0:
            assert response["ok"] and not response["data"]["linked"]
        else:
            assert not response["ok"] and response["error"]["code"] == "profile"

    status(password, 0)
    db = (path / "session.db").read_bytes()
    assert db and b"SQLite format 3" not in db and password not in db
    status(password + b"-wrong", 3)
    status(password, 0)
    p = subprocess.run([*base, "forget", "--confirm"], capture_output=True, timeout=10, check=True)
    assert json.loads(p.stdout)["ok"] and not list(path.iterdir())


def main():
    blocked_keyring()
    with tempfile.TemporaryDirectory(prefix="wc-", dir=TEMP_ROOT) as directory:
        os.environ["WHATSCLI_HOME"] = directory
        if WINDOWS:
            os.environ["TMP"] = os.environ["TEMP"] = directory
        base = [BINARY, "--demo", "--data-dir", directory]
        assert cli(base, "status")["demo"]
        check_text_only(cli(base, "messages", ID, "--limit", "3"))
        for write in (False, True):
            with process(base, "serve", *(["--share-send"] if write else [])) as host:
                assert b"Demo" in read_line(host.stderr)
                assert b"Ctrl+C" in read_line(host.stderr)
                assert cli(base, "chats", "--limit", "1")["items"][0]["id"] == ID
                check_text_only(cli(base, "messages", ID, "--limit", "3"))
                assert cli(base, "send", "--to", ID, "--stdin", text="demo")["dry_run"]
                if not write:
                    denied = cli(base, "send", "--to", ID, "--stdin", "--confirm",
                                 "--key", "x", text="demo", expected=5)
                    assert denied["code"] == "forbidden"
                mcp(base, write)
                if not write:
                    mcp_legacy_batch(base)
                stop_server(host)
            for marker in ("local.sock", ".whatscli.lock"):
                assert not (Path(directory) / "demo" / marker).exists()
        assert not (Path(directory) / "session.db").exists()
        offline_profile(directory)
    print("OK - CLI, JSON, local IPC, MCP stdio, permissions, deduplication and encrypted reopen")


if __name__ == "__main__":
    main()
