import {fileURLToPath} from 'node:url';
import test from 'node:test';
import assert from 'node:assert/strict';
import {createHash} from 'node:crypto';
import {execFileSync} from 'node:child_process';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {copyFileSync, utimesSync, existsSync, mkdirSync, mkdtempSync, readFileSync, readlinkSync, realpathSync, rmSync, symlinkSync, writeFileSync} from 'node:fs';
import {configure, curlEnvironment, setup, release} from './skills/entire-cli/scripts/setup.mjs';
import {installed} from './skills/entire-cli/scripts/codex.mjs';

const posix = {skip: !['darwin', 'linux'].includes(process.platform)};
const signal = new AbortController().signal;

test('release curl keeps proxy routing without inheriting unrelated settings', () => {
  const proxies = {HTTPS_PROXY:'http://proxy.invalid', https_proxy:'http://lower.invalid',
    ALL_PROXY:'http://fallback.invalid', all_proxy:'http://other.invalid', NO_PROXY:'localhost', no_proxy:''};
  assert.deepEqual(curlEnvironment({...proxies, PATH:'.', HOME:'/checkout', ENTIRE_TOKEN:'secret',
    SSL_CERT_FILE:'local', CURL_CA_BUNDLE:'local', CURL_HOME:'local', LD_PRELOAD:'local'}),
    {PATH:'/usr/bin:/bin', ...proxies});
});

const name = 'entire_darwin_arm64.tar.gz';
const data = Buffer.from('archive');
const sum = createHash('sha256').update(data).digest('hex') + '  ' + name;

test('download fallback repeats verification at the second origin', async () => {
  const urls = [];
  const result = await release('1.2.3', name, signal, async url => {
    urls.push(url);
    if (url.endsWith('.txt')) return url.includes('github.com') ? sum : 'unrelated';
    if (!url.includes('github.com')) throw Error('offline');
    return data;
  });
  assert.equal(result, data);
  assert.equal(urls.length, 4);
});

test('missing, ambiguous or incorrect checksums never trigger fallback', async () => {
  for (const sums of ['', sum + '\n' + sum, 'bad  ' + name]) {
    let calls = 0;
    await assert.rejects(release('1.2.3', name, signal, async () => ++calls === 1 ? sums : data), /checksum/);
    assert.equal(calls, 2);
  }
});

function fixture(t) {
  const home = realpathSync(mkdtempSync(join(tmpdir(), 'codex-setup-')));
  t.after(() => rmSync(home, {recursive: true, force: true}));
  const cwd = join(home, 'repo');
  mkdirSync(join(cwd, '.git'), {recursive: true});
  const env = {HOME: home, PATH: cwd, ENTIRE_PLUGIN_CLI_VERSION: '1.2.3',
    ENTIRE_CONFIG_DIR: home, ENTIRE_DATA_DIR: home, XDG_CACHE_HOME: home,
    ENTIRE_TOKEN_STORE: 'file', ENTIRE_TOKEN_STORE_PATH: join(home, 'tokens'),
    ENTIRE_TEST_AUTH_STORE_FILE: join(home, 'auth')};
  const root = join(home, '.entire-codex-bin');
  return {home, cwd, env, root};
}

test('cloud provisioning checks native plugin identity before managed setup', posix, t => {
  const {home, cwd, env, root} = fixture(t);
  const script = fileURLToPath(new URL('../../scripts/setup-codex-cloud.mjs', import.meta.url));
  const plugin = fileURLToPath(new URL('./', import.meta.url));
  const codex = join(home, 'codex');
  const bin = join(home, 'bin');
  mkdirSync(bin);
  writeFileSync(join(bin, 'entire'), '#!/bin/sh\nexit 0\n', {mode:0o700});
  writeFileSync(codex, `#!${process.execPath}
const fs = require('node:fs');
const plugin = ${JSON.stringify(plugin)};
const args = process.argv.slice(2);
if (args.join(' ') === 'plugin marketplace add ' + process.cwd()) {
  fs.writeFileSync(process.env.HOME + '/registered', '');
} else if (args.join(' ') === 'plugin add entire-cli@entire-cli --json' &&
           fs.existsSync(process.env.HOME + '/registered')) {
  const version = JSON.parse(fs.readFileSync(plugin + 'plugin.json')).version;
  console.log(JSON.stringify({pluginId:'entire-cli@entire-cli', installedPath:plugin,
    version:process.env.BAD_VERSION || version}));
} else process.exit(1);
`, {mode:0o700});
  const run = bad => execFileSync(process.execPath, [script, codex], {cwd, stdio:'pipe',
    env:{...env, CODEX_HOME:join(home, 'profile'), PATH:bin, BAD_VERSION:bad}});
  assert.throws(() => run('invalid'), /does not match/);
  assert.equal(existsSync(join(root, 'cloud-auto')), false);
  assert.equal(JSON.parse(run()).setup.preserved, true);
  assert.equal(JSON.parse(run()).setup.cloudAuto, true);
});

test('cancel, bad pins and symlinked destinations never download', posix, async t => {
  const {home, cwd, env, root} = fixture(t);
  const fail = () => assert.fail('unexpected download');
  assert.deepEqual(await setup(env, cwd, () => false, signal, fail), {cancelled: true});
  assert.equal(existsSync(root), false);
  await assert.rejects(setup({...env, ENTIRE_PLUGIN_CLI_VERSION: '../bad'}, cwd, fail, signal, fail), /VERSION/);
  symlinkSync(home, root);
  await assert.rejects(setup(env, cwd, fail, signal, fail), /Unsafe/);
});

const managedCLI = `#!/bin/sh
if [ "$2" = "--print-stored-binary" ]; then
  echo '""'
else
  echo '{}'
fi
`;

test('managed pair survives a failed update and a pinned reinstallation', posix, async t => {
  const {home, cwd, env, root} = fixture(t);
  writeFileSync(join(home, 'entire'), managedCLI);
  writeFileSync(join(home, 'git-remote-entire'), 'helper');
  const archive = (...files) => execFileSync('/usr/bin/tar', ['-czf', '-', ...files], {cwd: home, env: {PATH: '/usr/bin:/bin'}});
  const install = fetch => setup(env, cwd, () => true, signal, fetch);
  const {bin} = await install(() => archive('entire', 'git-remote-entire'));
  assert.equal(bin, join(root, 'current'));
  const first = readlinkSync(bin);
  assert.equal(installed(env, cwd).binary.file, join(root, first, 'entire'));
  assert.equal((await install(() => assert.fail('duplicate download'))).unchanged, true);
  env.ENTIRE_PLUGIN_CLI_VERSION = '1.2.4';
  await assert.rejects(install(() => archive('entire')));
  assert.equal(readlinkSync(bin), first);
  assert.equal(readFileSync(join(bin, 'git-remote-entire'), 'utf8'), 'helper');
  await install(() => archive('entire', 'git-remote-entire'));
  const previous = readlinkSync(bin);
  assert.notEqual(previous, first);
  assert.ok(existsSync(join(root, first, 'entire')));
  const fake = 'v1.2.0-abcdef';
  symlinkSync(home, join(root, fake));
  writeFileSync(join(root, 'checked-' + fake), '');
  const extra = 'v1.2.0-abcxyz';
  mkdirSync(join(root, extra), {mode:0o700});
  writeFileSync(join(root, extra, 'keep'), '');
  writeFileSync(join(root, 'checked-' + extra), '');
  env.ENTIRE_PLUGIN_CLI_VERSION = '1.2.5';
  await install(() => archive('entire', 'git-remote-entire'));
  assert.ok(!existsSync(join(root, first)));
  assert.ok(!existsSync(join(root, 'retired-' + first)));
  assert.ok(existsSync(join(root, previous, 'entire')));
  assert.ok(existsSync(join(root, extra, 'keep')));
  assert.equal(readlinkSync(join(root, fake)), home);
  assert.ok(existsSync(join(home, 'entire')));
  assert.ok(existsSync(join(bin, 'entire')));
});

test('cleanup preserves releases referenced by a CLI pin or selection and fails closed', posix, async t => {
  const {home, cwd, env, root} = fixture(t);
  writeFileSync(join(home, 'entire'), `#!${process.execPath}
if (process.argv[3] !== '--print-stored-binary' || process.env.FAIL) process.exit(1);
console.log(JSON.stringify(process.env.TEST_PIN || ''));`);
  writeFileSync(join(home, 'git-remote-entire'), 'helper');
  const data = execFileSync('/usr/bin/tar', ['-czf', '-', 'entire', 'git-remote-entire'], {cwd:home});
  const install = async version => {
    env.ENTIRE_PLUGIN_CLI_VERSION = version;
    const {bin} = await setup(env, cwd, () => true, signal, () => data);
    return join(root, readlinkSync(bin), 'entire');
  };
  const pinned = await install('1.0.0');
  env.TEST_PIN = pinned;
  const selected = await install('1.0.1');
  const third = await install('1.0.2');
  assert.ok(existsSync(pinned));
  symlinkSync(selected, join(root, 'selected'));
  // A selection arriving during an update must also survive cleanup.
  const update = version => {
    env.ENTIRE_PLUGIN_CLI_VERSION = version;
    const link = join(root, 'selected');
    rmSync(link);
    return setup(env, cwd, () => true, signal, () => {
      symlinkSync(selected, link);
      return data;
    });
  };
  await update('1.0.3');
  assert.ok(existsSync(selected));
  env.FAIL = '1';
  await update('1.0.4');
  assert.ok(existsSync(third));
  delete env.FAIL;
  await update('1.0.5');
  assert.ok(!existsSync(third));
  assert.ok(existsSync(pinned));
  assert.ok(existsSync(selected));
});

test('unversioned setup uses stable metadata and validates GitHub fallback', posix, async t => {
  const {env, cwd} = fixture(t);
  delete env.ENTIRE_PLUGIN_CLI_VERSION;
  const stable = {channel: 'stable', version: '1.2.3', tag: 'v1.2.3'};
  for (const [manifest, fallback, expected] of [
    [stable, null, '1.2.3'],
    [{...stable, tag: 'v1.2.4'}, 'v2.0.0', '2.0.0'],
    [{channel:'nightly'}, 'v1.2.3-beta', null],
    [null, '../escape', null]
  ]) {
    const calls = [];
    const get = async url => {
      calls.push(url);
      if (url.endsWith('stable.json')) return manifest ? JSON.stringify(manifest) : 'bad JSON';
      assert.equal(url, 'https://api.github.com/repos/entireio/cli/releases/latest');
      return JSON.stringify({tag_name:fallback});
    };
    const probe = async version => { throw Error('resolved ' + version); };
    await assert.rejects(setup(env, cwd, () => true, signal, probe, get),
      {message: expected ? 'resolved ' + expected : 'Unknown stable version.'});
    assert.equal(calls[0], 'https://install.entire.com/channels/stable.json');
    assert.equal(calls.length, fallback ? 2 : 1);
  }
});

test('cloud sessions reuse the checked pair and respect an explicit version change', posix, async t => {
  const {home, cwd, env} = fixture(t);
  delete env.ENTIRE_PLUGIN_CLI_VERSION;
  delete env.ENTIRE_TOKEN_STORE;
  env.ENTIRE_CODEX_CLOUD = '1';
  writeFileSync(join(home, 'entire'), managedCLI);
  writeFileSync(join(home, 'git-remote-entire'), 'helper');
  const archive = execFileSync('/usr/bin/tar', ['-czf', '-', 'entire', 'git-remote-entire'],
    {cwd:home, env:{PATH:'/usr/bin:/bin'}});
  let checks = 0;
  const install = () => setup(env, cwd, () => true, signal, () => archive, () => {
    checks++;
    return JSON.stringify({channel:'stable', version:'1.2.3', tag:'v1.2.3'});
  }, true);
  await install();
  await install();
  assert.equal(checks, 1);
  const stamp = join(home, '.entire-codex-bin', 'checked-' + readlinkSync(join(home, '.entire-codex-bin/current')));
  const previous = new Date(Date.now() - 2 * 86400000);
  utimesSync(stamp, previous, previous);
  await install();
  assert.equal(checks, 2, 'older CLI gets a daily check');
  writeFileSync(join(home, '.entire-codex-bin/current/entire'), '#!/bin/sh\necho --codex-capture\n');
  utimesSync(stamp, previous, previous);
  await install();
  assert.equal(checks, 2, 'compatible CLI waits a week');
  assert.equal(installed(env, cwd).binary.env.ENTIRE_TOKEN_STORE, 'file');
  env.ENTIRE_PLUGIN_CLI_VERSION = '1.2.4';
  assert.equal((await install()).version, '1.2.4');
  assert.ok(existsSync(stamp));
  env.ENTIRE_PLUGIN_CLI_VERSION = '1.2.5';
  assert.equal((await install()).version, '1.2.5');
  assert.ok(!existsSync(stamp));
});

test('all bundled hooks forward stdin without MCP and honor capture opt-out', posix, t => {
  const {home, cwd, env} = fixture(t);
  // Ship only hook dependencies into this fixture, without mcp.json or server.mjs.
  const source = new URL('./skills/entire-cli/scripts/', import.meta.url);
  const dir = join(home, 'hooks');
  mkdirSync(dir);
  for (const file of ['hook.mjs', 'codex.mjs', 'managed.mjs', 'setup.mjs', 'lifecycle.mjs']) {
    copyFileSync(new URL(file, source), join(dir, file));
  }
  const script = join(dir, 'hook.mjs');
  const payload = JSON.stringify({hook_event_name:'UserPromptSubmit', prompt:'test'});
  const run = (verb, input) => execFileSync(process.execPath, [script, verb], {
    cwd, env, input, encoding:'utf8'
  });
  assert.equal(run('user-prompt-submit', payload), '');
  const bin = join(home, 'bin');
  mkdirSync(bin);
  env.PATH = bin;
  writeFileSync(join(bin, 'entire'), `#!${process.execPath}
if (process.env.COUNT) {
  require('node:fs').appendFileSync(process.env.COUNT, process.argv.slice(2).join(' ') + '\\n');
  if (process.env.ENTIRE_PLUGIN_HOOK_PROBE === 'codex') {
    console.log('false');
    process.exit(0);
  }
}
const input = require('node:fs').readFileSync(0, 'utf8');
console.log(JSON.stringify({args:process.argv.slice(2), input}));
if (process.env.FAIL) process.exitCode = 1;
`, {mode:0o700});
  env.COUNT = join(home, 'calls');
  assert.equal(run('post-tool-use', '{}'), '');
  assert.equal(readFileSync(env.COUNT, 'utf8'), 'hooks --print-binary\n');
  delete env.COUNT;
  const expected = verb => ['hooks','codex','--plugin-capture','--scope=user/v1',verb];
  const {hooks} = JSON.parse(readFileSync(new URL('hooks/hooks.json', import.meta.url), 'utf8'));
  for (const [event, groups] of Object.entries(hooks)) {
    const verb = groups[0].hooks[0].command.split(' ').at(-1);
    const sources = event === 'SessionStart' ? ['startup', 'resume'] : [undefined];
    for (const source of sources) {
      const input = JSON.stringify({hook_event_name:event, session_id:'fixture', source});
      assert.deepEqual(JSON.parse(run(verb, input)), {args:expected(verb), input});
    }
  }
  env.ENTIRE_CODEX_CAPTURE = 'off';
  assert.equal(run('user-prompt-submit', payload), '');
  delete env.ENTIRE_CODEX_CAPTURE;
  env.ENTIRE_CODEX_CLOUD = '1';
  const start = JSON.stringify({hook_event_name:'SessionStart', source:'startup'});
  assert.deepEqual(JSON.parse(run('session-start', start)), {args:expected('session-start'), input:start});
  env.FAIL = '1';
  assert.equal(run('user-prompt-submit', payload), '');
});

test('trusted setup selects a binary for later shells and scopes cloud automation to this HOME', posix, async t => {
  const {env, cwd, home} = fixture(t);
  delete env.ENTIRE_TOKEN_STORE;
  const file = join(home, 'external-cli');
  writeFileSync(file, '#!/bin/sh\necho "{}"\n', {mode:0o700});
  await configure(env, cwd, ['--binary', file]);
  assert.equal(installed(env, cwd).binary.file, file);
  assert.equal((await configure(env, cwd, ['--cloud-auto'])).preserved, true);
  assert.equal(installed(env, cwd).binary.env.ENTIRE_TOKEN_STORE, 'file');
  assert.equal(installed({...env, ENTIRE_CODEX_CLOUD:'0'}, cwd).binary.env.ENTIRE_TOKEN_STORE, undefined);
  await configure(env, cwd, ['--cloud-off']);
  assert.equal(installed(env, cwd).binary.env.ENTIRE_TOKEN_STORE, undefined);
  await configure(env, cwd, ['--clear-binary']);
  assert.throws(() => installed(env, cwd), /unavailable/);
  await assert.rejects(configure(env, cwd, ['--binary','./entire']), /absolute/);
});
