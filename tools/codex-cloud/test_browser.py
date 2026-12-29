import argparse
from contextlib import redirect_stdout
import io
import json
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import call, patch

import capture
import launcher


THREAD = "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa"
LINK = "https://chatgpt.com/local/" + THREAD


class BrowserTests(unittest.TestCase):
    def test_direct_links_only(self):
        self.assertEqual(launcher.watch_thread(THREAD), THREAD)
        self.assertEqual(launcher.watch_thread(LINK), THREAD)
        self.assertEqual(launcher.watch_thread(LINK.replace("/local/", "/c/")), THREAD)
        for value in (LINK + "/", LINK + "?x=y", LINK + LINK,"http://localhost:1234/callback?code=example", LINK + "?token=example",
                      LINK + "#fragment", LINK + "/more", LINK.replace("/local/", "/share/"),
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

        snapshots = iter((first, first, second, second))
        with redirect_stdout(output), patch.object(launcher.subprocess, "run") as create, \
                patch.object(capture.subprocess, "Popen") as popen, \
                patch.object(capture, "read_history", side_effect=history) as read, \
                patch.object(launcher, "checkpoint_turn") as checkpoint:
            create.return_value.returncode = 0
            create.return_value.stdout = THREAD.encode()
            # The second turn lands while offline, then arrives again as an event.
            streams = [io.BytesIO(data) for data in (
                b'ready\n"one"\n"one"\n', b'', b'ready\n"two"\n')]
            popen.return_value.__enter__.side_effect = [SimpleNamespace(stdout=stream, poll=lambda: 0)
                                                       for stream in streams]
            with patch.object(capture, "RECONNECT_DELAYS", (0, 0)), self.assertRaisesRegex(SystemExit, "subscription ended"):
                launcher.record(args, root)
        self.assertEqual(create.call_args.args[0][-1], "--entire-cloud-create")
        self.assertEqual(popen.call_args.kwargs["env"]["ENTIRE_CLOUD_THREAD"], THREAD)
        self.assertEqual(read.call_count, 4)
        self.assertEqual(output.getvalue(), LINK + "\n")
        self.assertEqual([c.args[-1] for c in checkpoint.call_args_list], [0, 1] if enabled else [])
        data = json.loads((root / THREAD / "last.json").read_bytes())
        self.assertEqual((data["thread"], data["turns"]), (THREAD, 2))

    def test_existing_watch_reads_immediately(self):
        args = SimpleNamespace(bin_dir=Path("/unused"), thread=THREAD)
        with patch.object(capture.subprocess, "Popen") as popen, patch.object(capture, "refresh") as refresh, \
                redirect_stdout(io.StringIO()):
            popen.return_value.__enter__.return_value.stdout = io.BytesIO(b"ready\n")
            with patch.object(capture, "RECONNECT_DELAYS", ()), self.assertRaisesRegex(SystemExit, "subscription ended"):
                capture.follow(args, "profile", "previous")
            refresh.assert_called_once_with(args, "profile", "previous")

    def test_reconnect_budget_and_continuity(self):
        args = SimpleNamespace(thread=THREAD)
        with patch.object(capture, "subscription") as subscription, patch.object(capture, "refresh") as refresh, \
                patch.object(capture.time, "sleep") as sleep, patch.object(capture.time, "monotonic", return_value=1), \
                redirect_stdout(io.StringIO()) as out:
            subscription.return_value.__enter__.side_effect = [io.BytesIO(b"ready\n") for _ in range(6)]
            refresh.side_effect = range(1, 7)
            with self.assertRaisesRegex(SystemExit, "exhausted"):
                capture.follow(args, "profile", 0)
            self.assertEqual(refresh.call_args_list, [call(args, "profile", i) for i in range(6)])
            self.assertEqual(sleep.call_args_list, [call(i) for i in (1, 2, 4, 8, 16)])
            self.assertEqual(out.getvalue(), "profile\n")

    def test_idle_expiry_resets_budget_and_history_mismatch_stops(self):
        args = SimpleNamespace(thread=THREAD)
        with patch.object(capture, "subscription") as subscription, patch.object(capture, "refresh") as refresh, \
                patch.object(capture.time, "sleep") as sleep, patch.object(capture, "RECONNECT_DELAYS", (1,)), \
                patch.object(capture.time, "monotonic", side_effect=[0, 2, 3, 143, 144]), redirect_stdout(io.StringIO()):
            subscription.return_value.__enter__.side_effect = [io.BytesIO(b"ready\n") for _ in range(3)]
            refresh.side_effect = ["first", "second", SystemExit("Earlier history changed")]
            with self.assertRaisesRegex(SystemExit, "history changed"):
                capture.follow(args, "profile", None)
            self.assertEqual(sleep.call_args_list, [call(1), call(1)])
            refresh.assert_called_with(args, "profile", "second")

    def test_disconnect_before_first_browser_turn(self):
        args = SimpleNamespace(thread=THREAD)
        with patch.object(capture, "subscription") as subscription, patch.object(capture, "refresh") as refresh, \
                patch.object(capture.time, "sleep"), patch.object(capture, "RECONNECT_DELAYS", (1,)):
            subscription.return_value.__enter__.side_effect = [io.BytesIO(b"ready\n"), io.BytesIO(b'ready\n"one"\n')]
            refresh.side_effect = [capture.SnapshotUnavailable(), "first"]
            links = []
            with self.assertRaisesRegex(SystemExit, "exhausted"):
                capture.follow(args, "profile", None, on_ready=lambda: links.append(LINK))
            self.assertEqual(links, [LINK])
            refresh.assert_called_with(args, "profile", None, "one")

    def test_in_flight_turn_on_reconnect_keeps_last_snapshot(self):
        args = SimpleNamespace(thread=THREAD)
        with patch.object(capture, "subscription") as subscription, patch.object(capture, "refresh") as refresh, \
                patch.object(capture.time, "sleep"), patch.object(capture, "RECONNECT_DELAYS", (1, 2)), \
                redirect_stdout(io.StringIO()):
            subscription.return_value.__enter__.side_effect = [io.BytesIO(b"ready\n") for _ in range(3)]
            refresh.side_effect = ["first", capture.SnapshotUnavailable(), "second"]
            with self.assertRaisesRegex(SystemExit, "exhausted"):
                capture.follow(args, "profile", None)
            self.assertEqual(refresh.call_args_list, [call(args, "profile", None),
                                                      call(args, "profile", "first"),
                                                      call(args, "profile", "first")])
