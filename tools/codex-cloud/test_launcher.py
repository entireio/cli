from contextlib import redirect_stdout
import io
import json
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import patch

import launcher


class LauncherTests(unittest.TestCase):
    def test_binding_and_exclusive_writer(self):
        with tempfile.TemporaryDirectory() as tmp:
            profile = Path(tmp)
            args = SimpleNamespace(action="sync", cloud_root="/workspace/test")
            launcher.bind(args, profile)
            args.cloud_root = None
            launcher.bind(args, profile)
            self.assertEqual(args.cloud_root, "/workspace/test")
            args.cloud_root = "/workspace/other"
            with self.assertRaises(SystemExit):
                launcher.bind(args, profile)
            with launcher.locked(profile), self.assertRaises(SystemExit), launcher.locked(profile):
                self.fail("second writer acquired the lock")

    def test_receipt_contains_no_transcript(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            file = root / "rollout"
            file.write_text('{"payload":{"type":"task_complete","text":"do not include"}}\n')
            launcher.receipt(root, "thread", file)
            data = (root / "last.json").read_text()
            self.assertNotIn("do not include", data)
            self.assertEqual(json.loads(data)["turns"], 1)

    def test_wrong_thread_cannot_be_imported(self):
        args = SimpleNamespace(action="resume", thread="aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa",
                               codex=launcher.sys.executable)
        with patch.object(launcher.subprocess, "Popen") as popen, redirect_stdout(io.StringIO()):
            proc = popen.return_value.__enter__.return_value
            proc.stdout = [b'{"type":"thread.started","thread_id":"bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb"}']
            with self.assertRaisesRegex(SystemExit, "Unexpected Cloud thread"):
                launcher.launch(args)

    def test_private_store_rejects_symlinks(self):
        with tempfile.TemporaryDirectory() as tmp:
            link = Path(tmp) / "folder"
            link.symlink_to(tmp)
            with self.assertRaises(SystemExit):
                launcher.private(link)
