// SessionEnd hooks run in another process. A private, empty directory
// represents a single attach, including its approval window. No PID,
// session contents, credentials or executable paths cross this boundary.
import {mkdtempSync, existsSync, readdirSync, rmdirSync} from 'node:fs';
import {join} from 'node:path';
import {managedRoot, privateRoot} from './managed.mjs';

function prefix(thread) {
  if (!/^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/i.test(thread)) throw Error('Invalid thread.');
  return 'stream-' + thread + '-';
}

export function watchSession({env, cwd}, stop) {
  const root = managedRoot(env.HOME, cwd);
  const marker = mkdtempSync(join(root, prefix(env.CODEX_THREAD_ID)));
  const timer = setInterval(() => {
    if (!existsSync(marker)) stop();
  }, 200);
  return () => {
    clearInterval(timer);
    try { rmdirSync(marker); } catch { /* already removed on session end */ }
  };
}

export function endSession(home, cwd, thread) {
  const root = privateRoot(home, cwd, true);
  const key = prefix(thread);
  if (!existsSync(root)) return;
  for (const entry of readdirSync(root)) {
    if (!entry.startsWith(key) || !/^[a-zA-Z0-9]{6}$/.test(entry.slice(key.length))) continue;
    try { rmdirSync(join(root, entry)); } catch { /* already stopped */ }
  }
}
