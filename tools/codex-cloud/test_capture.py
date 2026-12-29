import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import capture


class CaptureTest(unittest.TestCase):
    def test_previous_rejects_redirected_history(self):
        with tempfile.TemporaryDirectory() as tmp:
            profile = Path(tmp) / "profile"
            sessions = profile / "sessions"
            rollout = sessions / "2026/01/01/rollout-2026-01-01-t.jsonl"
            rollout.parent.mkdir(parents=True)
            rollout.touch()
            self.assertEqual(capture.previous(profile, "t"), rollout)

            alias = Path(tmp) / "alias"
            alias.symlink_to(profile, target_is_directory=True)
            with self.assertRaisesRegex(SystemExit, "Unsafe previous profile path"):
                capture.previous(alias, "t")

            outside = sessions.rename(Path(tmp) / "outside")
            sessions.symlink_to(outside, target_is_directory=True)
            with self.assertRaisesRegex(SystemExit, "Unsafe previous profile path"):
                capture.previous(profile, "t")

    def test_replay_and_resume(self):
        with tempfile.TemporaryDirectory() as tmp:
            profile = Path(tmp)
            first = b'{"timestamp":"2026-01-01T00:00:00Z","payload":{"id":"t"}}\n'
            second = first + b'{"payload":{"type":"task_complete","turn_id":"b"}}\n'
            target = capture.publish(profile, "t", first, None)
            self.assertEqual(capture.publish(profile, "t", first, target), target)
            with patch.object(capture, "read_history", side_effect=[first, capture.SnapshotUnavailable(), second]), \
                    patch.object(capture.time, "sleep"):
                capture.refresh(SimpleNamespace(thread="t", follow=True), profile, target, "b")
            self.assertEqual(target.read_bytes(), second)
            self.assertEqual(target.stat().st_mode & 0o777, 0o600)
            for bad in (first, first.replace(b'"t"', b'"wrong"')):
                with self.assertRaises(SystemExit):
                    capture.publish(profile, "t", bad, target)
            self.assertEqual(target.read_bytes(), second)

    def test_missing_turn_does_not_publish(self):
        data = json.dumps({"payload": {"type": "task_complete", "turn_id": "other"}}).encode()
        with patch.object(capture, "read_history", return_value=data), \
                patch.object(capture.time, "sleep"), patch.object(capture, "publish") as publish:
            with self.assertRaises(SystemExit):
                capture.refresh(SimpleNamespace(thread="t", follow=True), None, None, "wanted")
            publish.assert_not_called()


if __name__ == "__main__":
    unittest.main()
