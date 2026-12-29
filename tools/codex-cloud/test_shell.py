import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stdout
from types import SimpleNamespace
from unittest.mock import patch

import launcher


THREAD = "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa"


class ShellTests(unittest.TestCase):
    def test_selection(self):
        prefix = ["exec", "--cloud"]
        self.assertEqual(launcher.selection(prefix + ["--json", "--env", "saved", "-"], "saved"),
                         ("run", None, True, "-"))
        self.assertEqual(launcher.selection(prefix + ["resume", THREAD, "go"], "saved"),
                         ("resume", THREAD, False, "go"))
        for tail in ([], ["--env", "other", "go"], ["resume", "--last", "go"],
                     ["resume", THREAD, "--help"], ["--env", "saved", "go", "--env", "other"]):
            with self.subTest(tail=tail):
                self.assertIsNone(launcher.selection(prefix + tail, "saved"))

    def test_shell_quotes_arguments(self):
        with tempfile.TemporaryDirectory() as tmp:
            directory = Path(tmp) / "with ' space"
            directory.mkdir()
            binary = directory / "entire-cloud"
            binary.write_text('#!/bin/sh\nprintf "%s\\n" "$@"\n')
            binary.chmod(0o700)
            args = SimpleNamespace(codex=sys.executable, env="$(echo wrong); *", cloud_root="/workspace/a b")
            out = io.StringIO()
            with patch.object(launcher, "BIN", directory), redirect_stdout(out):
                launcher.shell(args)
            result = subprocess.run(["/bin/sh", "-c", out.getvalue() + 'codex exec --cloud "$1"', "test", "a b"],
                                    text=True, capture_output=True, check=True)
            self.assertEqual(result.stdout.splitlines(), ["dispatch", sys.executable, str(Path.cwd()),
                                                         args.env, args.cloud_root, "exec", "--cloud", "a b"])

    def test_dispatch_records_environment_and_rechecks_under_lock(self):
        args = SimpleNamespace(argv=["exec", "--cloud", "--env", "saved", "-"],
                               env="saved", repo=str(Path.cwd()), cloud_root="/workspace/a")
        with tempfile.TemporaryDirectory() as tmp, patch.object(launcher, "repo_root", return_value=Path.cwd()), \
                patch.object(launcher, "launch", side_effect=lambda opts: setattr(opts, "thread", THREAD)), \
                patch.object(launcher.capture, "refresh") as refresh, \
                patch.object(launcher, "counts", return_value={"turns": 1}):
            folder = Path(tmp)
            launcher.dispatch(args)
            launcher.record(args, folder)
            binding = json.loads((folder / THREAD / "binding.json").read_bytes())
            self.assertEqual(binding, dict(repo=args.repo, root=args.cloud_root, environment="saved"))
            args.action = "resume"
            args.env = "different"
            with self.assertRaisesRegex(SystemExit, "another Cloud environment"):
                launcher.record(args, folder)
            refresh.assert_called_once()

    def test_resume_requires_saved_binding(self):
        original = ["exec", "--cloud", "resume", THREAD, "-"]
        args = SimpleNamespace(argv=original, env="saved", repo=str(Path.cwd()),
                               cloud_root="/workspace/a", codex="/usr/bin/codex")
        with tempfile.TemporaryDirectory() as tmp, patch.object(launcher, "storage", return_value=Path(tmp)), \
                patch.object(launcher, "repo_root", return_value=Path.cwd()), \
                patch.object(os, "execv", side_effect=SystemExit) as passthrough:
            profile = Path(tmp) / THREAD
            profile.mkdir(mode=0o700)
            (profile / "sessions").mkdir()
            binding = profile / "binding.json"
            valid = dict(repo=args.repo, root=args.cloud_root, environment=args.env)
            for field in valid:
                binding.write_text(json.dumps({**valid, field: "different"}))
                with self.assertRaises(SystemExit):
                    launcher.dispatch(args)
                passthrough.assert_called_with(args.codex, [args.codex, *original])
            binding.write_text(json.dumps(valid))
            passthrough.reset_mock()
            launcher.dispatch(args)
            passthrough.assert_not_called()
            self.assertEqual(args.thread, THREAD)
            args.repo = "/other"
            with self.assertRaises(SystemExit):
                launcher.dispatch(args)

    def test_json_output_and_exit_status(self):
        args = SimpleNamespace(action="run", thread=None, codex=sys.executable, env="saved",
                               stream_json=True, prompt="hello")
        events = [json.dumps(dict(type="thread.started", thread_id=THREAD)).encode() + b"\n",
                  b'{"type":"turn.completed"}\n']
        with patch.object(launcher.subprocess, "Popen") as popen, patch.object(sys, "stdout") as out:
            proc = popen.return_value.__enter__.return_value
            proc.stdout = events
            proc.wait.return_value = 0
            launcher.launch(args)
            self.assertEqual([call.args[0] for call in out.buffer.write.call_args_list], events)
            self.assertEqual(popen.call_args.args[0][-1], "hello")
            proc.wait.return_value = 17
            with self.assertRaises(SystemExit) as failure:
                launcher.launch(args)
            self.assertEqual(failure.exception.code, 17)
