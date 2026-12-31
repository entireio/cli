import test from 'node:test';
import assert from 'node:assert/strict';
import {mkdtempSync, mkdirSync, realpathSync, rmSync, symlinkSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {delimiter, join} from 'node:path';
import {PassThrough} from 'node:stream';
import {auth, client, discover, installed, login, preview, status, stream} from './skills/entire-cli/scripts/codex.mjs';

const id = '11111111-aaaa-4aaa-8aaa-111111111111';
const url = 'https://entire.com/gh/demo/widget/live/' + id;
const posix = {skip: process.platform === 'win32', timeout: 5000};

// The only executable on this synthetic PATH is the test double. No access
// to inherited tokens, network, keychains, real session files or user config.
function fixture(t) {
  const dir = realpathSync(mkdtempSync(join(tmpdir(), 'entire-runtime-')));
  t.after(() => rmSync(dir, {recursive: true, force: true}));
  const file = join(dir, 'entire');
  writeFileSync(file, `#!${process.execPath}
const args = process.argv.slice(2).join(' ');
if (args === 'login --device') {
  console.log('Device code: PRIVATE\\nLogin URL:\\n  ' + process.env.TEST_URL);
} else if (args === 'stream attach codex:${id}') {
  process.on('SIGTERM', () => process.exit(0));
  setInterval(() => {}, 1000);
  console.log('PRIVATE');
  console.log('entire stream: live: session ${id} at ${url} (Codex)');
} else {
  console.error('PRIVATE');
  process.exit(2);
}`, {mode: 0o700});
  const binary = discover({PATH: dir, CODEX_THREAD_ID: id, HOME: dir,
    TEST_URL: 'https://entire.com/cli/auth?user_code=PRIVATE'});
  const data = {
    status: {enabled: true},
    session: {agent: 'Codex', status: 'active', session_id: id,
      worktree_path: process.cwd(), resolution: 'caller-env'},
    auth: {logged_in: true, user: 'demo', context: 'demo', server: 'auth.entire.io', token: 'PRIVATE'},
    repo: {repoId: 'id', private: true, repo: 'gh/demo/widget', apiUrl: 'https://api.entire.io'},
    stream: {sessions: []},
    'redaction-config': {user_rules_checked: true, scanners: {betterleaks: true}, user_rules: ['PRIVATE']}
  };
  return {binary, data, json: key => structuredClone(data[key]),
    run: args => args[0] === 'stream' ? 'entire-stream 0.3.0 (b040ad2c6294)' :
      'Codex <agent>:<session-id> whole session so far with built-in, repository, and user redaction rules applied. It runs in the foreground.'};
}

test('rejects checkout executables, relative overrides and symlink aliases', posix, t => {
  const {file, env} = fixture(t).binary;
  const repo = join(env.HOME, 'checkout');
  mkdirSync(repo);
  mkdirSync(join(repo, '.git'));
  const local = join(repo, 'entire');
  writeFileSync(local, 'exit 1', {mode: 0o700});
  const link = join(env.HOME, 'alias');
  symlinkSync(local, link);
  assert.equal(discover({PATH: ['.', repo, env.HOME].join(delimiter)}, repo).file, file);
  assert.throws(() => discover({...env, ENTIRE_CODEX_BIN: link}, repo), /checkout/);
  assert.throws(() => discover({...env, ENTIRE_CODEX_BIN: './entire'}, repo), /absolute/);
});

test('failed authentication is unknown and never prints stderr', posix, t => {
  const cli = fixture(t);
  assert.throws(() => auth(client(cli.binary)), e => /unknown/.test(e.message) && !e.message.includes('PRIVATE'));
  cli.data.auth = {logged_in: false};
  assert.deepEqual(auth(cli), {loggedIn: false});
});

test('device URL goes only to browser and login is rechecked', posix, async t => {
  const cli = fixture(t);
  const events = [];
  await login(cli, value => value === cli.binary.env.TEST_URL, event => events.push(event));
  assert.equal(events.at(-1).loggedIn, true);
  assert.doesNotMatch(JSON.stringify(events), /PRIVATE/);
  cli.binary.env.TEST_URL = 'https://entire.com.example.org/cli/auth?user_code=PRIVATE';
  await assert.rejects(login(cli, () => assert.fail('unexpected browser launch')), /incomplete/);
});

test('closing the host prompt after device approval reports the verified login', posix, async t => {
  const cli = fixture(t);
  const events = [];
  // The fixture CLI exits successfully before the host prompt is dismissed.
  const dismiss = () => new Promise(resolve => setTimeout(() => resolve(false), 150));
  await login(cli, dismiss, event => events.push(event));
  assert.deepEqual(events.map(event => event.loggedIn), [true]);
  cli.data.auth = {logged_in:false};
  await assert.rejects(login(cli, dismiss, () => assert.fail('unexpected success')), /not verified/);
});

for (const [name, change] of Object.entries({
  fallback: c => c.data.session.resolution = 'worktree',
  other: c => c.data.session.session_id = 'other',
  ended: c => c.data.session.status = 'ended',
  loggedOut: c => c.data.auth.logged_in = false,
  ignored: c => c.data.status.user_settings_ignored = ['pii'],
  customHost: c => c.data.repo.apiUrl = 'https://entire.io.example.org',
  visibility: c => delete c.data.repo.private,
  credentials: c => c.data.repo.apiUrl = 'https://demo:pass@host/',
  override: c => c.binary.env.ENTIRE_STREAM_API = 'https://host/',
  build: c => c.run = () => 'unknown',
  warnings: c => c.data['redaction-config'].warnings = ['PRIVATE'],
  unchecked: c => c.data['redaction-config'].user_rules_checked = false,
  disabled: c => c.data['redaction-config'].scanners = {},
  malformed: c => c.data.stream.sessions = [{}],
  duplicate: c => c.data.stream.sessions.push({sessionId: id, agent: 'Codex'})
})) {
  test('stream refuses ' + name, posix, t => {
    const cli = fixture(t);
    change(cli);
    assert.throws(() => preview(cli));
  });
}

test('wrong confirmation cancels without upload', posix, async t => {
  const input = new PassThrough();
  const events = [];
  await stream(fixture(t), input, event => {
    events.push(event);
    if (event.preview) setImmediate(() => input.write('yes\n'));
  });
  assert.equal(events.at(-1).cancelled, true);
});

test('rechecks rule contents even when counts match', posix, async t => {
  const cli = fixture(t);
  const input = new PassThrough();
  await assert.rejects(stream(cli, input, event => {
    cli.data['redaction-config'].user_rules = ['another'];
    setImmediate(() => input.write(event.confirm + '\n'));
  }), /scope changed/);
});

for (const stop of ['stop', 'EOF']) {
  test('verified foreground stream stops on ' + stop, posix, async t => {
    const input = new PassThrough();
    const events = [];
    await stream(fixture(t), input, event => {
      events.push(event);
      if (event.preview) setImmediate(() => input.write(event.confirm + '\n'));
      if (event.streaming) stop === 'stop' ? input.write('stop\n') : input.end();
    });
    assert.equal(events[1].link, url);
    assert.equal(events.at(-1).localUploadStopped, id);
    assert.doesNotMatch(JSON.stringify(events), /PRIVATE/);
  });
}

test('capture lists user and project hooks once and distinguishes plugin health', () => {
  const data = {enabled:true, enabled_by:'global', agents:[], user_hooks:['Codex']};
  const cli = {json: () => data};
  assert.deepEqual(status(cli).agents, ['Codex']);
  assert.deepEqual(status(cli).projectAgents, []);
  data.agents = ['Codex', 'Pi'];
  assert.deepEqual(status(cli).agents, ['Codex', 'Pi']);
  data.agents = [];
  data.user_hooks = [];
  for (const report of ['Codex plugin selected but disabled in user settings.',
    'Codex plugin selected. No recent plugin hook confirmed in the past 14 days.',
    'Codex plugin selected. No plugin hook seen yet.']) {
    data.plugin_capture = report;
    assert.deepEqual(status(cli).agents, []);
  }
  data.plugin_capture = 'Codex plugin selected. Last hook seen 2026-12-27T22:56:57Z. Check /hooks for event coverage.';
  assert.deepEqual(status(cli).agents, []);
  data.plugin_capture = 'Localized report';
  data.recent_plugin_agents = ['Codex'];
  assert.deepEqual(status(cli).agents, ['Codex']);
  data.enabled = false;
  assert.deepEqual(status(cli).agents, []);
});

test('capture reports only recognized Cloud evidence and never infers a recorded agent', () => {
  const data = {enabled:true, codex_hooks:{state:'trust_review_needed'}};
  const cli = {json: () => data};
  assert.ok(!('codexCloudState' in status(cli)));
  for (const state of ['active', 'recorded', 'unobserved', 'ended', 'profile_mismatch', 'PRIVATE']) {
    data.codex_cloud = {state, message:'PRIVATE'};
    const result = status(cli);
    assert.equal(result.codexCloudState, state === 'PRIVATE' ? 'unknown' : state);
    assert.equal(result.codexHookIssue, 'trust_review_needed');
    assert.deepEqual(result.agents, []);
    assert.doesNotMatch(JSON.stringify(result), /PRIVATE/);
  }
});

test('reports hook discovery issues without returning prompts or full paths', posix, t => {
  const cli = fixture(t);
  cli.data.status.codex_hooks = {state: 'worktree_path_not_discovered', discovered_path: 'PRIVATE'};
  cli.data.status.active_sessions = [{prompt: 'PRIVATE'}];
  assert.equal(status(cli).codexHookIssue, 'worktree_path_not_discovered');
  assert.doesNotMatch(JSON.stringify(status(cli)), /PRIVATE/);
});

test('desktop discovery and the global hook pin work with an empty PATH', posix, async t => {
  const {installed} = await import('./skills/entire-cli/scripts/codex.mjs');
  const {env, file} = fixture(t).binary;
  const bin = join(env.HOME, '.local', 'bin');
  mkdirSync(bin, {recursive: true});
  writeFileSync(join(bin, 'entire'), `#!${process.execPath}
console.log(JSON.stringify({user_hooks_binary:process.env.TEST_PIN}));`, {mode: 0o700});
  assert.equal(installed({...env, PATH: '', TEST_PIN: file}).binary.file, file);
  assert.equal(installed({...env, PATH: ''}).binary.file, join(bin, 'entire'));
  assert.throws(() => installed({...env, PATH: '', TEST_PIN: './unsafe'}), /absolute/);
});

test('status errors block preview even with working redaction settings', posix, t => {
  const cli = fixture(t);
  for (const error of ['not set up', 'not a git repository', 'failed to load settings: PRIVATE']) {
    cli.data.status = {error};
    assert.ok(status(cli).error);
    assert.doesNotMatch(status(cli).error, /PRIVATE/);
    assert.throws(() => preview(cli), /Capture status unavailable/);
  }
});

test('stream compatibility checks the stable release and installed attach guidance', posix, t => {
  const cli = fixture(t);
  const help = cli.run(['agent-help']);
  cli.run = args => args[0] === 'stream' ? 'entire-stream 0.3.1 (1234abcd5678)' : help;
  assert.equal(preview(cli).scope.version, 'entire-stream 0.3.1 (1234abcd5678)');
  for (const missing of ['Codex', 'and user', 'in the foreground', '<agent>:<session-id>']) {
    cli.run = args => args[0] === 'stream' ? 'entire-stream 0.3.1 (1234abcd5678)' : help.replace(missing, '');
    assert.throws(() => preview(cli), /attach and redaction/);
  }
  for (const version of ['0.2.9 (1234abcd5678)', 'dev', '0.3.1-rc1 (1234abcd5678)',
    '0.3.1', '0.3.1 (1234)', '0.4.0 (1234abcd5678)', '1.0.0 (1234abcd5678)']) {
    cli.run = args => args[0] === 'stream' ? 'entire-stream ' + version : help;
    assert.throws(() => preview(cli), /stable entire-stream/);
  }
});

test('device login binds the approval link to its own challenge', posix, async t => {
  const cli = fixture(t);
  cli.binary.env.TEST_URL = 'https://entire.com/cli/auth?user_code=DIFFERENT';
  let prompted = false;
  await assert.rejects(login(cli, () => { prompted = true; }), /incomplete/);
  assert.equal(prompted, false);
  cli.binary.env.TEST_URL = 'https://entire.com/cli/auth';
  await login(cli, async value => value === 'https://entire.com/cli/auth?user_code=PRIVATE', () => {});
});

test('pinned CLI wins on the child PATH without exposing sibling executables', posix, t => {
  const {env, cwd} = fixture(t).binary;
  const dir = join(env.HOME, 'custom');
  mkdirSync(dir);
  const pin = join(dir, 'custom-entire');
  writeFileSync(pin, '#!/bin/sh\nexit 0', {mode:0o700});
  const child = installed({...env, ENTIRE_CODEX_BIN:pin}, cwd).binary.env;
  assert.equal(discover({...child, ENTIRE_CODEX_BIN:''}, cwd).file, pin);
  assert.ok(!child.PATH.split(delimiter).includes(dir));
  writeFileSync(join(child.PATH.split(delimiter)[0], 'git'), '');
  assert.throws(() => installed({...env, ENTIRE_CODEX_BIN:pin}, cwd), /Unsafe/);
});

test('dotfiles checkout still permits pin alignment and upload lifecycle markers', posix, async t => {
  const {env, cwd, file} = fixture(t).binary;
  mkdirSync(join(env.HOME, '.git'));
  const {managedRoot, privateRoot} = await import('./skills/entire-cli/scripts/managed.mjs');
  const {watchSession, endSession} = await import('./skills/entire-cli/scripts/lifecycle.mjs');
  assert.throws(() => privateRoot(env.HOME, cwd), /checkout/);
  const root = managedRoot(env.HOME, cwd);
  t.after(() => rmSync(root, {recursive:true, force:true}));
  const cli = installed({...env, PATH:'', ENTIRE_CODEX_BIN:file}, cwd);
  assert.equal(discover({...cli.binary.env, ENTIRE_CODEX_BIN:''}, cwd).file, file);
  await new Promise(resolve => {
    const dispose = watchSession(cli.binary, resolve);
    t.after(dispose);
    endSession(env.HOME, cwd, id);
  });
});

test('hook discovery uses a healthy pin and falls back on timeout or a vanished pin', posix, t => {
  const {env, cwd, file} = fixture(t).binary;
  const pin = join(env.HOME, 'pinned');
  writeFileSync(pin, '#!/bin/sh\nexit 0', {mode:0o700});
  writeFileSync(file, `#!${process.execPath}
if (process.argv.slice(2).join(' ') !== 'hooks --print-binary') process.exit(1);
if (process.env.STALL) setTimeout(() => {}, 30000);
console.log(JSON.stringify(process.env.PIN));
`);
  assert.equal(installed({...env, PIN:pin}, cwd, true).binary.file, pin);
  assert.equal(installed({...env, PIN:pin, STALL:'1'}, cwd, true).binary.file, file);
  rmSync(pin);
  assert.equal(installed({...env, PIN:pin}, cwd, true).binary.file, file);
});

test('negative hook probe skips dispatch and is rechecked on the next event', posix, t => {
  const {env, cwd, file} = fixture(t).binary;
  writeFileSync(file, `#!${process.execPath}
if (process.env.ENTIRE_PLUGIN_HOOK_PROBE !== 'codex') process.exit(1);
console.log(JSON.stringify(process.env.ALLOW ? '' : false));`);
  assert.equal(installed(env, cwd, true), null);
  assert.equal(installed({...env, ALLOW:'1'}, cwd, true).binary.file, file);
});
