// Install a pair of verified release binaries in a private, plugin-owned
// directory. Never update a PATH install or write shell startup files.
import {execFile} from 'node:child_process';
import {promisify} from 'node:util';
import {createHash} from 'node:crypto';
import {isAbsolute, join, basename, dirname} from 'node:path';
import {pathToFileURL} from 'node:url';
import {lstatSync, mkdirSync, mkdtempSync, realpathSync, renameSync, rmSync,
  symlinkSync, writeFileSync, existsSync, readlinkSync} from 'node:fs';
import {discover} from './codex.mjs';

const run = promisify(execFile);
const hosts = ['https://install.entire.com', 'https://github.com/entireio/cli/releases/download'];
const binaries = ['entire', 'git-remote-entire'];
const semver = /^\d+\.\d+\.\d+$/;

async function download(url, maxBuffer, signal) {
  const {stdout} = await run('/usr/bin/curl', ['-q', '--proto', '=https', '--proto-redir',
    '=https', '-fsSL', '--max-time', '60', '--connect-timeout', '10', url],
    {encoding: 'buffer', maxBuffer, signal, env: {PATH: '/usr/bin:/bin'}});
  return stdout;
}

export async function release(version, name, signal, get = download) {
  for (const host of hosts) {
    const base = host + '/v' + version + '/';
    let sums, data;
    try {
      sums = await get(base + 'checksums.txt', 1024 * 1024, signal);
      data = await get(base + name, 128 * 1024 * 1024, signal);
    } catch {
      signal.throwIfAborted();
      continue;
    }
    const match = sums.toString().split(/\r?\n/).map(line => line.trim().split(/\s+/))
      .filter(parts => parts.length === 2 && parts[1] === name);
    if (match.length !== 1 || match[0][0] !== createHash('sha256').update(data).digest('hex')) {
      throw Error('Entire release checksum missing, ambiguous or incorrect.');
    }
    return data;
  }
  throw Error('Entire release unavailable. Check network access.');
}

async function latest(signal, get) {
  try {
    const info = JSON.parse(await get(hosts[0] + '/channels/stable.json', 65536, signal));
    if (info.channel === 'stable' && info.tag === 'v' + info.version && semver.test(info.version)) return info.version;
  } catch { signal.throwIfAborted(); }
  const info = JSON.parse(await get('https://api.github.com/repos/entireio/cli/releases/latest', 1048576, signal));
  if (!/^v\d+\.\d+\.\d+$/.test(info.tag_name)) throw Error('Unknown stable version.');
  return info.tag_name.slice(1);
}

function privateRoot(home, cwd) {
  if (!isAbsolute(home || '')) throw Error('Absolute HOME required.');
  const parent = realpathSync(home);
  const root = join(parent, '.entire-codex-bin');
  // A managed installation must not become part of a checkout.
  for (let dir = parent; dirname(dir) !== dir; dir = dirname(dir)) {
    if (existsSync(join(dir, '.git'))) throw Error('HOME is inside a checkout.');
  }
  if (realpathSync(cwd) === root) throw Error('Invalid setup location.');
  const stat = lstatSync(root, {throwIfNoEntry: false});
  if (stat && (!stat.isDirectory() || stat.uid !== process.getuid() || (stat.mode & 0o077))) {
    throw Error('Unsafe managed directory. Expected a private directory owned by this user.');
  }
  return root;
}

function active(root) {
  const link = join(root, 'current');
  if (!lstatSync(link, {throwIfNoEntry: false})) return;
  const target = readlinkSync(link);
  if (!/^v\d+\.\d+\.\d+-[a-zA-Z0-9]{6}$/.test(target) ||
      !lstatSync(join(root, target)).isDirectory()) throw Error('Unexpected managed binary path.');
  return target;
}

export async function setup(env, cwd, approve, signal, fetchRelease = release, get = download) {
  if (!['linux', 'darwin'].includes(process.platform)) throw Error('Use the platform installer on Windows.');
  const root = privateRoot(env.HOME, cwd);
  const current = active(root);
  let existing;
  try {
    existing = discover({...env, PATH: [env.PATH, join(env.HOME, '.local/bin')].join(':')}, cwd);
  } catch (error) {
    if (env.ENTIRE_CODEX_BIN || !error.message.startsWith('Trusted Entire executable unavailable')) throw error;
  }
  if (existing && (env.ENTIRE_CODEX_BIN || !current || existing.file !== join(root, current, 'entire'))) {
    return {preserved: true, executable: existing.file};
  }
  const pin = env.ENTIRE_PLUGIN_CLI_VERSION;
  if (pin && !semver.test(pin)) throw Error('Expected ENTIRE_PLUGIN_CLI_VERSION like 0.14.1.');
  const arch = {arm64: 'arm64', x64: 'amd64'}[process.arch];
  if (!arch) throw Error('Unsupported architecture.');
  const name = 'entire_' + process.platform + '_' + arch + '.tar.gz';
  if (!await approve('Download ' + (pin || 'the latest stable') + ' Entire CLI and git-remote-entire from Entire or GitHub into ' +
    root + ' and activate this managed pair? Existing system installations and shell profiles stay unchanged.', signal)) {
    return {cancelled: true};
  }
  signal.throwIfAborted();
  const version = pin || await latest(signal, get);
  const bin = join(root, 'current');
  if (current?.startsWith('v' + version + '-') && binaries.every(file => existsSync(join(bin, file)))) {
    return {version, bin, unchanged: true};
  }
  const data = await fetchRelease(version, name, signal, get);
  signal.throwIfAborted();
  privateRoot(env.HOME, cwd);
  if (!existsSync(root)) mkdirSync(root, {mode: 0o700});
  const stage = mkdtempSync(join(root, 'v' + version + '-'));
  try {
    const archive = join(stage, 'release.tar.gz');
    writeFileSync(archive, data, {flag: 'wx', mode: 0o600});
    for (const file of binaries) {
      const {stdout} = await run('/usr/bin/tar', ['-xOzf', archive, file],
        {cwd: stage, encoding: 'buffer', maxBuffer: 256 * 1024 * 1024, timeout: 30000,
          env: {PATH: '/usr/bin:/bin'}, signal});
      if (!stdout.length) throw Error('Missing release binary.');
      writeFileSync(join(stage, file), stdout, {flag: 'wx', mode: 0o700});
    }
    rmSync(archive);
    signal.throwIfAborted();
    if (active(root) !== current) throw Error('Installation changed. Retry setup.');
    const next = join(stage, 'next');
    symlinkSync(basename(stage), next);
    renameSync(next, bin);
    return {version, bin};
  } catch (error) {
    rmSync(stage, {recursive: true, force: true});
    throw error;
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  if (process.argv.length !== 3 || process.argv[2] !== '--install') throw Error('Explicit --install required.');
  setup(process.env, process.cwd(), () => true, new AbortController().signal)
    .then(value => console.log(JSON.stringify(value))).catch(error => {
      console.error(error.code ? 'Setup failed. Check network, curl, tar and permissions.' : error.message);
      process.exitCode = 1;
    });
}
