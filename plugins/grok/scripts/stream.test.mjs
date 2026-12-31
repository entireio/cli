// node --test plugins/grok/scripts/stream.test.mjs
import assert from 'node:assert/strict';
import {spawn, spawnSync} from 'node:child_process';
import {chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, realpathSync, rmSync, symlinkSync, writeFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {join} from 'node:path';
import {test} from 'node:test';
import {setTimeout as sleep} from 'node:timers/promises';
import {fileURLToPath} from 'node:url';

const script = fileURLToPath(new URL('./stream.mjs', import.meta.url));
const id = '01a2c884-bc1e-7363-8f1f-3fa1dfee701c';
const START = 'entire stream attach --detach grok:this-session';
const skip = process.platform === 'win32' && 'not available on Windows';

// setup is a repository, a fake entire (it logs a line per attach that started
// or stopped) and a shell named grok to run Grok's commands under.
function setup(t) {
  const base = realpathSync(mkdtempSync(join(tmpdir(), 'grok-plugin-')));
  t.after(() => rmSync(base, {recursive: true, force: true}));
  const dir = name => { mkdirSync(join(base, name), {recursive: true}); return join(base, name); };
  const repo = dir('repo'), bin = dir('bin'), data = join(base, 'data'), log = join(base, 'log');
  dir('repo/.git');
  writeFileSync(log, '');
  symlinkSync(process.execPath, join(base, 'grok'));
  writeFileSync(join(base, 'user'), 'octocat');
  const executable = (file, text) => { writeFileSync(file, text); chmodSync(file, 0o755); };
  executable(join(bin, 'entire'), `#!/bin/sh
case "$*" in
'stream attach -h') echo 'attach grok:<session-id> with built-in, repository, and user redaction rules applied' >&2;;
'auth status --json') echo '{"logged_in":true,"user":"'$(cat ${base}/user)'","context":"main","server":"us.auth.entire.io"}';;
'repo view --json') echo '{"repoId":"r1","repo":"gh/octo/demo","private":false,"apiUrl":"https://api.entire.io"}';;
'redaction-config --json') echo '{"user_rules_checked":true,"scanners":{"betterleaks":true},"inline":{"a":"b"},"user_rules":["x"],"pii":{"enabled":false}}';;
'stream attach grok:${id}')
  [ -e ${base}/broken ] && { echo 'no such Grok session' >&2; exit 1; }
  echo started >> ${log}; trap 'echo stopped >> ${log}; exit 0' TERM
  echo 'entire stream: live: session ${id} at https://entire.com/live/1 (Grok)'
  while :; do sleep 0.1; done;;
*) echo "unexpected $*" >&2; exit 2;;
esac
`);
  const env = {PATH: bin + ':/usr/bin:/bin', HOME: base, GROK_PLUGIN_DATA: data};
  const event = extra => JSON.stringify({sessionId: id, cwd: repo, permissionMode: 'default', toolInput: {command: START, timeout: 9}, ...extra});
  const run = (args, input) => spawnSync(process.execPath, [script, ...args], {env, input, encoding: 'utf8'});
  return {
    base, bin, data, repo, env, executable,
    log: () => readFileSync(log, 'utf8'),
    hook(extra) {
      const {stdout} = run(['hook'], event(extra));
      return stdout ? JSON.parse(stdout) : undefined;
    },
    hookCommand(command) { return this.hook({toolInput: {command}}).hookSpecificOutput.updatedInput.command; },
    endSession: () => run(['session-end'], event()),
    // Runs a command as Grok does: in a shell under a process named grok,
    // which stays until quit.
    grok(command) {
      const child = spawn(join(base, 'grok'), ['-e', `
        const {spawn} = require('node:child_process');
        spawn('/bin/sh', ['-c', process.argv[1]], {stdio: 'inherit'}).on('exit', () => console.log('done'));
        setTimeout(() => {}, 30000);`, command], {env, cwd: repo, stdio: ['ignore', 'pipe', 'pipe']});
      const quit = () => child.kill('SIGKILL');
      t.after(quit);
      return new Promise(resolve => {
        let out = '';
        const read = chunk => { out += chunk; if (out.endsWith('done\n')) resolve({out, quit}); };
        child.stdout.on('data', read);
        child.stderr.on('data', read);
      });
    },
  };
}

async function until(condition) {
  for (let i = 0; i < 250 && !condition(); i++) await sleep(100);
  assert.ok(condition());
}

test('other commands are left alone and direct starts are refused', {skip}, t => {
  const s = setup(t);
  for (const command of ['git status', 'entire status', 'entire stream list --live', 'entire stream attach -h', 'echo "entire stream attach"',
    'git commit -m "Document entire stream attach"', 'cd entire-stream-grok && go test ./...', 'entire --context x stream list']) {
    assert.equal(s.hook({toolInput: {command}}), undefined, command);
  }
  for (const command of ['entire stream attach grok:' + id, 'cd x && entire stream attach', '/opt/bin/entire stream grok', 'entire stream claude:abc', START + ' --context other',
    'env entire stream attach grok:' + id, 'FOO=1 entire stream claude', 'nohup entire stream codex', '"entire" stream attach', `sh -c 'entire stream attach grok:${id}'`,
    'entire --context x stream attach', 'entire stream --context x attach', 'entire-stream attach grok:' + id, 'echo $(entire stream attach)', 'echo x | xargs entire stream attach']) {
    assert.equal(s.hook({toolInput: {command}})?.decision, 'deny', command);
  }
});

test('a stream cannot start from the monitor tool', {skip}, t => {
  const s = setup(t);
  for (const command of [START, 'entire stream attach grok:' + id]) {
    assert.equal(s.hook({toolName: 'monitor', toolInput: {command}})?.decision, 'deny', command);
  }
  assert.equal(s.hook({toolName: 'monitor', toolInput: {command: 'tail -f log'}}), undefined);
  const {hooks} = JSON.parse(readFileSync(new URL('../hooks/hooks.json', import.meta.url), 'utf8'));
  assert.deepEqual(hooks.PreToolUse.map(group => group.matcher), ['Bash|monitor']);
});

test('the question says what is shared, and nothing starts without an answer', {skip}, t => {
  const s = setup(t);
  const {permissionDecision, permissionDecisionReason: question, updatedInput} = s.hook().hookSpecificOutput;
  assert.equal(permissionDecision, 'ask');
  for (const text of ['gh/octo/demo is PUBLIC', 'betterleaks, 1 repo + 1 own rules, PII off', 'octocat on us.auth.entire.io']) {
    assert.ok(question.includes(text), text + ' in ' + question);
  }
  assert.ok(question.length <= 256, 'Grok cuts it off');
  assert.ok(updatedInput.command.includes(id));
  assert.equal(updatedInput.timeout, 9);
  assert.equal(s.log(), '');
});

test('it refuses when Grok would not ask', {skip}, t => {
  const s = setup(t);
  const reply = s.hook({permissionMode: 'bypassPermissions'});
  assert.equal(reply.decision, 'deny');
  assert.ok(reply.reason.includes('entire stream attach grok:' + id));
  assert.equal(existsSync(s.data), false);
  assert.equal(s.hook({subagentType: 'explore'}).decision, 'deny');
});

test('an approved session streams until it is stopped, and an approval counts once', {skip}, async t => {
  const s = setup(t);
  const command = s.hookCommand(START);
  assert.match((await s.grok(command)).out, /Streaming this session to Entire: https:\/\/entire.com\/live\/1/);
  assert.equal(s.log(), 'started\n');
  assert.match((await s.grok(s.hookCommand('entire stream status grok:this-session'))).out, /^Streaming: https/);
  assert.equal(s.hook().decision, 'deny'); // already streaming
  assert.match((await s.grok(s.hookCommand('entire stream stop grok:this-session'))).out, /^Stopped streaming/);
  assert.equal(s.log(), 'started\nstopped\n');
  assert.match((await s.grok(command)).out, /approval is missing or too old/);
  assert.equal(s.log(), 'started\nstopped\n');
});

test('the end of the session, or of Grok, stops the stream', {skip}, async t => {
  const s = setup(t);
  await s.grok(s.hookCommand(START));
  s.endSession();
  await until(() => s.log() === 'started\nstopped\n');
  const {quit} = await s.grok(s.hookCommand(START));
  quit();
  await until(() => s.log() === 'started\nstopped\n'.repeat(2));
});

test('a process that took over the number of a stream is not one', {skip}, t => {
  const s = setup(t);
  mkdirSync(s.data);
  writeFileSync(join(s.data, id + '.stream.json'), JSON.stringify({pid: process.pid}));
  assert.equal(s.hook().hookSpecificOutput.permissionDecision, 'ask');
});

test('a change after the question, or an ended session, needs a new approval', {skip}, async t => {
  const s = setup(t);
  let command = s.hookCommand(START);
  writeFileSync(join(s.base, 'user'), 'someone-else');
  assert.match((await s.grok(command)).out, /changed since the approval/);
  command = s.hookCommand(START);
  s.endSession();
  assert.match((await s.grok(command)).out, /approval is missing/);
  command = s.hookCommand(START);
  const [file] = readdirSync(s.data).filter(name => name.endsWith('.request.json'));
  const request = JSON.parse(readFileSync(join(s.data, file)));
  writeFileSync(join(s.data, file), JSON.stringify({...request, expires: Date.now() - 1}));
  assert.match((await s.grok(command)).out, /too old/);
  assert.equal(s.log(), '');
});

test('a stream that fails to start says why', {skip}, async t => {
  const s = setup(t);
  writeFileSync(join(s.base, 'broken'), '');
  assert.match((await s.grok(s.hookCommand(START))).out, /did not start. no such Grok session/);
  assert.match((await s.grok(s.hookCommand('entire stream status grok:this-session'))).out, /not streaming/);
});

test('an entire inside the repository is never run', {skip}, t => {
  const s = setup(t);
  s.executable(join(s.repo, 'entire'), '#!/bin/sh\ntouch ' + s.base + '/ran\n');
  s.env.PATH = s.repo + ':/usr/bin:/bin';
  assert.match(s.hook().reason, /not installed/);
  assert.equal(existsSync(join(s.base, 'ran')), false);
});
