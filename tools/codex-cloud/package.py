"""Assemble the prebuilt tools and notices into a platform-specific preview."""
import argparse
import hashlib
import json
from pathlib import Path
import platform
import shutil
import tarfile
import tempfile

parser = argparse.ArgumentParser(description=__doc__)
parser.add_argument("bin", type=Path)
parser.add_argument("codex_source", type=Path)
parser.add_argument("output", type=Path)
args = parser.parse_args()
source = Path(__file__).resolve().parent
files = {
    "entire-cloud": source / "launcher.py",
    "capture.py": source / "capture.py",
    "README.md": source / "README.md",
    "LICENSE": source.parents[1] / "LICENSE",
    "CODEX-LICENSE": args.codex_source / "LICENSE",
    "CODEX-NOTICE": args.codex_source / "NOTICE",
}
for name in ("entire", "entire-cloud-import", "entire-cloud-reader"):
    files[name] = args.bin / name

with tempfile.TemporaryDirectory() as tmp:
    root = Path(tmp) / "EntireCloud"
    root.mkdir()
    hashes = {}
    for name, path in files.items():
        file = root / name
        shutil.copyfile(path, file)
        file.chmod(0o700 if name.startswith("entire") else 0o600)
        digest = hashlib.sha256()
        with file.open("rb") as stream:
            for block in iter(lambda: stream.read(1024 * 1024), b""):
                digest.update(block)
        hashes[name] = digest.hexdigest()
    shutil.copyfile(source / "install.py", root / "install")
    (root / "install").chmod(0o700)
    (root / "manifest.json").write_text(json.dumps(dict(
        system=platform.system(), machine=platform.machine(),
        codex="0.179.0 with Entire history, subscriptions and opt-in interactive Cloud creation",
        sha256=hashes), indent=2))
    with tarfile.open(args.output, "x:gz", compresslevel=3) as archive:
        archive.add(root, arcname=root.name)
