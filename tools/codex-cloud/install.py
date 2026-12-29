#!/usr/bin/python3 -I
"""Install the local preview without altering either Codex or the system CLI."""
import hashlib
import json
import os
from pathlib import Path
import platform
import shutil
import stat
import tempfile


def main():
    os.umask(0o077)
    src = Path(__file__).resolve().parent
    index = json.loads((src / "manifest.json").read_bytes())
    if (index["system"], index["machine"]) != (platform.system(), platform.machine()):
        raise SystemExit("This package is for a different platform")
    home = Path.home().resolve(strict=True)
    if any((p / ".git").exists() for p in (home, *home.parents)):
        raise SystemExit("Cannot install in a checkout")
    base = home / ".entire-codex-bin"
    base.mkdir(mode=0o700, exist_ok=True)
    info = base.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
        raise SystemExit("Unsafe installation directory")
    target = base / "cloud-v1"
    if os.path.lexists(target):
        raise SystemExit("Existing installation preserved")
    files = {"entire-cloud", "entire", "entire-cloud-reader", "entire-cloud-import",
             "capture.py", "LICENSE", "CODEX-LICENSE", "CODEX-NOTICE", "README.md"}
    if set(index["sha256"]) != files:
        raise SystemExit("Unexpected package contents")
    with tempfile.TemporaryDirectory(dir=base) as tmp:
        stage = Path(tmp) / "bundle"
        stage.mkdir(mode=0o700)
        for name in sorted(files):
            file = src / name
            if not stat.S_ISREG(file.lstat().st_mode):
                raise SystemExit("Expected regular package files")
            digest = hashlib.sha256()
            with file.open("rb") as stream, (stage / name).open("xb") as out:
                for block in iter(lambda: stream.read(1024 * 1024), b""):
                    digest.update(block)
                    out.write(block)
            if digest.hexdigest() != index["sha256"][name]:
                raise SystemExit("Damaged package")
            if name.startswith("entire"):
                (stage / name).chmod(0o700)
        shutil.copyfile(src / "manifest.json", stage / "manifest.json")
        stage.rename(target)
    print(target / "entire-cloud")


if __name__ == "__main__":
    main()
