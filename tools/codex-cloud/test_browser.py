import argparse
from contextlib import redirect_stdout
import io
import json
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import patch

import capture
import launcher


THREAD = "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa"
LINK = "https://chatgpt.com/c/" + THREAD


class BrowserTests(unittest.TestCase):
    def test_direct_links_only(self):
        self.assertEqual(launcher.watch_thread(THREAD), THREAD)
        self.assertEqual(launcher.watch_thread(LINK), THREAD)
        for value in ("http://localhost:1234/callback?code=example", LINK + "?token=example",
                      LINK + "#fragment", LINK + "/more", LINK.replace("/c/", "/share/"),
                      LINK.replace("chatgpt.com", "chatgpt.com.example.org"),
                      LINK.replace("https:", "http:"), LINK.upper(), " " + LINK):
            with self.subTest(value=value), self.assertRaises(argparse.ArgumentTypeError) as raised:
                launcher.watch_thread(value)
            self.assertNotIn("example", str(raised.exception))

    def test_subscription_failure_never_displays_link(self):
        args = SimpleNamespace(bin_dir=Path("/unused"), thread=THREAD)
        with patch.object(capture.subprocess, "Popen") as popen, patch.object(capture, "refresh") as refresh:
            watcher = popen.return_value.__enter__.return_value
            watcher.stdout = io.BytesIO(b"closed\n")
            watcher.poll.return_value = None
            with self.assertRaisesRegex(SystemExit, "unavailable"):
                capture.follow(args, None, None, on_ready=lambda: self.fail("premature link"))
            watcher.terminate.assert_called_once()
            refresh.assert_not_called()

    def test_browser_rejects_reused_profile_before_subscription(self):
        args = SimpleNamespace(action="browser", env="saved", cloud_root="/workspace/app")
        with tempfile.TemporaryDirectory() as directory, patch.object(launcher.subprocess, "run") as create, \
                patch.object(capture, "follow") as follow:
            root = Path(directory)
            (root / THREAD).mkdir(mode=0o700)
            create.return_value.returncode = 0
            create.return_value.stdout = THREAD.encode()
            with self.assertRaisesRegex(SystemExit, "fresh browser thread"):
                launcher.record(args, root)
            follow.assert_not_called()
            self.assertEqual(list((root / THREAD).iterdir()), [])

    def test_fresh_thread_and_duplicate_events(self):
        for enabled in (False, True):
            with self.subTest(checkpoints=enabled), tempfile.TemporaryDirectory() as directory:
                self.exercise(Path(directory), enabled)

    def exercise(self, root, enabled):
        args = SimpleNamespace(action="browser", env="saved", cloud_root="/workspace/app",
                               bin_dir=root, checkpoints=enabled, follow=True)
        first = (json.dumps({"timestamp": "2026-01-01T00:00:00Z", "payload": {"id": THREAD}}) +
                 '\n{"payload":{"type":"task_complete","turn_id":"one"}}\n').encode()
        second = first + b'{"payload":{"type":"task_complete","turn_id":"two"}}\n'
        output = io.StringIO()

        def history(_):
            self.assertEqual(output.getvalue(), LINK + "\n")
            return next(snapshots)

        snapshots = iter((first, first, second))
        with redirect_stdout(output), patch.object(launcher.subprocess, "run") as create, \
                patch.object(capture.subprocess, "Popen") as popen, \
                patch.object(capture, "read_history", side_effect=history) as read, \
                patch.object(launcher, "checkpoint_turn") as checkpoint:
            create.return_value.returncode = 0
            create.return_value.stdout = THREAD.encode()
            watcher = popen.return_value.__enter__.return_value
            watcher.stdout = io.BytesIO(b'ready\n"one"\n"one"\n"two"\n')
            with self.assertRaisesRegex(SystemExit, "subscription ended"):
                launcher.record(args, root)
        self.assertEqual(create.call_args.args[0][-1], "--entire-cloud-create")
        self.assertEqual(popen.call_args.kwargs["env"]["ENTIRE_CLOUD_THREAD"], THREAD)
        self.assertEqual(read.call_count, 3)
        self.assertEqual([c.args[-1] for c in checkpoint.call_args_list], [0, 1] if enabled else [])
        data = json.loads((root / THREAD / "last.json").read_bytes())
        self.assertEqual((data["thread"], data["turns"]), (THREAD, 2))

    def test_existing_watch_reads_immediately(self):
        args = SimpleNamespace(bin_dir=Path("/unused"), thread=THREAD)
        with patch.object(capture.subprocess, "Popen") as popen, patch.object(capture, "refresh") as refresh, \
                redirect_stdout(io.StringIO()):
            popen.return_value.__enter__.return_value.stdout = io.BytesIO(b"ready\n")
            with self.assertRaisesRegex(SystemExit, "subscription ended"):
                capture.follow(args, "profile", "previous")
            refresh.assert_called_once_with(args, "profile", "previous")
