"""Measure client startup and persistent MCP requests against fictional data."""

import io
import json
import math
import os
import statistics
import subprocess
import tempfile
import time

from smoke import BINARY, ID, TEMP_ROOT, WINDOWS, process, read_line, stop_server


def report(label, elapsed):
    p95 = sorted(elapsed)[math.ceil(len(elapsed) * 0.95) - 1]
    median = statistics.median(elapsed)
    print(f"{label} (n={len(elapsed)})   median {median:.2f} ms   p95 {p95:.2f} ms")


def measure_cli(base, label):
    elapsed = []
    for i in range(52):
        start = time.perf_counter_ns()
        response = subprocess.run(
            [*base, "messages", ID, "--json"], capture_output=True, check=True, timeout=5,
        )
        duration = (time.perf_counter_ns() - start) / 1e6
        data = json.loads(response.stdout)
        assert data["demo"] and len(data["data"]["items"]) == 32
        if i >= 2:
            elapsed.append(duration)
    report(label, elapsed)


def measure_mcp(base):
    with process(base, "mcp", "--all-chats") as server:
        # One request at a time. Avoid timing a separate Python read syscall
        # per byte of the JSON response when using the unbuffered test harness.
        output = io.BufferedReader(server.stdout)

        def request(serial, method, params):
            msg = {"jsonrpc": "2.0", "method": method, "params": params}
            if serial is not None:
                msg["id"] = serial
            server.stdin.write(json.dumps(msg).encode() + b"\n")
            if serial is None:
                return
            return json.loads(read_line(output))["result"]

        request(1, "initialize", {
            "protocolVersion": "2025-11-25", "capabilities": {},
            "clientInfo": {"name": "bench", "version": "1"},
        })
        request(None, "notifications/initialized", {})
        elapsed = []
        params = {"name": "read_messages", "arguments": {"chat_id": ID, "limit": 20}}
        for i in range(510):
            start = time.perf_counter_ns()
            response = request(i + 2, "tools/call", params)
            duration = (time.perf_counter_ns() - start) / 1e6
            assert len(response["structuredContent"]["items"]) == 20
            if i >= 10:
                elapsed.append(duration)
        report("Persistent MCP, 20 messages", elapsed)
        server.stdin.close()
        assert server.wait(timeout=5) == 0


def main():
    with tempfile.TemporaryDirectory(prefix="wc-", dir=TEMP_ROOT) as directory:
        if WINDOWS:
            os.environ["TMP"] = os.environ["TEMP"] = directory
        base = [BINARY, "--demo", "--data-dir", directory]
        measure_cli(base, "Standalone CLI, 32 messages")
        with process(base, "serve") as host:
            assert b"Demo" in read_line(host.stderr)
            assert b"Ctrl+C" in read_line(host.stderr)
            measure_cli(base, "Shared CLI, 32 messages")
            stop_server(host)
        measure_mcp(base)


if __name__ == "__main__":
    main()
