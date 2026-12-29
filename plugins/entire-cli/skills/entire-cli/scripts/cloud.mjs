// Only inspect a private, local recording receipt. Never read a transcript,
// discover executables on PATH, or let a checkout select a different thread.
import {join} from 'node:path';
import {lstatSync, readFileSync} from 'node:fs';
import {privateRoot} from './managed.mjs';

function owned(path, directory) {
  const st = lstatSync(path, {throwIfNoEntry:false});
  if (!st) return false;
  if (st.uid !== process.getuid() || (st.mode & 0o077) ||
      (directory ? !st.isDirectory() : !st.isFile())) throw Error('Unsafe Cloud recording store.');
  return true;
}

export function cloudRecording(home, cwd, thread) {
  if (process.platform === 'win32') return {state:'unsupported'};
  if (!/^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/i.test(thread)) throw Error('Invalid Cloud thread.');
  // A HOME managed as a Git checkout cannot host the companion bundle.
  // Match the existing runtime's isolated location in that case.
  const base = privateRoot(home, cwd, true);
  const bundle = join(base, 'cloud-v1');
  const installed = owned(bundle, true) && ['entire-cloud','entire-cloud-reader','entire-cloud-import','entire','capture.py']
    .every(name => owned(join(bundle, name), false));
  const empty = {installed, state:'unobserved'};
  const dir = join(base, 'cloud-recordings');
  const profile = join(dir, thread);
  const path = join(profile, 'last.json');
  if (!owned(dir, true) || !owned(profile, true) || !owned(path, false)) return empty;
  if (lstatSync(path).size > 8192) throw Error('Invalid Cloud receipt.');
  let data;
  try { data = JSON.parse(readFileSync(path, 'utf8')); }
  catch { throw Error('Unreadable Cloud receipt.'); }
  if (data?.thread !== thread || data.repo !== cwd) return empty;
  const {turns, commands, patches, unavailable, saved} = data;
  if (![turns,commands,patches,unavailable,saved].every(v => Number.isSafeInteger(v) && v >= 0) ||
      !turns || !saved) throw Error('Invalid Cloud receipt.');
  return {installed, state:'snapshot', saved, turns, commands, patches, unavailable};
}
