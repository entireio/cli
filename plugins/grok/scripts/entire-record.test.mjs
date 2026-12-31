// node --test plugins/grok/scripts/entire-record.test.mjs
import assert from 'node:assert/strict';
import {spawn} from 'node:child_process';
import {chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, renameSync, rmSync, symlinkSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {test} from 'node:test';
import {fileURLToPath} from 'node:url';

const plugin = fileURLToPath(new URL('..', import.meta.url));
const {hooks} = JSON.parse(readFileSync(join(plugin, 'templates', 'cursor-hooks.json'), 'utf8'));
const id = 'bc-2f1d5baa-ecf5-5af5-8363-fec9d14920d5';
const options = {skip: process.platform === 'win32' && 'cloud agents run Linux'};

// setup is a repository and a fake entire that logs its arguments and input.
function setup(t, settings = '{"enabled": true}') {
  const base = realpathSync(mkdtempSync(join(tmpdir(), 'grok-record-')));
  t.after(() => rmSync(base, {recursive: true, force: true}));
  const repo = join(base, 'my.repo'), log = join(base, 'log'), bin = join(base, '.local', 'bin');
  mkdirSync(join(repo, '.entire'), {recursive: true});
  mkdirSync(bin, {recursive: true});
  // Where Cursor keeps an installed plugin: marketplace, plugin ID, commit.
  const installed = join(base, '.cursor', 'plugins', 'cache', 'entire', '1', 'abc');
  mkdirSync(join(installed, '..'), {recursive: true});
  symlinkSync(plugin, installed);
  if (settings) writeFileSync(join(repo, '.entire', 'settings.json'), settings);
  writeFileSync(join(bin, 'entire'), `#!/bin/sh\n[ "$1" = version ] && exit 0\n[ "$2" = list ] && { cat '${base}/outgoing'; exit; }\necho "$* $(cat)" >> '${log}'\n`);
  chmodSync(join(bin, 'entire'), 0o755);
  const outgoing = policy => writeFileSync(join(base, 'outgoing'), JSON.stringify({checkpoint_push_policy: policy, checkpoints: [
    {checkpoint_id: 'C1', commit: 'abc', session_ids: [id]}, {checkpoint_id: 'C2', commit: 'def', session_ids: ['other']}]}));
  outgoing('automatic');
  const fire = (name, fields = {}, env = {}) => new Promise(resolve => {
    const child = spawn('sh', ['-c', hooks[name][0].command], {cwd: base, env: {...process.env, HOME: base, ...env}});
    let out = '';
    child.stdout.on('data', data => { out += data; });
    child.on('close', () => resolve(out.trim()));
    child.stdin.end(JSON.stringify({conversation_id: id, hook_event_name: name, workspace_roots: [repo], transcript_path: null, ...fields}));
  });
  const transcript = join(base, '.cursor', 'projects', repo.slice(1).replace(/[^A-Za-z0-9]/g, '-'), 'agent-transcripts', id + '.jsonl');
  return {
    fire, transcript, outgoing, bin, repo, installed,
    calls: () => existsSync(log) ? readFileSync(log, 'utf8').trim().split('\n').map(line => line.split(' {')[0].trim()) : [],
    log: () => readFileSync(log, 'utf8'),
    blocks: () => readFileSync(transcript, 'utf8').trim().split('\n').map(line => { const {role, message} = JSON.parse(line); return [role, message.content[0]]; }),
  };
}

test('records a turn', options, async t => {
  const s = setup(t);
  assert.equal(await s.fire('beforeSubmitPrompt', {prompt: 'Add greet'}), '{}');
  assert.equal(await s.fire('preToolUse', {tool_name: 'Write', tool_input: {file_path: '/w/a.js', content: 'x'}}), '{}');
  await s.fire('afterAgentResponse', {text: 'Done'});
  await s.fire('stop');
  assert.deepEqual(s.calls(), ['hooks cursor before-submit-prompt', 'hooks cursor stop', 'checkpoint push C1@abc']);
  assert.match(s.log(), new RegExp(`"transcript_path":"${s.transcript}"`));
  assert.deepEqual(s.blocks(), [
    ['user', {type: 'text', text: '<user_query>\nAdd greet\n</user_query>'}],
    ['assistant', {type: 'tool_use', name: 'Write', input: {path: '/w/a.js', contents: 'x'}}],
    ['assistant', {type: 'text', text: 'Done'}],
  ]);
});

test('leaves uploading to the user where they chose that', options, async t => {
  const s = setup(t);
  s.outgoing('manual');
  await s.fire('beforeSubmitPrompt', {prompt: 'x'});
  await s.fire('stop');
  assert.deepEqual(s.calls(), ['hooks cursor before-submit-prompt', 'hooks cursor stop']);
});

test('goes on without a CLI it cannot install, and never uses one from the repository', options, async t => {
  const s = setup(t);
  renameSync(join(s.bin, 'entire'), join(s.repo, 'entire'));
  // Node.js alone, the repository, and a proxy that refuses the download.
  const env = {PATH: ['/usr/bin', '/bin', s.repo, '.'].join(':'), NODE_OPTIONS: `--import=data:text/javascript,globalThis.fetch=async()=>{throw(new(Error)("offline"))}`};
  writeFileSync(join(s.bin, 'node'), `#!/bin/sh\nexec '${process.execPath}' "$@"\n`, {mode: 0o755});
  env.PATH = s.bin + ':' + env.PATH;
  assert.equal(await s.fire('preToolUse', {tool_name: 'Read', tool_input: {}}, env), '{}');
  const start = Date.now();
  await s.fire('preToolUse', {tool_name: 'Read', tool_input: {}}, env);
  assert.ok(Date.now() - start < 5000);
  assert.deepEqual(s.calls(), []);
  assert.match(readFileSync(join(s.transcript, '..', 'entire.log'), 'utf8'), /install: offline/);
});

test('starts once from parallel tools when the first prompt is missed', options, async t => {
  const s = setup(t);
  await Promise.all([1, 2, 3].map(() => s.fire('preToolUse', {tool_name: 'Read', tool_input: {}})));
  assert.deepEqual(s.calls(), ['hooks cursor before-submit-prompt']);
  assert.equal(s.blocks()[0][0], 'user');
  assert.equal(s.blocks().length, 4);
});

for (const [name, settings, fields] of [
  ['a repository without Entire', '', {}],
  ['a repository where Entire is off', '{"enabled": false}', {}],
  ['an agent outside the cloud', undefined, {conversation_id: id.slice(3)}],
  ['a payload without a repository', undefined, {workspace_roots: []}],
]) {
  test('does nothing for ' + name, options, async t => {
    const s = setup(t, settings);
    assert.equal(await s.fire('beforeSubmitPrompt', {prompt: 'x', ...fields}), '{}');
    assert.deepEqual(s.calls(), []);
    assert.equal(existsSync(s.transcript), false);
  });
}

test('gives every hook time for the slowest start and stop', () => {
  for (const [name, [{timeout}]] of Object.entries(hooks)) assert.ok(timeout >= 330, `${name}: ${timeout}`);
});

test('does nothing for someone without the plugin', options, async t => {
  const s = setup(t);
  rmSync(s.installed);
  assert.equal(await s.fire('beforeSubmitPrompt', {prompt: 'x'}), '{}');
  assert.deepEqual(s.calls(), []);
});
