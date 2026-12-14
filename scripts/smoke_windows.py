"""Exercise the compiled Windows CLI in a real ConPTY. Python 3, no account."""

from contextlib import contextmanager, ExitStack
import ctypes as c
from ctypes import wintypes as w
import os
from pathlib import Path
import queue
import re
import subprocess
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
    def __init__(self, process, writer, reader):
        self.process, self.writer = process, writer
        self.chunks = queue.Queue()
        self.pending = b""

        # ConPTY can write a final frame during close. Always drain concurrently.
        def drain():
            try:
                while data := os.read(reader, 65536):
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

    def paste(self, text):
        # Windows Terminal turns each clipboard line break into a single
        # carriage return before writing bracketed paste to ConPTY. Raw CRLF
        # on this pipe would instead simulate pressing Enter twice.
        payload = text.replace("\r\n", "\r").replace("\n", "\r")
        self.send("\x1b[200~" + payload + "\x1b[201~")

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
                raise TimeoutError(f"ConPTY did not display {marker!r}") from None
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
def console(args):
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
            result = kernel.CreatePseudoConsole(
                110 | (36 << 16), msvcrt.get_osfhandle(source), msvcrt.get_osfhandle(sink), 0, c.byref(pty),
            )
            if result:
                raise OSError(f"CreatePseudoConsole failed: {result:#x}")
            cleanup.callback(kernel.ClosePseudoConsole, pty)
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
            command = c.create_unicode_buffer(subprocess.list2cmdline([str(a) for a in args]))
            checked(kernel.CreateProcessW(str(BINARY), command, None, None, False, 0x80000,
                                          None, None, c.byref(si), c.byref(proc)))
            kernel.CloseHandle(proc.thread)
            cleanup.callback(kernel.CloseHandle, proc.process)
        finally:
            os.close(source)
            os.close(sink)
        terminal = Terminal(proc.process, writer, reader)
        try:
            yield terminal
        finally:
            if kernel.WaitForSingleObject(proc.process, 0) != 0:
                kernel.TerminateProcess(proc.process, 1)
                kernel.WaitForSingleObject(proc.process, 5000)
    terminal.thread.join(timeout=5)


def run(directory):
    base = [BINARY, "--demo", "--data-dir", directory]
    with console([*base, "--share-send"]) as term:
        term.expect("Clara")
        term.send("\r")
        term.expect("Enviar")
        term.paste("TerminalAncla\r\nCafé ñ\r\n\r\nPegadoLinea")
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


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="wc-") as directory:
        os.environ["WHATSCLI_HOME"] = os.environ["TMP"] = os.environ["TEMP"] = directory
        run(directory)
    print("OK - ConPTY, paste, screen privacy, explicit send, hidden input and Ctrl+C")
