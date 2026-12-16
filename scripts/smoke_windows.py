"""Exercise the compiled Windows CLI in a real ConPTY. Python 3, no account."""

from contextlib import contextmanager, ExitStack
import ctypes as c
from ctypes import wintypes as w
import os
from pathlib import Path
import queue
import re
import subprocess
import sys
import tempfile
import threading
import time

from smoke import BINARY, ID, cli


class StartupInfoEx(c.Structure):
    _fields_ = [
        ("cb", w.DWORD), ("reserved", w.LPWSTR), ("desktop", w.LPWSTR), ("title", w.LPWSTR),
        ("position_size_chars_fill", w.DWORD * 7), ("flags", w.DWORD),
        ("show", w.WORD), ("reserved_size", w.WORD), ("reserved_ptr", w.LPVOID),
        ("stdin", w.HANDLE), ("stdout", w.HANDLE), ("stderr", w.HANDLE),
        ("attributes", w.LPVOID),
    ]


class ProcessInfo(c.Structure):
    _fields_ = [("process", w.HANDLE), ("thread", w.HANDLE), ("pid", w.DWORD), ("tid", w.DWORD)]


kernel = c.WinDLL("kernel32", use_last_error=True)
kernel.CreatePseudoConsole.argtypes = [w.DWORD, w.HANDLE, w.HANDLE, w.DWORD, c.POINTER(w.HANDLE)]
kernel.ClosePseudoConsole.argtypes = [w.HANDLE]
kernel.InitializeProcThreadAttributeList.argtypes = [w.LPVOID, w.DWORD, w.DWORD, c.POINTER(c.c_size_t)]
kernel.UpdateProcThreadAttribute.argtypes = [
    w.LPVOID, w.DWORD, c.c_size_t, w.LPVOID, c.c_size_t, w.LPVOID, w.LPVOID,
]
kernel.DeleteProcThreadAttributeList.argtypes = [w.LPVOID]
kernel.CreateProcessW.argtypes = [
    w.LPCWSTR, w.LPWSTR, w.LPVOID, w.LPVOID, w.BOOL, w.DWORD, w.LPVOID, w.LPCWSTR,
    c.POINTER(StartupInfoEx), c.POINTER(ProcessInfo),
]
kernel.WaitForSingleObject.argtypes = [w.HANDLE, w.DWORD]
kernel.GetExitCodeProcess.argtypes = [w.HANDLE, c.POINTER(w.DWORD)]
kernel.CloseHandle.argtypes = [w.HANDLE]
kernel.TerminateProcess.argtypes = [w.HANDLE, w.UINT]


def checked(result):
    if not result:
        raise c.WinError(c.get_last_error())


class Terminal:
    def __init__(self, process, writer, reader, graphics):
        self.process, self.writer = process, writer
        self.chunks = queue.Queue()
        self.pending = b""
        self.sixel = threading.Event()

        # ConPTY can write a final frame during close. Always drain concurrently.
        def drain():
            tail = b""
            try:
                while data := os.read(reader, 65536):
                    if graphics:
                        # Modern ConPTY negotiates DA1 with the frontend as
                        # soon as it starts, before the shell or app is ready.
                        buf = tail + data
                        for query in re.finditer(rb"\x1b\[(0?c|16t|14t)", buf):
                            if query.end() > len(tail):
                                self.send({
                                    b"16t": "\x1b[6;20;10t",
                                    b"14t": "\x1b[4;720;1100t",
                                }.get(query[1], "\x1b[?61;4;6;7;14;21;22;23;24;28;32;42c"))
                        if re.search(rb"\x1bP[0-9;]*q", buf):
                            self.sixel.set()
                        tail = buf[-32:]
                    self.chunks.put(data)
            except OSError:
                pass
            finally:
                self.chunks.put(None)

        self.thread = threading.Thread(target=drain, daemon=True)
        self.thread.start()

    def send(self, data):
        raw = data.encode("utf-8")
        assert os.write(self.writer, raw) == len(raw)

    def expect(self, marker, forbidden=None):
        until = time.monotonic() + 10
        while True:
            text = re.sub(rb"\x1b\[[0-?]*[ -/]*[@-~]", b"", self.pending)
            if forbidden is not None and forbidden.encode() in text:
                raise AssertionError("Hidden input was echoed")
            if marker.encode() in text:
                self.pending = b""
                return
            try:
                data = self.chunks.get(timeout=max(0, until - time.monotonic()))
            except queue.Empty:
                states = [s for s in ("Texto", "Detalle", "xeles", "Mover", "Ajust", "Ampliar", "Volver", "Cargando")
                          if s.encode() in text]
                raise TimeoutError(f"ConPTY did not display {marker!r}, saw {states} in {len(text)} bytes") from None
            if data is None:
                raise RuntimeError(f"Process exited before displaying {marker!r}")
            self.pending = self.pending[-65536:] + data

    def wait(self, expected):
        if kernel.WaitForSingleObject(self.process, 10000) != 0:
            raise TimeoutError("WhatsCLI did not exit after Ctrl+C")
        code = w.DWORD()
        checked(kernel.GetExitCodeProcess(self.process, c.byref(code)))
        assert code.value == expected, (code.value, expected)


@contextmanager
def console(args, modern=None):
    import msvcrt

    with ExitStack() as cleanup:
        source, writer = os.pipe()
        reader, sink = os.pipe()
        cleanup.callback(os.close, writer)
        cleanup.callback(os.close, reader)
        pty = w.HANDLE()
        proc = ProcessInfo()
        try:
            # COORD is two packed int16 fields. ConPTY requires synchronous handles.
            create, close = kernel.CreatePseudoConsole, kernel.ClosePseudoConsole
            if modern:
                create, close = modern.ConptyCreatePseudoConsole, modern.ConptyClosePseudoConsole
                create.argtypes, close.argtypes = kernel.CreatePseudoConsole.argtypes, kernel.ClosePseudoConsole.argtypes
                close.restype = None
            result = create(
                110 | (36 << 16), msvcrt.get_osfhandle(source), msvcrt.get_osfhandle(sink), 0, c.byref(pty),
            )
            if result:
                raise OSError(f"CreatePseudoConsole failed: {result:#x}")
            cleanup.callback(close, pty)
            size = c.c_size_t()
            kernel.InitializeProcThreadAttributeList(None, 1, 0, c.byref(size))
            attributes = c.create_string_buffer(size.value)
            checked(kernel.InitializeProcThreadAttributeList(attributes, 1, 0, c.byref(size)))
            cleanup.callback(kernel.DeleteProcThreadAttributeList, attributes)
            checked(kernel.UpdateProcThreadAttribute(attributes, 0, 0x00020016, pty, c.sizeof(pty), None, None))
            # STARTF_USESTDHANDLES with null handles prevents an automation
            # runner's redirected stdout from overriding the pseudoconsole.
            # https://github.com/microsoft/terminal/issues/11276
            si = StartupInfoEx(cb=c.sizeof(StartupInfoEx), flags=subprocess.STARTF_USESTDHANDLES,
                               attributes=c.addressof(attributes))
            if Path(args[0]).name.lower() == "cmd.exe":
                # With /s /c, CMD removes the first and last double quote.
                line = subprocess.list2cmdline(args[:-1]) + ' "' + args[-1] + '"'
            else:
                line = subprocess.list2cmdline(args)
            command = c.create_unicode_buffer(line)
            checked(kernel.CreateProcessW(str(args[0]), command, None, None, False, 0x80000,
                                          None, None, c.byref(si), c.byref(proc)))
            kernel.CloseHandle(proc.thread)
            cleanup.callback(kernel.CloseHandle, proc.process)
        finally:
            os.close(source)
            os.close(sink)
        terminal = Terminal(proc.process, writer, reader, modern is not None)
        try:
            yield terminal
        finally:
            if kernel.WaitForSingleObject(proc.process, 0) != 0:
                # The child may be running under a shell. Let it release
                # its demo lock before terminating an unresponsive shell.
                try:
                    terminal.send("\x03")
                except OSError:
                    pass
                if kernel.WaitForSingleObject(proc.process, 3000) != 0:
                    kernel.TerminateProcess(proc.process, 1)
                    kernel.WaitForSingleObject(proc.process, 5000)
    terminal.thread.join(timeout=5)


def run(directory):
    base = [BINARY, "--demo", "--data-dir", directory]
    os.environ["WHATSCLI_GRAPHICS"] = "text"
    with console([*base, "--share-send"]) as term:
        term.expect("Clara")
        term.send("\r")
        term.expect("Enviar")
        # Select a draft before pasting. Keep the desktop clipboard untouched.
        term.send("BorradorTemporal\x01")
        term.expect("Copiar")
        # Exercise raw CRLF as well as two intentional line breaks.
        term.send("\x1b[200~TerminalAncla\r\nCafé ñ\r\rPegadoLinea\x1b[201~")
        term.expect("PegadoLinea")
        assert not cli(base, "search", "TerminalAncla")["items"]
        term.send("\x10")
        term.expect("volver")
        term.send("omitido\r\x10")
        term.expect("PegadoLinea")
        assert not cli(base, "search", "TerminalAncla")["items"]
        term.send("\r")
        until = time.monotonic() + 10
        while True:
            hits = cli(base, "search", "TerminalAncla")["items"]
            if hits and hits[0]["status"] == "sent":
                break
            if time.monotonic() >= until:
                raise TimeoutError("Demo send was not recorded")
        assert len(hits) == 1 and hits[0]["chat_id"] == ID
        assert hits[0]["text"] == "TerminalAncla\nCafé ñ\n\nPegadoLinea", hits[0]["text"]
        term.send("\x1bOQ")  # F2
        term.expect("Ampliar")
        term.send("\x1bOS")  # F4, including the original file in a text-only console
        term.expect("1263")
        term.send("\x1bOS")
        term.expect("Clara")
        term.send("\x1bOR")  # F3
        term.expect("Visible sin foco")
        term.send("\x1bOQ")
        term.expect("ocultos")
        term.send("\x03")
        term.wait(0)
    assert not (Path(directory) / "demo" / ".whatscli.lock").exists()

    # Cancel before confirming the synthetic phrase. No network or saved key.
    profile = Path(directory) / "prueba separada ñ"
    with console([BINARY, "--data-dir", profile, "--passphrase"]) as term:
        term.expect("Nueva frase")
        term.send("NoEchoForTest1234\r")
        term.expect("Repite la frase", forbidden="NoEchoForTest1234")
        term.send("\x03")
        term.wait(130)
    assert not list(profile.iterdir())


def shell_photos(modern=None):
    # The inbox console on older Windows versions filters Sixel. Exercise
    # text there and verify real graphics output with Microsoft's new host.
    # Disable the separate local window, tested by smoke_window.py.
    mode = "auto" if modern else "text"
    os.environ.update(WHATSCLI_GRAPHICS=mode, WHATSCLI_TEST_EXE=str(BINARY),
                      SSH_TTY="conpty-smoke", WT_SESSION="test")
    for key in ("NO_COLOR", "TERM", "TERM_PROGRAM", "KONSOLE_VERSION", "TMUX", "STY"):
        os.environ.pop(key, None)
    system = Path(os.environ["SystemRoot"]) / "System32"
    shells = [
        [system / "cmd.exe", "/d", "/s", "/c", '"%WHATSCLI_TEST_EXE%" --demo --data-dir "%WHATSCLI_HOME%"'],
        [system / "WindowsPowerShell" / "v1.0" / "powershell.exe", "-NoProfile", "-NonInteractive",
         "-Command", "& $env:WHATSCLI_TEST_EXE --demo --data-dir $env:WHATSCLI_HOME"],
    ]
    for args in shells:
        print(f"Testing photos with {args[0].name} ({mode})", flush=True)
        with console(args, modern) as term:
            term.expect("Clara")
            term.send("\r")
            term.expect("Enviar")
            term.send("\x1bOQ")
            term.expect("Ampliar")
            if modern and not term.sixel.wait(10):
                raise TimeoutError("No inline Sixel image reached the frontend")
            term.send("\x1bOS")
            term.expect("Ajustada" if modern else "Texto")
            term.send("1")
            term.expect("Mover" if modern else "xeles")
            term.send("\x10")
            term.expect("volver")
            term.send("\x03")
            term.wait(0)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="wc-") as directory:
        os.environ["WHATSCLI_HOME"] = os.environ["TMP"] = os.environ["TEMP"] = directory
        run(directory)
        if len(sys.argv) > 2:
            shell_photos(c.WinDLL(str(Path(sys.argv[2]).resolve()), use_last_error=True))
        shell_photos()
    print("OK - CMD, PowerShell, ConPTY, selection, paste, full photos, zoom, privacy, send, hidden input and Ctrl+C")
