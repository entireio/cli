// The server may be killed without delivering a shutdown signal. Keep the
// attach process in a private POSIX group and tie its lifetime to IPC.
import {spawn} from 'node:child_process';

if (!process.send || process.platform === 'win32') process.exit(1);

let child;
let stopping = false;
let forced = false;
let deadline;

function signalGroup(signal) {
  if (!child?.pid) return false;
  try {
    process.kill(-child.pid, signal);
    return true;
  } catch (error) {
    if (error.code !== 'ESRCH') process.exitCode = 1;
    return false;
  }
}

function stop() {
  if (stopping) return;
  stopping = true;
  if (!child) return process.exit(1);
  signalGroup('SIGTERM');
  deadline = setTimeout(() => {
    forced = true;
    signalGroup('SIGKILL');
    process.exit(1);
  }, 3000);
}

process.on('disconnect', stop);
process.on('SIGINT', stop);
process.on('SIGTERM', stop);
process.on('SIGHUP', stop);
process.once('message', ({file, id}) => {
  if (!process.connected || id !== process.env.CODEX_THREAD_ID) process.exit(1);
  // detached creates a process group. Keep the child referenced and wait
  // for exit. Never accept a process identifier from the server or the CLI.
  child = spawn(file, ['stream', 'attach', 'codex:' + id], {
    detached: true, stdio: ['ignore', 'inherit', 'ignore']
  });
  child.once('error', () => process.exit(1));
  child.once('exit', (code, signal) => {
    // A dispatcher can exit before its plugin. Keep the deadline in force
    // while any members of our original group remain.
    if (signalGroup(0)) {
      stop();
      return;
    }
    clearTimeout(deadline);
    const clean = stopping && !forced && (code === 0 || signal === 'SIGTERM' || signal === 'SIGINT');
    process.exit(clean && !process.exitCode ? 0 : 1);
  });
});
