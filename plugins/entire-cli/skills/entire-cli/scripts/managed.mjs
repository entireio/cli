import {createHash} from 'node:crypto';
import {isAbsolute, join, dirname, delimiter} from 'node:path';
import {lstatSync, readdirSync, mkdirSync, realpathSync, existsSync, symlinkSync, readlinkSync} from 'node:fs';

export function privateRoot(home, cwd, runtime = false) {
  if (!isAbsolute(home || '')) throw Error('Absolute HOME required.');
  const parent = realpathSync(home);
  let root = join(parent, '.entire-codex-bin');
  // A managed installation must not become part of a checkout.
  for (let dir = parent; dirname(dir) !== dir; dir = dirname(dir)) {
    if (!existsSync(join(dir, '.git'))) continue;
    if (!runtime) throw Error('HOME is inside a checkout.');
    // Dotfiles checkouts cannot host release files. Use a stable private
    // location shared by hook and server for ephemeral markers and links.
    const key = createHash('sha256').update(parent).digest('hex');
    root = join(realpathSync('/tmp'), 'entire-codex-' + process.getuid() + '-' + key);
    break;
  }
  if (realpathSync(cwd) === root) throw Error('Invalid setup location.');
  const stat = lstatSync(root, {throwIfNoEntry: false});
  if (stat && (!stat.isDirectory() || stat.uid !== process.getuid() || (stat.mode & 0o077))) {
    throw Error('Unsafe managed directory. Expected a private directory owned by this user.');
  }
  return root;
}

export function managedRoot(home, cwd) {
  const root = privateRoot(home, cwd, true);
  try { mkdirSync(root, {mode:0o700}); }
  catch (error) { if (error.code !== 'EEXIST') throw error; }
  return privateRoot(home, cwd, true);
}

// Only expose the selected executable, never its siblings. An arbitrary
// directory prepended to PATH could replace git, ssh or the user's shell.
export function alignPath(binary) {
  const {file, env, cwd} = binary;
  if (process.platform === 'win32') return binary;
  const root = managedRoot(env.HOME, cwd);
  const dir = join(root, 'path-' + createHash('sha256').update(file).digest('hex'));
  mkdirSync(dir, {recursive:true, mode:0o700});
  const info = lstatSync(dir);
  if (!info.isDirectory() || info.uid !== process.getuid() || (info.mode & 0o077) ||
      dir.includes(delimiter) || readdirSync(dir).some(name => name !== 'entire')) {
    throw Error('Unsafe Entire PATH directory.');
  }
  const link = join(dir, 'entire');
  try { symlinkSync(file, link); }
  catch (error) {
    if (error.code !== 'EEXIST' || readlinkSync(link) !== file) throw Error('Unexpected Entire PATH link.');
  }
  return {...binary, env: {...env, PATH:[dir, env.PATH].filter(Boolean).join(delimiter)}};
}

// Runtime preferences live beside the managed pair and never come from
// workspace settings. Explicit process overrides win over local preferences.
export function preferences(env, cwd) {
  if (process.platform === 'win32' || !env.HOME) return env;
  let root;
  try { root = privateRoot(env.HOME, cwd); }
  catch { return env; } // e.g. a dotfiles checkout
  const selected = join(root, 'selected');
  const cloud = join(root, 'cloud-auto');
  const result = {...env};
  if (!env.ENTIRE_CODEX_BIN && lstatSync(selected, {throwIfNoEntry:false})?.isSymbolicLink()) {
    result.ENTIRE_CODEX_BIN = readlinkSync(selected);
  }
  if (env.ENTIRE_CODEX_CLOUD === undefined && lstatSync(cloud, {throwIfNoEntry:false})?.isDirectory()) {
    result.ENTIRE_CODEX_CLOUD = '1';
  }
  return result;
}
