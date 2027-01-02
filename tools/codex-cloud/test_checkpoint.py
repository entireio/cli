"""Exercise the real Codex hook parser and commit hooks in an isolated checkout."""
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import launcher


@unittest.skipUnless(os.environ.get("ENTIRE_CLOUD_TEST_BIN"), "CI supplies the freshly built CLI")
class CheckpointTests(unittest.TestCase):
    def test_only_matching_local_commit_is_checkpointed(self):
        binary = Path(os.environ["ENTIRE_CLOUD_TEST_BIN"])
        self.assertTrue(binary.is_absolute() and binary.is_file())
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            repo = root / "repo"
            repo.mkdir()
            home = root / "home"
            home.mkdir()
            env = dict(HOME=str(home), PATH=str(binary.parent) + os.pathsep + os.environ["PATH"],
                       CODEX_HOME=str(root / "codex"), ENTIRE_CONFIG_DIR=str(root / "config"),
                       XDG_CACHE_HOME=str(root / "cache"), ENTIRE_DATA_DIR=str(root / "data"),
                       ENTIRE_TOKEN_STORE="file", ENTIRE_TOKEN_STORE_PATH=str(root / "tokens"),
                       ENTIRE_TEST_AUTH_STORE_FILE=str(root / "auth"), ENTIRE_TELEMETRY_OPTOUT="1",
                       GIT_CONFIG_NOSYSTEM="1", GIT_TERMINAL_PROMPT="0")
            old = Path.cwd()
            try:
                os.chdir(repo)
                with patch.dict(os.environ, env, clear=True), patch.object(launcher, "BIN", binary.parent):
                    self.exercise(root, repo)
            finally:
                os.chdir(old)

    def exercise(self, root, repo):
        def run(*args):
            return subprocess.run(args, check=True, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                  text=True, timeout=60).stdout.strip()

        run("git", "init", "-q", "-b", "main")
        run("git", "config", "user.email", "test@example.invalid")
        run("git", "config", "user.name", "Test")
        (repo / "other.txt").write_text("original\n")
        run("git", "add", "other.txt")
        run("git", "commit", "-qm", "base")
        run(launcher.BIN / "entire", "enable", "--agent", "codex", "--local", "--skip-push-sessions",
            "--skip-initial-commit", "--absolute-git-hook-path", "--yes")
        thread = "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa"
        turn = "bbbbbbbb-bbbb-4bbb-abbb-bbbbbbbbbbbb"
        profile = root / thread
        target = profile / "sessions/2026/01/01" / f"rollout-2026-01-01T00-00-00-{thread}.jsonl"
        target.parent.mkdir(parents=True)
        items = [("session_meta", dict(id=thread, originator="entire-codex-cloud-history-v1")),
                 ("event_msg", dict(type="task_started", turn_id=turn)),
                 ("response_item", dict(type="message", role="user", turn_id=turn,
                                        content=[dict(type="input_text", text="Add file")])),
                 ("event_msg", dict(type="item_completed", turn_id=turn, item=dict(
                     type="FileChange", status="completed", changes={"added.txt": {"type": "add", "diff": "hi\n"}}))),
                 ("event_msg", dict(type="task_complete", turn_id=turn))]
        target.write_text("".join(json.dumps(dict(timestamp="2026-01-01T00:00:00Z", type=kind,
                                                  payload=value)) + "\n" for kind, value in items))
        (repo / "other.txt").write_text("hi\n")
        launcher.checkpoint_turn(profile, thread, target, 0)
        for name in ("other.txt", "added.txt"):
            (repo / name).write_text("hi\n")
            run("git", "add", name)
            run("git", "commit", "-qm", name)
            message = run("git", "log", "-1", "--format=%B")
            self.assertEqual("Entire-Checkpoint:" in message, name == "added.txt")
        ref = run("git", "for-each-ref", "--format=%(refname)", "refs/entire/checkpoints")
        self.assertTrue(ref)
        meta = json.loads(run("git", "show", ref + ":0/metadata.json"))
        self.assertEqual(meta["session_id"], thread)
        self.assertEqual(meta["files_touched"], ["added.txt"])
        self.assertIn(turn, run("git", "show", ref + ":0/full.jsonl"))
