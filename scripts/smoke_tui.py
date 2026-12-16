"""Drive the compiled demo in a real pseudo-terminal. No account or network."""

import base64
import errno
import fcntl
import os
from pathlib import Path
import pty
import select
import signal
import struct
import tempfile
import termios
import time

from smoke import BINARY, ID, cli


def expect(fd, marker, timeout=5):
    """Wait for a specific transition without a fixed delay or a terminal log."""
    until = time.monotonic() + timeout
    data = b""
    while marker not in data:
        if not select.select([fd], [], [], max(0, until - time.monotonic()))[0]:
            raise TimeoutError(f"Terminal did not display {marker!r}")
        chunk = os.read(fd, 65536)
        if not chunk:
            raise RuntimeError("Terminal exited before completing the test")
        data = data[-len(marker):] + chunk


def finish(pid, fd):
    os.write(fd, b"\x03")
    until = time.monotonic() + 5
    while time.monotonic() < until:
        # Drain the final frame and alternate-screen cleanup before joining.
        if select.select([fd], [], [], 0.1)[0]:
            try:
                os.read(fd, 65536)
            except OSError as err:
                if err.errno != errno.EIO:
                    raise
        done, status = os.waitpid(pid, os.WNOHANG)
        if done:
            return status
    raise TimeoutError("Terminal did not close on Ctrl+C")


def check_clipboard(fd, base):
    """Act as an OSC 52 terminal. Do not query or overwrite a real clipboard."""
    def osc(data):
        return b"\x1b]52;c;" + base64.b64encode(data.encode()) + b"\x1b\\"

    text = "ClipboardAncla año\r\nLínea dos"
    os.write(fd, b"\x16")
    expect(fd, b"\x1b]52;c;?\x1b\\")
    os.write(fd, osc(text))
    expect(fd, "Línea dos".encode())
    assert not cli(base, "search", "ClipboardAncla")["items"]
    os.write(fd, b"\x01\x03")  # Ctrl+A and Ctrl+C, without quitting
    expect(fd, osc(text.replace("\r\n", "\n")))
    os.write(fd, b"\x1b[C" + b"\x1b[1;2D" * 3 + b"\x03")
    expect(fd, osc("dos"))
    os.write(fd, b"\x15")
    expect(fd, b"Escribe un mensaje")
    # SGR mouse coordinates are one-based. Drag on the last message
    # at 110x36, then copy without the author, timestamp or padding.
    os.write(fd, b"\x1b[<0;55;32M\x1b[<32;63;32M\x1b[<0;63;32m\x03")
    expect(fd, osc("¿Quedamos"))
    # A reply arriving after a privacy transition cannot be pasted.
    os.write(fd, b"\x16")
    expect(fd, b"\x1b]52;c;?\x1b\\")
    os.write(fd, b"\x10")
    expect(fd, b"Ctrl+P para volver")
    os.write(fd, b"\x10")
    expect(fd, b"Escribe un mensaje")
    os.write(fd, osc("StaleClipboard") + b"\r")
    assert not cli(base, "search", "StaleClipboard")["items"]


def check_photo_paste(fd, base):
    """Use only the demo and WhatsCLI's in-memory clipboard on this remote PTY."""
    os.write(fd, b"\x1bOS")  # F4, then copy the open photo or sticker
    expect(fd, b"Volver")
    os.write(fd, b"\x03")
    expect(fd, b"WhatsCLI")
    os.write(fd, b"\x1bOS\x1b[15~")  # return, then F5
    expect(fd, b"[image]")
    os.write(fd, b"FotoAncla")
    expect(fd, b"FotoAncla")
    assert not cli(base, "search", "FotoAncla")["items"]
    os.write(fd, b"\r")
    until = time.monotonic() + 5
    while True:
        hits = cli(base, "search", "FotoAncla")["items"]
        if hits and hits[0]["status"] == "sent":
            break
        if time.monotonic() >= until:
            raise TimeoutError("Pasted demo photo was not recorded")
    assert len(hits) == 1 and hits[0]["chat_id"] == ID
    assert hits[0]["kind"] == "image" and hits[0]["text"] == "[Imagen] FotoAncla"
    assert "media" not in hits[0]


def run(base, graphics="text"):
    pid, fd = pty.fork()
    if not pid:
        try:
            fcntl.ioctl(0, termios.TIOCSWINSZ, struct.pack("HHHH", 36, 110, 0, 0))
            for key in ("NO_COLOR", "TERM_PROGRAM", "KONSOLE_VERSION", "TMUX", "STY",
                        "WT_SESSION", "DISPLAY", "WAYLAND_DISPLAY", "WSL_DISTRO_NAME"):
                os.environ.pop(key, None)
            os.environ.update(TERM="xterm-256color", COLORTERM="truecolor", LC_ALL="C.UTF-8",
                              SSH_TTY="pty-smoke",
                              WHATSCLI_GRAPHICS="text" if graphics == "text" else "auto")
            if graphics == "iterm":
                os.environ["TERM_PROGRAM"] = "iTerm.app"
            os.execv(BINARY, [*base, "--share-send"])
        finally:
            os._exit(127)
    try:
        expect(fd, b"Clara")
        os.write(fd, b"\r")
        expect(fd, b"Enviar")
        if graphics != "text":
            # Use real PTY reads/writes. Only terminal replies are simulated.
            os.write(fd, b"\x1bOQ")
            expect(fd, b"\x1b[16t")
            if graphics == "iterm":
                os.write(fd, b"\x1b]1337;ReportCellSize=17.50;8.00;2.0\x1b\\")
                marker = b"\x1b]1337;File=inline=1;"
            else:
                marker = b'\x1bP0;1;8q"1;1;'
            os.write(fd, b"\x1b[6;20;10t\x1b[4;720;1100t\x1b[?61;4;6;7;22c")
            expect(fd, marker)
            os.write(fd, b"\x1bOS")
            expect(fd, b"Ajustada", timeout=15)
            os.write(fd, b"1")
            expect(fd, b"Mover")
            # At Retina scale the sticker already fits horizontally.
            os.write(fd, b"\x1b[B")
            expect(fd, marker)
            os.write(fd, b"\x10")
            expect(fd, b"Ctrl+P para volver")
            status = finish(pid, fd)
            pid = None
            assert os.WIFEXITED(status) and os.WEXITSTATUS(status) == 0
            return
        check_clipboard(fd, base)
        os.write(fd, b"\x1b[200~TerminalAncla\r\nPegadoLinea\x1b[201~")
        expect(fd, b"PegadoLinea")
        assert not cli(base, "search", "TerminalAncla")["items"]

        # While hidden, typing and Enter must not alter or submit the draft.
        os.write(fd, b"\x10")
        expect(fd, b"Ctrl+P para volver")
        os.write(fd, b"omitido\r\x10")
        expect(fd, b"PegadoLinea")
        assert not cli(base, "search", "TerminalAncla")["items"]

        os.write(fd, b"\r")
        expect(fd, b"TerminalAncla")
        until = time.monotonic() + 5
        while True:
            hits = cli(base, "search", "TerminalAncla")["items"]
            if hits and hits[0]["status"] == "sent":
                break
            if time.monotonic() >= until:
                raise TimeoutError("Demo send was not recorded")
        assert len(hits) == 1 and hits[0]["chat_id"] == ID
        assert hits[0]["text"] == "TerminalAncla\nPegadoLinea"

        # Exercise the actual terminal key sequences and the encrypted
        # demo's media path, including a focus change and the manual mask.
        os.write(fd, b"\x1bOQ")  # F2
        expect(fd, "▀".encode())
        os.write(fd, b"\x1bOS")  # F4
        expect(fd, b"Volver")
        os.write(fd, b"\x1bOS")
        expect(fd, b"Clara")
        os.write(fd, b"\x1bOR")  # F3
        expect(fd, b"Visible sin foco")
        os.write(fd, b"\x1b[OBlurIgnored\r\x1b[I\x10")
        expect(fd, b"Ctrl+P para volver")
        os.write(fd, b"\x10")
        expect(fd, "▀".encode())
        assert not cli(base, "search", "BlurIgnored")["items"]
        check_photo_paste(fd, base)
        os.write(fd, b"\x1bOQ")
        expect(fd, b"ocultos")
        status = finish(pid, fd)
        pid = None
        assert os.WIFEXITED(status) and os.WEXITSTATUS(status) == 0
    finally:
        if pid:
            os.kill(pid, signal.SIGKILL)
            os.waitpid(pid, 0)
        os.close(fd)


if __name__ == "__main__":
    for mode in ("text", "sixel", "iterm"):
        with tempfile.TemporaryDirectory(prefix="wc-", dir="/tmp") as directory:
            os.environ["WHATSCLI_HOME"] = directory
            run([BINARY, "--demo", "--data-dir", directory], mode)
            assert not (Path(directory) / "demo" / "local.sock").exists()
            assert not (Path(directory) / "session.db").exists()
    print("OK · PTY, clipboard, mouse, paste, text, Sixel, iTerm2, full photos, zoom, focus, privacy and explicit send")
