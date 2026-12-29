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

class RecordingTests(unittest.TestCase):
    def test_run_resume_status_and_interactive_guard(self):
        import os
        thread = "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa"
        events = [json.dumps(dict(type="thread.started", thread_id=thread)).encode(),
                  b'{"type":"turn.completed"}']
        first = (json.dumps({"payload": {"id": thread}, "timestamp": "2026-12-01T00:00:00Z"}) +
                 '\n{"payload":{"type":"task_complete","turn_id":"a"}}\n').encode()
        second = first + b'{"payload":{"type":"task_complete","turn_id":"b"}}\n'
        old = os.umask(0o077)
        self.addCleanup(os.umask, old)
        with tempfile.TemporaryDirectory() as tmp, patch.object(launcher.subprocess, "Popen") as popen, \
                patch.object(launcher.capture, "read_history") as history, \
                patch.object(launcher.capture.time, "sleep"):
            session = popen.return_value.__enter__.return_value
            session.stdout = events
            session.wait.return_value = 0
            args = SimpleNamespace(action="run", thread=None, cloud_root="/workspace/app", env=None,
                                   codex=launcher.sys.executable, follow=True)
            folder = Path(tmp)
            receipt = folder / thread / "last.json"
            history.return_value = first
            launcher.record(args, folder)
            self.assertEqual(args.thread, thread)
            self.assertEqual(json.loads(receipt.read_bytes())["turns"], 1)
            args.action = "resume"
            stamp = receipt.stat().st_mtime_ns
            with self.assertRaisesRegex(SystemExit, "Turn missing"):
                launcher.record(args, folder)
            self.assertEqual(receipt.stat().st_mtime_ns, stamp)
            history.return_value = second
            launcher.record(args, folder)
            self.assertEqual(json.loads(receipt.read_bytes())["turns"], 2)
            result = io.StringIO()
            with patch.object(launcher.sys, "argv", ["entire-cloud", "status", thread]), \
                    patch.object(launcher, "storage", return_value=folder), \
                    patch.object(launcher, "repo_root", return_value=Path.cwd()), redirect_stdout(result):
                launcher.main()
            self.assertEqual(json.loads(result.getvalue())["turns"], 2)
            args.action = "attach"
            with patch.object(launcher.sys.stdin, "isatty", return_value=False), \
                    self.assertRaisesRegex(SystemExit, "interactive"):
                launcher.record(args, folder)


if __name__ == "__main__":
    unittest.main()
