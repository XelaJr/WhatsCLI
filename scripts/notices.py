"""Refresh the Go notices from the same multi-platform vendor tree shipped to users."""
import argparse
import re
import subprocess
import tempfile
from pathlib import Path

START = "<!-- BEGIN go notices -->"
END = "<!-- END go notices -->"
NOTICES = Path("THIRD_PARTY_NOTICES.md")


def text(path):
    data = path.read_text(encoding="utf-8").strip("\n")
    return "\n".join(line.rstrip() for line in data.splitlines())


def sqlcipher(vendor):
    # The driver's MIT license does not include SQLCipher's BSD notices.
    source = vendor / "github.com/omnilium/go-sqlcipher/sqlite3-binding.c"
    c = text(source)
    copyrights = sorted(set(re.findall(r"^\*\* (Copyright .*ZETETIC LLC)$", c, re.M)))
    terms = set(re.findall(r"^\*\* All rights reserved\.\n(?:\*\*.*\n)+(?=\*/)", c, re.M))
    if not copyrights or len(terms) != 1 or "ZETETIC LLC" not in next(iter(terms)):
        raise SystemExit("Revisa los avisos de SQLCipher en sqlite3-binding.c.")
    body = re.sub(r"^\*\* ?", "", terms.pop(), flags=re.M).rstrip()
    cipher = re.search(r"^#define CIPHER_VERSION_NUMBER (\S+)", c, re.M)[1]
    sqlite = re.search(r'^#define SQLITE_VERSION +"([^"]+)"', c, re.M)[1]
    return f"SQLCipher {cipher} · SQLite {sqlite}", "\n".join(copyrights + [body])


def generate(vendor):
    # go mod vendor considers all build constraints except the 'ignore' tag.
    modules = re.findall(r"^# (\S+) (v\S+)$", text(vendor / "modules.txt"), re.M)
    if not modules:
        raise SystemExit("No se encontraron módulos en vendor/modules.txt.")
    groups = {}
    goroot = Path(subprocess.check_output(["go", "env", "GOROOT"], text=True).strip())
    for name in ("LICENSE", "PATENTS"):
        groups.setdefault(text(goroot / name), []).append("Go · " + name)
    for module, version in modules:
        folder = vendor / module
        if not any(p.is_file() and p.name.upper().startswith("LICENSE") for p in folder.iterdir()):
            raise SystemExit(f"Falta la licencia de {module}.")
        for path in sorted(folder.rglob("*")):
            if path.is_file() and path.name.upper().startswith(
                ("LICENSE", "COPYING", "NOTICE", "COPYRIGHT", "PATENTS")
            ):
                label = f"{module} {version} · {path.relative_to(folder).as_posix()}"
                groups.setdefault(text(path), []).append(label)

    title, terms = sqlcipher(vendor)
    parts = [f"### {title}", f"```text\n{terms}\n```", "### Go y módulos de terceros"]
    for body, labels in groups.items():
        if not body:
            raise SystemExit(f"Aviso vacío en {labels[0]}.")
        title = ", ".join(labels)
        if len(labels) > 2:
            title = f"{labels[0]} y {len(labels) - 1} componentes más"
            body = "\n".join(labels) + "\n\n" + body
        parts.append(f"<details>\n<summary>{title}</summary>\n\n"
                     f"```text\n{body}\n```\n\n</details>")
    return "\n\n".join(parts)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="fallar si faltan avisos o han cambiado")
    parser.add_argument("--vendor", type=Path, help="reutilizar las fuentes preparadas para la publicación")
    args = parser.parse_args()
    current = NOTICES.read_text(encoding="utf-8")
    if current.count(START) != 1 or current.count(END) != 1 or current.index(END) < current.index(START):
        raise SystemExit("Faltan los delimitadores de los avisos de Go.")
    with tempfile.TemporaryDirectory() as tmp:
        vendor = args.vendor or Path(tmp) / "vendor"
        if not args.vendor:
            subprocess.run(["go", "mod", "vendor", "-o", vendor], check=True)
        updated = (current.split(START)[0] + START + "\n\n" + generate(vendor) +
                   "\n\n" + END + current.split(END)[1])
    if updated != current:
        if args.check:
            raise SystemExit("Ejecuta python3 scripts/notices.py y revisa los cambios de licencias.")
        NOTICES.write_bytes(updated.encode("utf-8"))


if __name__ == "__main__":
    main()
