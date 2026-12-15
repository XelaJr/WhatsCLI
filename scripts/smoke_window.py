"""Verify that the native viewer presents a frame and follows the parent pipe."""

import os
import struct
import subprocess
import threading

from smoke import BINARY


def check(actual):
    with subprocess.Popen([BINARY, "--internal-photo-window"], stdin=subprocess.PIPE,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE) as proc:
        deadline = threading.Timer(20, proc.kill)
        deadline.start()
        try:
            w, h = 1024, 768
            proc.stdin.write(struct.pack("<IIB", w, h, int(actual)))
            proc.stdin.write(bytes([15, 151, 110, 255]) * (w * h))
            proc.stdin.flush()
            assert proc.stdout.read(1) == b"\x01", "The driver did not present a desktop frame"
            assert proc.poll() is None
            proc.stdin.close()  # A parent process exit must also close the window.
            assert proc.wait(timeout=5) == 0
        finally:
            deadline.cancel()
            if proc.poll() is None:
                proc.kill()


if __name__ == "__main__":
    for key in ("SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY", "MOSH_CONNECTION"):
        if os.getenv(key):
            raise SystemExit("Run the desktop smoke test on a local display")
    check(False)
    check(True)
    print("OK - Native image window, fit, 1:1, and clean exit on parent disconnect")
