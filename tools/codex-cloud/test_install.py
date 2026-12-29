import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import platform
import tempfile
import unittest
from unittest.mock import patch

import install


class InstallTests(unittest.TestCase):
    def setUp(self):
        old = os.umask(0o077)
        self.addCleanup(os.umask, old)
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = Path(tmp.name).resolve()
        self.src = self.home / "src"
        self.src.mkdir()
        self.target = self.home / ".entire-codex-bin/cloud-v1"
        files = ["entire-cloud", "entire", "entire-cloud-reader", "entire-cloud-import",
                 "capture.py", "LICENSE", "CODEX-LICENSE", "CODEX-NOTICE", "README.md"]
        for name in files:
            (self.src / name).write_bytes(b"fixture")
        self.manifest = dict(system=platform.system(), machine=platform.machine(),
                             sha256={f: hashlib.sha256(b"fixture").hexdigest() for f in files})

    def run_install(self):
        (self.src / "manifest.json").write_text(json.dumps(self.manifest))
        with patch.object(install, "__file__", str(self.src / "install")), \
                patch.object(Path, "home", return_value=self.home), contextlib.redirect_stdout(io.StringIO()):
            install.main()

    def test_private_bundle_preserves_existing_install(self):
        self.run_install()
        exe = self.target / "entire-cloud"
        self.assertEqual(exe.stat().st_mode & 0o777, 0o700)
        exe.write_text("keep")
        with self.assertRaisesRegex(SystemExit, "preserved"):
            self.run_install()
        self.assertEqual(exe.read_text(), "keep")

    def test_invalid_install_leaves_no_bundle(self):
        self.manifest["machine"] = "not-a-platform"
        with self.assertRaisesRegex(SystemExit, "platform"):
            self.run_install()
        self.manifest["machine"] = platform.machine()
        self.manifest["sha256"]["extra"] = "wrong"
        with self.assertRaisesRegex(SystemExit, "contents"):
            self.run_install()
        del self.manifest["sha256"]["extra"]
        binary = self.src / "entire"
        binary.write_text("broken")
        with self.assertRaisesRegex(SystemExit, "Damaged"):
            self.run_install()
        binary.unlink()
        binary.symlink_to(self.src / "LICENSE")
        with self.assertRaisesRegex(SystemExit, "regular"):
            self.run_install()
        self.assertFalse(self.target.exists())
