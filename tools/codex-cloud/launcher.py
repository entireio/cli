#!/usr/bin/python3 -I
"""Opt-in Cloud recording. Run from the matching local Git checkout."""
import argparse
from contextlib import contextmanager
import fcntl
import json
import os
from pathlib import Path, PurePosixPath
import shlex
import stat
import subprocess
import sys
import tempfile
import time
import uuid

BIN = Path(__file__).resolve().parent
sys.path.insert(0, str(BIN))
import capture


def private(folder):
    folder.mkdir(mode=0o700, exist_ok=True)
    info = folder.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
        raise SystemExit("Expected a private directory owned by the current user")
    return folder


def repo_root():
    cwd = Path.cwd()
    for parent in (cwd, *cwd.parents):
        if (parent / ".git").exists():
            return parent
    raise SystemExit("Run from a Git checkout corresponding to this Cloud task")


def canonical(value):
    return str(uuid.UUID(value))


BROWSER_PREFIX = "https://chatgpt.com/local/"


def watch_thread(value):
    # Treat the link as an identifier only. Never request or log arbitrary URLs.
    raw = value
    for prefix in (BROWSER_PREFIX, "https://chatgpt.com/c/"):
        if value.startswith(prefix):
            raw = value[len(prefix):]
            break
    try:
        thread = canonical(raw)
    except ValueError:
        thread = None
    if not thread or thread != raw:
        raise argparse.ArgumentTypeError("Expected a canonical thread UUID or direct HTTPS conversation link")
    return thread


def cloud_root(value):
    path = PurePosixPath(value)
    if path.anchor != "/" or str(path) != value or value == "/" or ".." in path.parts:
        raise argparse.ArgumentTypeError("Expected a canonical absolute Cloud repository path")
    return value


def storage(create=True):
    home = Path.home().resolve(strict=True)
    if any((p / ".git").exists() for p in (home, *home.parents)):
        raise SystemExit("Cannot store Cloud history inside a checkout")
    base = home / ".entire-codex-bin"
    if not create and not base.exists():
        return None
    folder = private(base) / "cloud-recordings"
    if not create and not folder.exists():
        return None
    return private(folder)


@contextmanager
def locked(profile):
    with os.fdopen(os.open(profile / "lock", os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600), "r+") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise SystemExit("Recording already in use for this thread") from None
        yield


def bind(args, profile):
    binding = profile / "binding.json"
    if not binding.exists():
        if args.action not in ("run", "sync", "watch", "browser") or not args.cloud_root:
            raise SystemExit("No recording here. Use sync with --cloud-root to import it first.")
        with binding.open("x") as out:
            data = {"repo": str(Path.cwd()), "root": args.cloud_root}
            if hasattr(args, "stream_json") or args.action == "browser":
                data["environment"] = args.env
                if getattr(args, "checkpoints", False):
                    data["checkpoints"] = True
            json.dump(data, out)
    if binding.is_symlink():
        raise SystemExit("Unsafe recording binding")
    record = json.loads(binding.read_bytes())
    if record["repo"] != str(Path.cwd()) or args.cloud_root and record["root"] != args.cloud_root:
        raise SystemExit("Recording belongs to another checkout or Cloud root")
    if (hasattr(args, "stream_json") or args.action == "browser") and record.get("environment") != args.env:
        raise SystemExit("Recording belongs to another Cloud environment")
    if getattr(args, "checkpoints", False) and record.get("checkpoints") is not True:
        raise SystemExit("Checkpoint sharing was not enabled for this thread at creation")
    args.cloud_root = cloud_root(record["root"])


def counts(file):
    totals = dict(turns=0, commands=0, patches=0, unavailable=0)
    with file.open("rb") as stream:
        for line in stream:
            p = json.loads(line)["payload"]
            kind = p.get("type")
            if kind == "task_complete":
                totals["turns"] += 1
            elif kind == "function_call":
                totals["commands"] += 1
            elif kind == "entire_cloud_unavailable":
                totals["unavailable"] += 1
            elif kind == "item_completed" and p["item"].get("status") == "completed":
                totals["patches"] += 1
    return totals


def receipt(profile, thread, target):
    # The plugin can verify a past snapshot without reading transcript contents.
    info = dict(thread=thread, repo=str(Path.cwd()), saved=int(time.time()), **counts(target))
    with tempfile.NamedTemporaryFile(dir=profile, mode="w", delete=False) as out:
        try:
            json.dump(info, out)
            out.flush()
            os.replace(out.name, profile / "last.json")
        finally:
            Path(out.name).unlink(missing_ok=True)


def trusted_codex(args):
    # The stock CLI starts the task. Its JSON identifies the exact thread,
    # while the separately built reader obtains the native completed history.
    codex = Path(args.codex).resolve(strict=True)
    if (not Path(args.codex).is_absolute() or Path.cwd() in codex.parents
            or Path.cwd() in Path(args.codex).parents or not codex.is_file()):
        raise SystemExit("Choose an absolute Codex installation outside this checkout")
    return codex


def launch(args):
    command = [trusted_codex(args), "exec", "--cloud", "--json"]
    if args.action == "resume":
        command += ["resume", args.thread]
    elif args.env:
        command += ["--env", args.env]
    command.append(getattr(args, "prompt", "-"))
    seen = False
    completed = False
    with subprocess.Popen(command, stdout=subprocess.PIPE) as proc:
        try:
            for line in proc.stdout:
                streaming = getattr(args, "stream_json", False)
                if streaming:
                    sys.stdout.buffer.write(line)
                    sys.stdout.buffer.flush()
                event = json.loads(line)
                kind = event.get("type")
                if kind == "thread.started":
                    found = canonical(event["thread_id"])
                    if seen or (args.thread and args.thread != found):
                        raise SystemExit("Unexpected Cloud thread. Nothing imported.")
                    args.thread = found
                    seen = True
                    print("Cloud thread", found, file=sys.stderr, flush=True)
                elif kind == "turn.completed":
                    completed = seen
                elif not streaming and kind == "item.completed" and event["item"].get("phase") == "final_answer":
                    print(event["item"]["text"], flush=True)
            code = proc.wait()
            if code and hasattr(args, "stream_json"):
                raise SystemExit(code if code > 0 else 128 - code)
            if code or not completed:
                raise SystemExit("Cloud turn incomplete. No history imported.")
        finally:
            if proc.poll() is None:
                proc.terminate()


def create_interactive(args):
    if args.action != "browser":
        trusted_codex(args)
    if not args.env.strip() or args.env.startswith("-"):
        raise SystemExit("Expected a saved Cloud environment ID")
    result = subprocess.run([BIN / "entire-cloud-reader", "--entire-cloud-create"],
                            env={**os.environ, "ENTIRE_CLOUD_ENV": args.env},
                            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, check=False)
    if result.returncode:
        raise SystemExit("Cloud thread creation failed. No prompt submitted.")
    args.thread = canonical(result.stdout.decode("ascii").strip())
    print("Cloud thread", args.thread, file=sys.stderr, flush=True)


def interactive(args):
    command = [trusted_codex(args), "resume", "--cloud", args.thread]
    if args.prompt is not None:
        command.append(args.prompt)
    result = subprocess.run(command, check=False)
    if result.returncode:
        print("TUI exited unsuccessfully. Use sync after the turn completes.", file=sys.stderr)
        raise SystemExit(result.returncode if result.returncode > 0 else 128 - result.returncode)


def checkpoint_turn(profile, thread, target, previous_turns):
    # Forward only a newly completed, redacted patch-bearing window. Git hooks
    # still decide whether staged paths overlap and create the checkpoint.
    turns = 0
    patch = False
    prompt = ""
    selected = None
    with target.open("rb") as stream:
        first = json.loads(stream.readline())
        meta = first.get("payload", {})
        if (first.get("type") != "session_meta" or meta.get("id") != thread
                or meta.get("originator") != "entire-codex-cloud-history-v1"):
            raise SystemExit("Unexpected Cloud history identity")
        for line in stream:
            row = json.loads(line)
            item = row["payload"]
            if row["type"] == "event_msg" and item.get("type") == "task_complete":
                if turns >= previous_turns and patch:
                    selected = item["turn_id"], prompt
                turns += 1
                patch, prompt = False, ""
            elif turns >= previous_turns:
                if row["type"] == "response_item" and item.get("role") == "user":
                    prompt = "".join(part.get("text", "") for part in item["content"])
                change = item.get("item", {})
                if (row["type"] == "event_msg" and item.get("type") == "item_completed"
                        and change.get("type") == "FileChange" and change.get("status") == "completed"
                        and change.get("changes")):
                    patch = True
    if selected is None:
        return
    turn, prompt = selected
    env = {**os.environ, "CODEX_HOME": str(profile)}
    payload = dict(session_id=thread, cwd=str(Path.cwd()), transcript_path=str(target), turn_id=turn)
    for verb, event, extra in (
        ("session-start", "SessionStart", {"source": "resume" if previous_turns else "startup"}),
        ("user-prompt-submit", "UserPromptSubmit", {"prompt": prompt}),
        ("stop", "Stop", {}),
    ):
        result = subprocess.run([BIN / "entire", "hooks", "codex", verb], env=env,
                                input=json.dumps(dict(payload, hook_event_name=event, **extra)).encode(),
                                stdout=subprocess.DEVNULL, check=False)
        if result.returncode:
            raise SystemExit(f"Cloud snapshot saved. Entire {verb} failed. Check capture before committing.")


def record(args, folder):
    tui = getattr(args, "tui", False)
    browser = args.action == "browser"
    if browser or (args.action == "run" and tui):
        create_interactive(args)
    elif args.action == "run":
        launch(args)
    if browser:
        # Do not reuse even an empty binding from an earlier session.
        try:
            (folder / args.thread).mkdir(mode=0o700)
        except FileExistsError:
            raise SystemExit("Expected a fresh browser thread") from None
    profile = private(folder / args.thread)
    with locked(profile):
        bind(args, profile)
        sessions = profile / "sessions"
        if sessions.is_symlink():
            raise SystemExit("Unsafe session directory")
        prior = capture.previous(profile, args.thread) if sessions.exists() else None
        if args.action == "attach":
            if not prior or not sys.stdin.isatty():
                raise SystemExit("Attach requires a saved recording and an interactive terminal")
            raise SystemExit(subprocess.call(
                [BIN / "entire", "session", "attach", args.thread, "--agent", "codex"],
                env={**os.environ, "CODEX_HOME": str(profile)},
            ))
        args.minimum_turns = 0
        previous_turns = counts(prior)["turns"] if prior else 0
        if tui:
            interactive(args)
            if args.prompt is not None:
                args.minimum_turns = previous_turns + 1
        elif args.action == "resume":
            if not prior:
                raise SystemExit("No saved history. Run sync before resuming.")
            args.minimum_turns = previous_turns + 1
            launch(args)

        def publish_receipt(target):
            nonlocal previous_turns
            if tui or browser:
                turns = counts(target)["turns"]
                if turns <= previous_turns:
                    return
            receipt(profile, args.thread, target)
            if browser:
                if args.checkpoints:
                    checkpoint_turn(profile, args.thread, target, previous_turns)
                previous_turns = turns
                print(f"Saved {turns} completed turn(s).", file=sys.stderr, flush=True)

        args.on_publish = publish_receipt
        if browser:
            if prior:
                raise SystemExit("Expected a fresh browser thread")
            link = BROWSER_PREFIX + args.thread
            capture.follow(args, profile, None, on_ready=lambda: print(link, flush=True))
            return
        if args.action == "watch":
            capture.follow(args, profile, prior)
            return
        target = capture.refresh(args, profile, prior)
        if getattr(args, "checkpoints", False):
            checkpoint_turn(profile, args.thread, target, previous_turns)
        info = counts(target)
        print(json.dumps({"thread": args.thread, "recorded": True, **info}), file=sys.stderr)


def shell(args):
    """Emit one shell-local binding. None of these values come from the checkout."""
    executable = Path(args.codex)
    if not executable.is_absolute() or not executable.is_file() or Path.cwd() in executable.resolve().parents:
        raise SystemExit("Select a trusted absolute Codex binary outside this repository")
    if not args.env or args.env.startswith("-"):
        raise SystemExit("Expected a saved Cloud environment ID")
    # No exported variables or startup file edits. Quote every interpolated word.
    options = [flag for flag in ("--tui", "--checkpoints") if getattr(args, flag[2:], False)]
    command = shlex.join([str(BIN / "entire-cloud"), "dispatch", *options, str(executable),
                          str(Path.cwd()), args.env, args.cloud_root])
    print('codex() {')
    condition = '[ "${1-}" = exec ] && [ "${2-}" = --cloud ]'
    if "--tui" in options:
        condition += ' || [ "${1-}" = --cloud ] || [ "${1-}" = resume ]'
    print("  if " + condition + "; then")
    print('    ' + command + ' "$@"')
    print('  else')
    print('    command codex "$@"')
    print('  fi')
    print('}')


def selection(argv, environment):
    # Recognize only the documented subset. Never guess through unknown flags.
    if argv[:2] != ["exec", "--cloud"]:
        return None
    rest = argv[2:]
    stream = rest[:1] == ["--json"]
    if stream:
        rest = rest[1:]
    if len(rest) != 3 or (rest[2].startswith("-") and rest[2] != "-"):
        return None
    if rest[:2] == ["--env", environment]:
        return "run", None, stream, rest[2]
    if rest[0] == "resume":
        try:
            thread = canonical(rest[1])
        except ValueError:
            return None
        if thread == rest[1]:
            return "resume", thread, stream, rest[2]
    return None


def dispatch(args):
    selected = selection(args.argv, args.env)
    args.tui = getattr(args, "tui", False) and selected is None
    if args.tui:
        argv = args.argv
        if argv[:3] == ["--cloud", "--env", args.env]:
            argv = ["exec", *argv]
        elif argv[:2] == ["resume", "--cloud"]:
            argv = ["exec", "--cloud", "resume", *argv[2:]]
        else:
            argv = []
        if len(argv) in (4, 5) and (len(argv) == 4 or not argv[4].startswith("-")):
            selected = selection(argv + (["-"] if len(argv) == 4 else []), args.env)
            if selected and len(argv) == 4:
                selected = (*selected[:3], None)
    if selected and Path.cwd() == Path(args.repo):
        args.action, args.thread, args.stream_json, args.prompt = selected
        if args.thread:
            # Only resume threads previously saved by this integration here.
            folder = storage(create=False)
            profile = folder / args.thread if folder else None
            if not profile or not profile.exists() or not (private(profile) / "sessions").exists():
                selected = None
            else:
                binding = profile / "binding.json"
                if binding.is_symlink():
                    raise SystemExit("Unsafe recording binding")
                data = json.loads(binding.read_bytes())
                if (data.get("repo"), data.get("root"), data.get("environment")) != (
                        args.repo, args.cloud_root, args.env):
                    selected = None
        if selected:
            if repo_root() != Path(args.repo):
                raise SystemExit("Checkout changed since Cloud capture was enabled")
            return
    os.execv(args.codex, [args.codex, *args.argv])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    actions = parser.add_subparsers(dest="action", required=True)
    browser = actions.add_parser("browser", help="create and follow one new thread for a browser handoff")
    browser.add_argument("--env", required=True)
    browser.add_argument("--cloud-root", type=cloud_root, required=True)
    browser.add_argument("--checkpoints", action="store_true", help="forward patch history to local Entire hooks")
    setup = actions.add_parser("shell", help="print an opt-in bash or zsh function")
    setup.add_argument("--env", required=True)
    setup.add_argument("--cloud-root", type=cloud_root, required=True)
    setup.add_argument("--codex", default="/opt/homebrew/bin/codex")
    auto = actions.add_parser("dispatch", help="internal shell integration")
    for parser_mode in (setup, auto):
        parser_mode.add_argument("--tui", action="store_true", help="record matching interactive sessions on exit")
        parser_mode.add_argument("--checkpoints", action="store_true", help="forward patch history to local Entire hooks")
    auto.add_argument("codex")
    auto.add_argument("repo")
    auto.add_argument("env")
    auto.add_argument("cloud_root", type=cloud_root)
    auto.add_argument("argv", nargs=argparse.REMAINDER)
    for action in ("run", "resume", "sync", "watch", "status", "attach"):
        sub = actions.add_parser(action)
        if action != "run":
            sub.add_argument("thread", type=watch_thread if action in ("watch", "sync", "status") else canonical)
        if action in ("run", "resume"):
            sub.add_argument("--codex", default="/opt/homebrew/bin/codex")
        if action == "run":
            sub.add_argument("--env")
        if action in ("run", "watch", "sync"):
            sub.add_argument("--cloud-root", type=cloud_root, required=action == "run")
    parser.set_defaults(thread=None, cloud_root=None, bin_dir=BIN)
    args = parser.parse_args()
    if args.action == "dispatch":
        dispatch(args)
    if args.action == "shell":
        os.chdir(repo_root())
        return shell(args)
    args.follow = args.action in ("watch", "resume", "run", "browser")
    os.umask(0o077)
    os.chdir(repo_root())
    folder = storage(create=args.action != "status")
    if args.action == "status":
        profile = folder / args.thread if folder else None
        if profile is None or not profile.exists():
            print(json.dumps({"recorded": False}))
            return
        bind(args, private(profile))
        if not (profile / "sessions").exists():
            print(json.dumps({"recorded": False}))
            return
        print(json.dumps({"recorded": True, **counts(capture.previous(profile, args.thread))}))
        return
    record(args, folder)


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        raise SystemExit(130) from None
    except capture.SnapshotUnavailable as error:
        raise SystemExit(str(error)) from None
    except json.JSONDecodeError as error:
        raise SystemExit(f"Invalid capture JSON at line {error.lineno}, column {error.colno}: {error.msg}") from None
    except KeyError as error:
        raise SystemExit(f"Missing required capture field {error}") from None
    except (OSError, ValueError) as error:
        raise SystemExit(f"Cloud recording failed: {error}") from None
