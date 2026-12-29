"""Capture completed turns from one Codex Cloud thread into a private profile."""
import argparse
from contextlib import contextmanager
import datetime
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time
import uuid


class SnapshotUnavailable(Exception):
    """The reader or converter failed before publishing any history."""


def read_history(args):
    reader = args.bin_dir / "entire-cloud-reader"
    converter = args.bin_dir / "entire-cloud-import"
    with subprocess.Popen(
        [reader, "--entire-cloud-history"],
        env={**os.environ, "ENTIRE_CLOUD_THREAD": args.thread},
        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
    ) as process:
        with process.stdout:
            result = subprocess.run(
                [converter, args.thread, args.cloud_root],
                stdin=process.stdout, stdout=subprocess.PIPE, check=False,
            )
        if process.wait() or result.returncode:
            raise SnapshotUnavailable("Cloud capture failed. No rollout saved.")
    return result.stdout


def previous(profile, thread):
    prior = list((profile / "sessions").glob(f"*/*/*/rollout-*-{thread}.jsonl"))
    if len(prior) != 1 or prior[0].is_symlink() or not prior[0].is_file():
        raise SystemExit("Expected one previous rollout for this thread")
    if profile.is_symlink() or prior[0].resolve(strict=True) != profile.resolve(strict=True) / prior[0].relative_to(profile):
        raise SystemExit("Unsafe previous profile path")
    return prior[0]


def publish(profile, thread, data, prior):
    meta = json.loads(data.partition(b"\n")[0])
    if meta["payload"]["id"] != thread:
        raise SystemExit("Unexpected Cloud identity")
    if prior:
        with prior.open("rb") as source:
            prefix = source.read(len(data) + 1)
        if not prefix.endswith(b"\n") or not data.startswith(prefix):
            raise SystemExit("Earlier history changed. No rollout saved.")
        if data == prefix and profile in prior.parents:
            return prior
    stamp = datetime.datetime.fromisoformat(meta["timestamp"].replace("Z", "+00:00"))
    folder = profile / "sessions" / stamp.strftime("%Y/%m/%d")
    folder.mkdir(parents=True, exist_ok=True)
    target = folder / f"rollout-{stamp:%Y-%m-%dT%H-%M-%S}-{thread}.jsonl"
    with tempfile.NamedTemporaryFile(dir=folder, delete=False) as out:
        try:
            out.write(data)
            out.flush()
            os.fsync(out.fileno())
            os.replace(out.name, target)
        finally:
            Path(out.name).unlink(missing_ok=True)
    return target


def refresh(args, profile, prior, turn=None):
    # Notifications can precede the history page becoming visible.
    for delay in (0, 1, 2, 4, 8):
        if delay:
            time.sleep(delay)
        try:
            data = read_history(args)
        except SnapshotUnavailable:
            if delay == 8 or not args.follow:
                raise
            continue
        minimum = getattr(args, "minimum_turns", 0)
        if minimum and sum(json.loads(line)["payload"].get("type") == "task_complete"
                           for line in data.splitlines()) < minimum:
            continue
        if turn is None or any(
            p.get("type") == "task_complete" and p.get("turn_id") == turn
            for p in (json.loads(line)["payload"] for line in data.splitlines())
        ):
            result = publish(profile, args.thread, data, prior)
            callback = getattr(args, "on_publish", None)
            if callback:
                callback(result)
            return result
    raise SystemExit("Turn missing from saved history. Wait for completion and retry capture.")


@contextmanager
def subscription(args):
    with subprocess.Popen(
        [args.bin_dir / "entire-cloud-reader", "--entire-cloud-watch"],
        env={**os.environ, "ENTIRE_CLOUD_THREAD": args.thread},
        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
    ) as watcher:
        try:
            yield watcher.stdout
        finally:
            if watcher.poll() is None:
                watcher.terminate()


RECONNECT_DELAYS = (1, 2, 4, 8, 16)


def catch_up(args, profile, prior):
    try:
        return refresh(args, profile, prior)
    except SnapshotUnavailable:
        if prior is not None:
            raise
        # A fresh browser thread can still be empty after an idle expiry.
        print("No browser snapshot available yet. Waiting for completion.", file=sys.stderr)
        return None


def follow(args, profile, prior, *, on_ready=None):
    announced = False
    failures = 0
    while True:
        with subscription(args) as stream:
            hello = stream.readline()
            if hello == b"ready\n":
                usable = True
                if announced:
                    # Subscribe first so events during catch-up are queued.
                    try:
                        prior = catch_up(args, profile, prior)
                    except SnapshotUnavailable:
                        # A long-running turn may still be in progress. Treat
                        # this as a failed reconnect, retaining the last prefix.
                        usable = False
                        print("Cloud history unavailable during reconnect.", file=sys.stderr)
                    else:
                        print("Cloud subscription restored.", file=sys.stderr, flush=True)
                elif on_ready is not None:
                    on_ready()
                else:
                    prior = refresh(args, profile, prior)
                    print(profile, flush=True)
                announced = True
                started = time.monotonic()
                for line in stream if usable else ():
                    turn = json.loads(line)
                    if not isinstance(turn, str) or not turn:
                        raise SystemExit("Invalid Cloud notification")
                    prior = refresh(args, profile, prior, turn)
                if usable and time.monotonic() - started >= 60:
                    failures = 0
            elif hello or not announced:
                raise SystemExit("Cloud subscription unavailable")
        if failures >= len(RECONNECT_DELAYS):
            raise SystemExit("Cloud subscription ended. Reconnect attempts exhausted.")
        delay = RECONNECT_DELAYS[failures]
        failures += 1
        print(f"Cloud subscription lost. Reconnecting in {delay}s.", file=sys.stderr, flush=True)
        time.sleep(delay)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("bin_dir", type=Path, help="absolute trusted installation directory")
    parser.add_argument("thread", type=uuid.UUID)
    parser.add_argument("cloud_root", help="absolute repository path on the Cloud machine")
    parser.add_argument("--previous", type=Path, help="verify a previous capture profile")
    parser.add_argument("--follow", action="store_true", help="refresh after each completed turn")
    args = parser.parse_args()
    if not args.bin_dir.is_absolute():
        parser.error("pass an absolute trusted bin directory")
    args.thread = str(args.thread)
    os.umask(0o077)
    prior = previous(args.previous, args.thread) if args.previous else None
    profile = Path(tempfile.mkdtemp(prefix="entire-cloud-"))
    if args.follow:
        follow(args, profile, prior)
    else:
        refresh(args, profile, prior)
        print(profile)


if __name__ == "__main__":
    try:
        main()
    except SnapshotUnavailable as error:
        raise SystemExit(str(error)) from None
    except KeyboardInterrupt:
        raise SystemExit(130) from None
