// Install a pair of verified release binaries in a private, plugin-owned
// directory. Never update a PATH install or write shell startup files.
import {execFile, execFileSync} from 'node:child_process';
import {promisify} from 'node:util';
import {createHash} from 'node:crypto';
import {join, basename, dirname, isAbsolute} from 'node:path';
import {pathToFileURL} from 'node:url';
import {realpathSync, readdirSync, lstatSync, mkdirSync, mkdtempSync, rmdirSync, renameSync, rmSync,
  symlinkSync, writeFileSync, existsSync, readlinkSync} from 'node:fs';
import {privateRoot, preferences} from './managed.mjs';
import {discover} from './codex.mjs';

const run = promisify(execFile);
const hosts = ['https://install.entire.com', 'https://github.com/entireio/cli/releases/download'];
const binaries = ['entire', 'git-remote-entire'];
const semver = /^\d+\.\d+\.\d+$/;

// Hosted workspaces can require a proxy for all outbound HTTPS.
// Keep unrelated credentials, curl configuration and TLS overrides out of the child.
export function curlEnvironment(env) {
  const result = {PATH: '/usr/bin:/bin'};
  for (const key of ['https_proxy', 'HTTPS_PROXY', 'all_proxy', 'ALL_PROXY', 'no_proxy', 'NO_PROXY']) {
    if (env[key] !== undefined) result[key] = env[key];
  }
  return result;
}

async function download(url, maxBuffer, signal) {
  const {stdout} = await run('/usr/bin/curl', ['-q', '--proto', '=https', '--proto-redir',
    '=https', '-fsSL', '--max-time', '60', '--connect-timeout', '10', url],
    {encoding: 'buffer', maxBuffer, signal, env: curlEnvironment(process.env)});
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

const managedVersion = /^v\d+\.\d+\.\d+-[a-zA-Z0-9]{6}$/;

function active(root) {
  const link = join(root, 'current');
  if (!lstatSync(link, {throwIfNoEntry: false})) return;
  const target = readlinkSync(link);
  if (!managedVersion.test(target) ||
      !lstatSync(join(root, target)).isDirectory()) throw Error('Unexpected managed binary path.');
  return target;
}

export async function setup(env, cwd, approve, signal, fetchRelease = release, get = download, automatic = false) {
  if (!['linux', 'darwin'].includes(process.platform)) throw Error('Use the platform installer on Windows.');
  env = preferences(env, cwd);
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
  const bin = join(root, 'current');
  const complete = current && binaries.every(file => lstatSync(join(bin, file), {throwIfNoEntry:false})?.isFile());
  const stamp = join(root, 'checked-' + current);
  const age = Date.now() - Math.floor(lstatSync(stamp, {throwIfNoEntry:false})?.mtimeMs);
  if (automatic && !pin && complete && age >= 0 && age < 7 * 86400000 &&
      (age < 86400000 || await supportsCapture(join(root, current, 'entire'), env, cwd, signal))) {
    return {bin, unchanged: true};
  }
  const version = pin || await latest(signal, get);
  if (complete && current.startsWith('v' + version + '-')) {
    if (!pin) markChecked(root, current);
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
    if (!pin) markChecked(root, basename(stage));
    pruneReleases(root, current, basename(stage), env, cwd);
    return {version, bin};
  } catch (error) {
    rmSync(stage, {recursive: true, force: true});
    throw error;
  }
}

// Only prune published pairs. An installer staging a concurrent release
// has no stamp yet. Preserve the previous pair for running processes.
function pruneReleases(root, previous, current, env, cwd) {
  if (!previous) return;
  try {
    // Pinned releases do not have an automatic update stamp.
    if (!existsSync(join(root, 'checked-' + previous))) {
      writeFileSync(join(root, 'retired-' + previous), '', {flag:'wx', mode:0o600});
    }
    // Query the newly verified CLI without hook repair. Unsupported queries,
    // unreadable pins and unresolved links leave the old releases intact.
    const pin = JSON.parse(execFileSync(join(root, current, 'entire'),
      ['hooks', '--print-stored-binary'], {env, cwd, timeout:3000, maxBuffer:65536,
        stdio:['ignore', 'pipe', 'ignore'], encoding:'utf8'}));
    if (typeof pin !== 'string' || (pin && !isAbsolute(pin))) return;
    const keep = new Set();
    if (pin) keep.add(dirname(realpathSync(pin)));
    const selected = join(root, 'selected');
    if (lstatSync(selected, {throwIfNoEntry:false})) keep.add(dirname(realpathSync(selected)));
    for (const stamp of readdirSync(root)) {
      const target = stamp.replace(/^(checked|retired)-/, '');
      if (target === stamp || !managedVersion.test(target) || target === previous || target === current) continue;
      const dir = join(root, target);
      if (keep.has(dir)) continue;
      const marker = join(root, stamp);
      const info = lstatSync(dir, {throwIfNoEntry:false});
      if (!lstatSync(marker).isFile()) continue;
      if (info) {
        if (!info.isDirectory() || info.uid !== process.getuid() || (info.mode & 0o077)) continue;
        const names = readdirSync(dir);
        if (names.some(name => !binaries.includes(name) || !lstatSync(join(dir, name)).isFile())) continue;
        if (active(root) !== current) return;
        for (const name of names) rmSync(join(dir, name));
        rmdirSync(dir);
      }
      rmSync(marker);
    }
  } catch { /* cleanup must never roll back a published release */ }
}

// A cache failure must not roll back a published release. Never open an
// existing path for writing: it could be a link.
function markChecked(root, target) {
  const name = join(root, 'checked-' + target);
  try {
    rmSync(name, {force:true});
    writeFileSync(name, '', {flag:'wx', mode:0o600});
  } catch { /* next session will check again */ }
}

export function cloudSetup(env, cwd, signal) {
  return setup(env, cwd, () => true, signal, release, download, true);
}

async function supportsCapture(file, env, cwd, signal) {
  try {
    const {stdout} = await run(file, ['agent-help', 'enable'], {cwd, env, signal, timeout:5000});
    return stdout.includes('--codex-capture');
  } catch { return false; }
}

export async function configure(env, cwd, args) {
  const [action, value] = args;
  if (args.length !== (action === '--binary' ? 2 : 1)) throw Error('Unexpected setup arguments.');
  const signal = AbortSignal.timeout(90000);
  if (action === '--install') return setup(env, cwd, () => true, signal);
  if (action === '--cloud') return cloudSetup(env, cwd, signal);
  if (!['--binary', '--clear-binary', '--cloud-auto', '--cloud-off'].includes(action)) throw Error('Unknown setup action.');
  const root = privateRoot(env.HOME, cwd);
  mkdirSync(root, {recursive:true, mode:0o700});
  const selected = join(root, 'selected');
  if (action === '--clear-binary') {
    rmSync(selected, {force:true});
    return {cleared:true};
  }
  if (action === '--binary') {
    if (!value) throw Error('An absolute CLI path is required.');
    const {file} = discover({...env, ENTIRE_CODEX_BIN:value}, cwd);
    const stage = mkdtempSync(join(root, 'select-'));
    try {
      symlinkSync(file, join(stage, 'next'));
      renameSync(join(stage, 'next'), selected);
    } finally { rmSync(stage, {recursive:true, force:true}); }
    return {selected:file};
  }
  const marker = join(root, 'cloud-auto');
  if (action === '--cloud-off') {
    if (lstatSync(marker, {throwIfNoEntry:false})?.isDirectory()) rmdirSync(marker);
    return {cloudAuto:false};
  }
  const result = await cloudSetup(env, cwd, signal);
  mkdirSync(marker, {mode:0o700, recursive:true});
  return {...result, cloudAuto:true};
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  configure(process.env, process.cwd(), process.argv.slice(2))
    .then(value => console.log(JSON.stringify(value))).catch(error => {
      console.error(error.code ? 'Setup failed. Check network, curl, tar and permissions.' : error.message);
      process.exitCode = 1;
    });
}
