import json
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import launcher

THREAD = "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa"


class InteractiveTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.folder = Path(tmp.name)
        self.args = SimpleNamespace(argv=["--cloud", "--env", "saved", "hello"], env="saved",
                                    repo=str(Path.cwd()), cloud_root="/workspace/a", codex=sys.executable,
                                    tui=True, checkpoints=True)

    def test_native_create_resume_and_hook_delivery(self):
        args = self.args
        target = self.rollout()
        responses = [subprocess.CompletedProcess([], 0, stdout=(THREAD + "\n").encode())]
        responses.extend([subprocess.CompletedProcess([], 0)] * 4)
        with patch.object(launcher, "repo_root", return_value=Path.cwd()), \
                patch.object(launcher.subprocess, "run", side_effect=responses) as run, \
                patch.object(launcher.capture, "refresh", return_value=target):
            launcher.dispatch(args)
            launcher.record(args, self.folder)
        calls = run.call_args_list
        self.assertEqual(calls[0].args[0][-1], "--entire-cloud-create")
        self.assertEqual(calls[0].kwargs["env"]["ENTIRE_CLOUD_ENV"], "saved")
        self.assertEqual(calls[1].args[0][1:], ["resume", "--cloud", THREAD, "hello"])
        self.assertEqual([c.args[0][-1] for c in calls[2:]], ["session-start", "user-prompt-submit", "stop"])
        self.assertEqual(json.loads(calls[3].kwargs["input"])["prompt"], "patch")
        self.assertEqual(json.loads(calls[4].kwargs["input"])["session_id"], THREAD)
        self.assertEqual(calls[4].kwargs["env"]["CODEX_HOME"], str(self.folder / THREAD))
        args.argv = ["resume", "--cloud", THREAD]
        (self.folder / THREAD / "sessions").mkdir()
        with patch.object(launcher, "storage", return_value=self.folder), \
                patch.object(launcher, "repo_root", return_value=Path.cwd()):
            launcher.dispatch(args)
        self.assertEqual(args.action, "resume")
        self.assertIsNone(args.prompt)

    def test_no_implicit_creation(self):
        for argv, enabled in [(["--cloud", "--env", "other"], True),
                              (["--cloud", "--env", "saved"], False),
                              (["--cloud", "--env", "saved", "--help"], True),
                              (["resume", "--cloud", THREAD], True)]:
            self.args.argv, self.args.tui = argv, enabled
            with patch.object(launcher.os, "execv", side_effect=SystemExit) as run, \
                    patch.object(launcher, "storage", return_value=None), self.assertRaises(SystemExit):
                launcher.dispatch(self.args)
            run.assert_called_once_with(sys.executable, [sys.executable, *argv])

    def test_failed_creation_never_starts_tui(self):
        self.args.action = "run"
        for code, output, error in [(1, b"", SystemExit), (0, b"malformed", ValueError)]:
            with patch.object(subprocess, "run", return_value=subprocess.CompletedProcess([], code, output)) as run, \
                    self.assertRaises(error):
                launcher.record(self.args, self.folder)
            run.assert_called_once()
            self.assertFalse(list(self.folder.iterdir()))

    def rollout(self, status="completed"):
        target = self.folder / "rollout"
        lines = [dict(type="session_meta", payload=dict(id=THREAD, originator="entire-codex-cloud-history-v1")),
                 dict(type="response_item", payload=dict(role="user", content=[dict(text="patch")])),
                 dict(type="response_item", payload=dict(type="function_call", arguments="touch other")),
                 dict(type="event_msg", payload=dict(type="item_completed",
                     item=dict(type="FileChange", changes={"file": {}}, status=status))),
                 dict(type="event_msg", payload=dict(type="task_complete", turn_id="one"))]
        target.write_text("".join(json.dumps(line) + "\n" for line in lines))
        return target

    def test_read_only_tail_does_not_replace_patch_prompt(self):
        target = self.rollout()
        with target.open("a") as f:
            f.write('{"type":"response_item","payload":{"role":"user","content":[{"text":"read"}]}}\n')
            f.write('{"type":"event_msg","payload":{"type":"task_complete","turn_id":"two"}}\n')
        with patch.object(subprocess, "run", return_value=subprocess.CompletedProcess([], 0)) as run:
            launcher.checkpoint_turn(self.folder, THREAD, target, 0)
            payload = json.loads(run.call_args_list[1].kwargs["input"])
            self.assertEqual((payload["turn_id"], payload["prompt"]), ("one", "patch"))
            run.reset_mock()
            launcher.checkpoint_turn(self.folder, THREAD, target, 1)
            target.write_text(target.read_text().split("\n", 1)[1])
            with self.assertRaisesRegex(SystemExit, "identity"):
                launcher.checkpoint_turn(self.folder, THREAD, target, 0)
            run.assert_not_called()

    def test_checkpoint_boundaries(self):
        with patch.object(subprocess, "run") as run:
            launcher.checkpoint_turn(self.folder, THREAD, self.rollout("failed"), 0)
            launcher.checkpoint_turn(self.folder, THREAD, self.rollout(), 1)
            with self.assertRaisesRegex(SystemExit, "identity"):
                launcher.checkpoint_turn(self.folder, "different", self.rollout(), 0)
            run.assert_not_called()
            run.return_value.returncode = 1
            with self.assertRaisesRegex(SystemExit, "session-start failed"):
                launcher.checkpoint_turn(self.folder, THREAD, self.rollout(), 0)
            run.assert_called_once()

    def test_checkpoint_consent_cannot_be_added_on_resume(self):
        args = self.args
        args.action, args.stream_json, args.checkpoints = "run", False, False
        launcher.bind(args, self.folder)
        args.action, args.checkpoints = "resume", True
        with self.assertRaisesRegex(SystemExit, "not enabled"):
            launcher.bind(args, self.folder)
