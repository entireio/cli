import test from 'node:test';
import assert from 'node:assert/strict';
import {spawn, execFileSync} from 'node:child_process';
import {once} from 'node:events';
import {setTimeout as delay} from 'node:timers/promises';
import {createInterface} from 'node:readline';
import {fileURLToPath} from 'node:url';
import {chmodSync, symlinkSync, cpSync, mkdtempSync, mkdirSync, realpathSync, rmSync, writeFileSync, existsSync, readFileSync} from 'node:fs';
import {tmpdir} from 'node:os';
import {dirname, join} from 'node:path';

const id = '11111111-aaaa-4aaa-8aaa-111111111111';
const posix = {skip: process.platform === 'win32', timeout: 60000};
const server = fileURLToPath(new URL('./skills/entire-cli/scripts/server.mjs', import.meta.url));

async function setup(t, forms = true, protocolVersion = '2025-11-25', headless = false) {
  const home = realpathSync(mkdtempSync(join(tmpdir(), 'entire-mcp-')));
  const repo = join(home, 'test checkout');
  const bin = join(home, 'bin');
  const profile = join(home, 'custom profile');
  const scripts = join(profile, 'plugins', 'cache', 'local', 'entire-cli', '1.0.0', 'skills', 'entire-cli', 'scripts');
  cpSync(dirname(server), scripts, {recursive:true});
  mkdirSync(join(repo, '.git'), {recursive: true});
  mkdirSync(bin);
  const executable = join(bin, 'entire');
  writeFileSync(executable, `#!${process.execPath}
const fs = require('node:fs');
const id = process.env.CODEX_THREAD_ID;
const out = value => console.log(JSON.stringify(value));
if (process.cwd() !== ${JSON.stringify(repo)}) process.exit(3);
switch (process.argv.slice(2).join(' ')) {
  case 'agent-help --json':
    out({subcommands:[{name:'why', audience:'read-only', short:'PRIVATE'}, {name:'repo'}]}); break;
  case 'version': console.log('Entire CLI example'); break;
  case 'agent-help enable': console.log('--agent --import-history'); break;
  case 'enable --agent codex --import-history=false':
    fs.appendFileSync('enabled','x'); break;
  case 'status --json':
    if (fs.existsSync('global-only')) {
      const covered = process.env.CODEX_HOME === ${JSON.stringify(profile)};
      out({enabled:true,enabled_by:'global',agents:[],user_hooks:covered ? ['Codex'] : []}); break;
    }
    if (fs.existsSync('fresh') && !fs.existsSync('enabled')) out({error:'not set up'});
    else out({enabled:true,agents:['Codex'],user_hooks_binary:process.env.PIN}); break;
  case 'session current --json':
    if (fs.existsSync('plugin-only') && process.env.CODEX_SESSION_ID !== id) {
      out({session_id:id,agent:'Codex',resolution:'worktree',worktree_path:process.cwd(),status:'active'}); break;
    }
    out({session_id:id,agent:'Codex',resolution:'caller-env',worktree_path:process.cwd(),status:'active'}); break;
  case 'repo view --json':
    out({repoId:'abc',repo:'gh/demo/widget',private:true,apiUrl:'https://api.entire.io'}); break;
  case 'auth status --json':
    out({logged_in:!fs.existsSync('out') && (!fs.existsSync('signed-out') || fs.existsSync('approved')),user:'demo',context:'demo',server:'auth.entire.io',token:'PRIVATE'}); break;
  case 'agent-help login': console.log('--remember-file-store'); break;
  case 'login --device --remember-file-store':
  case 'login --device':
    if (process.argv.includes('--remember-file-store')) fs.writeFileSync('store', process.env.ENTIRE_TOKEN_STORE);
    console.log('Device code: TEST-42');
    console.log('Login URL:');
    console.log('  https://entire.com/cli/auth?user_code=TEST-42');
    setInterval(() => {
      if (fs.existsSync('approved')) process.exit(0);
    }, 20);
    break;
  case 'logout': fs.writeFileSync('out',''); break;
  case 'agent-help stream attach':
    console.log('Codex <agent>:<session-id> whole session so far with built-in, repository, and user redaction rules applied. It runs in the foreground.');
    break;
  case 'stream version': console.log('entire-stream 0.3.0 (b040ad2c6294)'); break;
  case 'stream list --live --json':
    if (fs.existsSync('started') && fs.existsSync('offline')) process.exit(1);
    out({sessions:fs.existsSync('started') ? [{
      sessionId:id, agent:'Codex', state:'open', you:!fs.existsSync('foreign'),
      streamId:fs.existsSync('replaced') ? 'other' : 'original',
      lastEventAt:fs.existsSync('advanced') ? '2099-01-01T00:00:00Z' : '2020-01-01T00:00:00Z'
    }] : []});
    break;
  case 'redaction-config --json':
    out({scanners:{betterleaks:true},user_rules_checked:true,user_rules:['PRIVATE']}); break;
  case 'stream attach codex:' + id:
    if (process.env.CODEX_HOME !== ${JSON.stringify(profile)}) process.exit(4);
    process.on('SIGTERM', () => {
      fs.writeFileSync('stopped','');
      if (!fs.existsSync('ignore-term')) process.exit(0);
    });
    fs.appendFileSync('started','x');
    setInterval(() => {},1000);
    console.log('entire stream: live: session ' + id + ' at https://entire.com/gh/demo/widget/live/' + id);
    break;
  default: process.exit(2);
}
`, {mode: 0o700});
  const proc = spawn(process.execPath, [join(scripts, 'server.mjs')], {cwd: home, env: {
    PATH: bin, HOME: home, ENTIRE_CONFIG_DIR: home, ENTIRE_DATA_DIR: home, XDG_CACHE_HOME: home,
    ENTIRE_TOKEN_STORE: headless ? undefined : 'file', ENTIRE_TOKEN_STORE_PATH: join(home, 'tokens'),
    ENTIRE_TEST_AUTH_STORE_FILE: join(home, 'auth'), PIN: executable
  }});
  const exit = once(proc, 'close');
  t.after(async () => {
    proc.stdin.end();
    await exit;
    rmSync(home, {recursive: true, force: true});
  });
  const reader = createInterface({input: proc.stdout})[Symbol.asyncIterator]();
  const write = value => proc.stdin.write(JSON.stringify({jsonrpc:'2.0', ...value}) + '\n');
  async function read() {
    const {value} = await reader.next();
    assert.doesNotMatch(value, /PRIVATE/);
    return JSON.parse(value);
  }
  let seq = 0;
  const meta = {threadId: id, 'x-codex-turn-metadata': JSON.stringify({
    thread_id: id, workspaces: {[repo]: {}}
  })};
  async function call(name, args = {}, _meta = meta) {
    write({id: ++seq, method: 'tools/call', params: {name, arguments: args, _meta}});
    return read();
  }
  async function answer(prompt, confirm) {
    assert.equal(prompt.method, 'elicitation/create');
    write({id: prompt.id, result: {action:'accept', content:{confirm}}});
    return read();
  }
  write({id: 0, method: 'initialize', params: {protocolVersion,
    capabilities: forms ? {elicitation: {form: {}, url: {}}} : {}}});
  assert.ok((await read()).result.capabilities.tools);
  return {home, repo, proc, exit, call, answer, read, write, meta};
}

function result(response) {
  assert.ok(!response.result.isError, response.result.content[0].text);
  return JSON.parse(response.result.content[0].text);
}

test('portable server uses the host workspace and refuses untrusted arguments', posix, async t => {
  const s = await setup(t);
  s.write({id: 'list', method: 'tools/list'});
  assert.equal((await s.read()).result.tools.length, 14);
  assert.equal(result(await s.call('diagnostics')).checkout, s.repo);
  assert.equal(result(await s.call('capture_status')).enabled, true);
  assert.ok((await s.call('capture_status', {}, {})).result.isError);
  assert.ok((await s.call('stream_start', {confirm: true})).result.isError);
  assert.ok((await s.call('stream_start', {}, {...s.meta, threadId: id.replace('1','2')})).result.isError);
});

for (const forms of [true, false]) {
  const reason = forms ? 'host refusal' : 'absent elicitation';
  test(reason + ' prevents login, logout and streaming', posix, async t => {
    const s = await setup(t, forms);
    for (const name of ['login', 'logout', 'stream_start']) {
      if (name === 'login') writeFileSync(join(s.repo, 'signed-out'), '');
      else rmSync(join(s.repo, 'signed-out'), {force:true});
      const response = await s.call(name);
      if (forms) assert.equal(result(await s.answer(response, false)).cancelled, true);
      else assert.ok(response.result.isError);
    }
    assert.equal(existsSync(join(s.repo, 'out')), false);
    assert.equal(existsSync(join(s.repo, 'started')), false);
  });
}

test('logout verifies the resulting account state', posix, async t => {
  const s = await setup(t);
  const prompt = await s.call('logout');
  assert.match(prompt.params.message, /EVERY machine/);
  assert.equal(result(await s.answer(prompt, true)).loggedIn, false);
});

for (const end of ['stream_stop', 'disconnect', 'server crash', 'stalled worker']) {
  test('host-approved upload stops on ' + end, posix, async t => {
    const s = await setup(t);
    if (end === 'stalled worker') writeFileSync(join(s.repo, 'ignore-term'), '');
    const prompt = await s.call('stream_start');
    assert.match(prompt.params.message, /gh\/demo\/widget/);
    assert.equal(result(await s.answer(prompt, true)).session, id);
    assert.equal(result(await s.call('stream_status')).owned, true);
    assert.ok((await s.call('stream_start')).result.isError);
    if (end === 'server crash') {
      s.proc.kill('SIGKILL');
      await s.exit;
      for (let i = 0; i < 100 && !existsSync(join(s.repo, 'stopped')); i++) await delay(50);
    } else if (end === 'stalled worker') {
      assert.deepEqual(result(await s.call('stream_stop')), {interrupted: true, verifyLiveStatus: true});
      assert.equal(result(await s.call('stream_status')).owned, false);
    } else if (end === 'disconnect') {
      s.proc.stdin.end();
      await s.exit;
    } else {
      assert.equal(result(await s.call(end)).localUploadStopped, id);
    }
    assert.ok(existsSync(join(s.repo, 'stopped')));
  });
}

for (const action of ['accept', 'cancel', 'decline']) {
  test('host browser prompt handles ' + action + ' without returning a code to chat', posix, async t => {
    const s = await setup(t);
    writeFileSync(join(s.repo, 'signed-out'), '');
    const form = await s.call('login');
    const prompt = await s.answer(form, true);
    assert.equal(prompt.method, 'elicitation/create');
    assert.equal(prompt.params.mode, 'url');
    assert.equal(prompt.params.url, 'https://entire.com/cli/auth?user_code=TEST-42');
    s.write({id: prompt.id, result: {action}});
    if (action === 'accept') {
      writeFileSync(join(s.repo, 'approved'), '');
      let done = await s.read();
      if (done.result) {
        assert.equal(result(done).pending, true);
        done = await s.read();
        assert.equal(result(await s.call('account_status')).loggedIn, true);
        assert.equal(done.params.elicitationId, prompt.params.elicitationId);
        return;
      }
      assert.equal(done.method, 'notifications/elicitation/complete');
      assert.equal(done.params.elicitationId, prompt.params.elicitationId);
    }
    const response = await s.read();
    assert.doesNotMatch(JSON.stringify(response), /TEST-42|user_code|cli\/auth/);
    if (action === 'accept') assert.equal(result(response).loggedIn, true);
    else assert.equal(response.result.isError, true);
  });
}

test('global coverage appears in the overview without masking project setup', posix, async t => {
  const s = await setup(t);
  writeFileSync(join(s.repo, 'global-only'), '');
  assert.deepEqual(result(await s.call('overview')).capture.agents, ['Codex']);
  assert.deepEqual(result(await s.call('capture_status')).userHooks, ['Codex']);
  assert.equal(result(await s.answer(await s.call('enable_capture'), false)).cancelled, true);
});

test('a failed login flag clears on verified recovery and stays clear after logout', posix, async t => {
  const s = await setup(t);
  writeFileSync(join(s.repo, 'signed-out'), '');
  const browser = await s.answer(await s.call('login'), true);
  s.write({id:browser.id, result:{action:'cancel'}});
  assert.ok((await s.read()).result.isError);
  assert.equal(result(await s.call('account_status')).lastLoginFailed, true);
  writeFileSync(join(s.repo, 'approved'), '');
  const recovered = result(await s.call('account_status'));
  assert.equal(recovered.loggedIn, true);
  assert.equal(recovered.lastLoginFailed, undefined);
  assert.equal(result(await s.answer(await s.call('logout'), true)).loggedIn, false);
  assert.equal(result(await s.call('account_status')).lastLoginFailed, undefined);
});

test('explicit URL support works independently of the client protocol date', posix, async t => {
  const s = await setup(t, true, '2025-06-18');
  assert.equal(result(await s.call('diagnostics')).urlPrompts, true);
  writeFileSync(join(s.repo, 'signed-out'), '');
  const prompt = await s.answer(await s.call('login'), true);
  assert.equal(prompt.params.mode, 'url');
  s.write({id: prompt.id, result: {action:'cancel'}});
  assert.equal((await s.read()).result.isError, true);
});

test('plugin-only capture uses host root identity and the installed profile for attach', posix, async t => {
  const s = await setup(t);
  writeFileSync(join(s.repo, 'plugin-only'), '');
  assert.ok((await s.call('stream_check')).result.isError);
  const turn = JSON.parse(s.meta['x-codex-turn-metadata']);
  const meta = {...s.meta, sessionId:id, 'x-codex-turn-metadata':{...turn, session_id:id}};
  const other = id.replace('1', '2');
  for (const bad of [{...meta, sessionId:other},
    {...meta, 'x-codex-turn-metadata':{...turn, session_id:other}}]) {
    assert.ok((await s.call('stream_start', {}, bad)).result.isError);
  }
  assert.equal(result(await s.call('stream_check', {}, meta)).id, id);
  assert.equal(result(await s.answer(await s.call('stream_start', {}, meta), true)).session, id);
  assert.equal(result(await s.call('stream_status', {}, meta)).owned, true);
  assert.equal(result(await s.call('stream_stop')).localUploadStopped, id);
});

test('a clean stop permits immediate resume with a new approval while the server stays open', posix, async t => {
  const s = await setup(t);
  const first = result(await s.answer(await s.call('stream_start'), true));
  assert.equal(result(await s.call('stream_status')).live, true);
  assert.equal(result(await s.call('stream_stop')).localUploadStopped, id);
  const stopped = result(await s.call('stream_status'));
  assert.equal(stopped.owned, false);
  assert.equal(stopped.live, true);
  assert.equal(stopped.localState, 'stopped');
  assert.equal(stopped.remoteOpen, true);
  assert.equal(stopped.localUploading, false);
  assert.equal(result(await s.call('stream_check')).resume, true);
  const prompt = await s.call('stream_start');
  assert.match(prompt.params.message, /resume/i);
  assert.equal(result(await s.answer(prompt, false)).cancelled, true);
  const resumed = result(await s.answer(await s.call('stream_start'), true));
  assert.equal(resumed.link, first.link);
  assert.equal(result(await s.call('stream_status')).localUploading, true);
  assert.equal(readFileSync(join(s.repo, 'started'), 'utf8'), 'xx');
  assert.ok((await s.call('stream_start')).result.isError);
  assert.equal(result(await s.call('stream_stop')).localUploadStopped, id);
});

test('missing attach identity allows stopping but blocks immediate resume', posix, async t => {
  const s = await setup(t);
  writeFileSync(join(s.repo, 'offline'), '');
  result(await s.answer(await s.call('stream_start'), true));
  assert.equal(result(await s.call('stream_stop')).resumable, false);
  rmSync(join(s.repo, 'offline'));
  assert.ok((await s.call('stream_check')).result.isError);
});

for (const change of ['foreign', 'replaced', 'advanced']) {
  test('refuses resume when remote is ' + change, posix, async t => {
    const s = await setup(t);
    result(await s.answer(await s.call('stream_start'), true));
    result(await s.call('stream_stop'));
    writeFileSync(join(s.repo, change), '');
    assert.ok((await s.call('stream_check')).result.isError);
    assert.ok((await s.call('stream_start')).result.isError);
    assert.equal(readFileSync(join(s.repo, 'started'), 'utf8'), 'x');
  });
}

test('rechecks the remote after approval even without an intervening status call', posix, async t => {
  const s = await setup(t);
  result(await s.answer(await s.call('stream_start'), true));
  result(await s.call('stream_stop'));
  const prompt = await s.call('stream_start');
  assert.match(prompt.params.message, /Resume/);
  writeFileSync(join(s.repo, 'replaced'), '');
  assert.ok((await s.answer(prompt, true)).result.isError);
  assert.equal(readFileSync(join(s.repo, 'started'), 'utf8'), 'x');
});

test('overview and command map filter private fields and never start an upload', posix, async t => {
  const s = await setup(t);
  const info = result(await s.call('overview'));
  assert.equal(info.capture.enabled, true);
  assert.equal(info.account.account, 'demo');
  assert.equal(info.localState, 'unowned');
  assert.equal(JSON.stringify(info).includes('PRIVATE'), false);
  assert.deepEqual(result(await s.call('command_map')).commands, [
    {name:'why', audience:'read-only'}, {name:'repo', audience:'unknown'}
  ]);
  assert.equal(existsSync(join(s.repo, 'started')), false);
});

test('setup leaves an existing installation alone', posix, async t => {
  const s = await setup(t);
  assert.equal(result(await s.call('setup_cli')).preserved, true);
});

test('capture is opt-in and leaves existing coverage alone', posix, async t => {
  const s = await setup(t);
  writeFileSync(join(s.repo, 'fresh'), '');
  const prompt = await s.call('enable_capture');
  assert.match(prompt.params.message, /transcripts/i);
  assert.equal(result(await s.answer(prompt, false)).cancelled, true);
  assert.equal(existsSync(join(s.repo, 'enabled')), false);
  assert.equal(result(await s.answer(await s.call('enable_capture'), true)).enabled, true);
  assert.equal(result(await s.call('enable_capture')).enabled, true);
  assert.equal(readFileSync(join(s.repo, 'enabled'), 'utf8'), 'x');
});

test('capture refuses a changed checkout state during approval', posix, async t => {
  const s = await setup(t);
  writeFileSync(join(s.repo, 'fresh'), '');
  const prompt = await s.call('enable_capture');
  rmSync(join(s.repo, 'fresh'));
  assert.ok((await s.answer(prompt, true)).result.isError);
  assert.equal(existsSync(join(s.repo, 'enabled')), false);
});

test('a pending browser login is reused and logout can cancel it without revoking logins', posix, async t => {
  const s = await setup(t);
  writeFileSync(join(s.repo, 'signed-out'), '');
  const browser = await s.answer(await s.call('login'), true);
  assert.equal(browser.params.mode, 'url');
  assert.equal(result(await s.call('login')).pending, true);
  assert.equal(result(await s.call('account_status')).loginPending, true);
  const cancel = await s.call('logout');
  assert.match(cancel.params.message, /cancel.*pending/i);
  s.write({id: cancel.id, result:{action:'accept',content:{confirm:true}}});
  const pair = [await s.read(), await s.read()];
  assert.ok(pair.some(r => !r.result.isError && result(r).loginCancelled));
  assert.equal(existsSync(join(s.repo, 'out')), false);
});

test('non-owners cannot interrupt an upload but an owner checkout change stops it', posix, async t => {
  const s = await setup(t);
  result(await s.answer(await s.call('stream_start'), true));
  const other = id.replace('1','2');
  const meta = {threadId:other, 'x-codex-turn-metadata':{thread_id:other,workspaces:{[s.repo]:{}}}};
  for (const name of ['overview', 'stream_start', 'stream_stop']) {
    assert.ok((await s.call(name, {}, meta)).result.isError);
  }
  assert.equal(result(await s.call('stream_status')).owned, true);
  const otherRepo = join(s.home, 'other');
  mkdirSync(join(otherRepo, '.git'), {recursive:true});
  const moved = {threadId:id, 'x-codex-turn-metadata':{thread_id:id, workspaces:{[otherRepo]:{}}}};
  assert.ok((await s.call('overview', {}, moved)).result.isError);
  for (let i = 0; i < 60 && !existsSync(join(s.repo, 'stopped')); i++) await delay(50);
  assert.ok(existsSync(join(s.repo, 'stopped')));
});

test('accepted login continues polling after returning the tool result', posix, async t => {
  const s = await setup(t);
  writeFileSync(join(s.repo, 'signed-out'), '');
  const browser = await s.answer(await s.call('login'), true);
  s.write({id:browser.id, result:{action:'accept'}});
  assert.equal(result(await s.read()).pending, true);
  const again = await s.call('login');
  assert.equal(again.params.url, browser.params.url);
  assert.equal(again.params.mode, 'url');
  s.write({id:again.id, result:{action:'accept'}});
  const repeat = await s.read();
  assert.equal(result(repeat).reopened, true);
  assert.doesNotMatch(JSON.stringify(repeat), /user_code|TEST-42/);
  writeFileSync(join(s.repo, 'approved'), '');
  assert.equal((await s.read()).method, 'notifications/elicitation/complete');
  assert.equal(result(await s.call('account_status')).loggedIn, true);
});

for (const [verb, hook_event_name, source] of [['session-end','SessionEnd'], ['session-start','SessionStart','resume']]) {
  test(hook_event_name + ' stops only its own upload with capture off', posix, async t => {
    const s = await setup(t);
    result(await s.answer(await s.call('stream_start'), true));
    const trigger = session_id => execFileSync(process.execPath, [join(server, '..', 'hook.mjs'), verb], {
      input:JSON.stringify({hook_event_name, session_id, source}), cwd:s.repo,
      env:{HOME:s.home, PATH:'', ENTIRE_CODEX_CAPTURE:'off'}
    });
    trigger(id.replace('1', '2'));
    await delay(350);
    assert.equal(existsSync(join(s.repo, 'stopped')), false);
    trigger(id);
    for (let i = 0; i < 60 && !existsSync(join(s.repo, 'stopped')); i++) await delay(50);
    assert.ok(existsSync(join(s.repo, 'stopped')));
  });
}

test('login reports a verified current account without a device challenge', posix, async t => {
  const s = await setup(t);
  assert.equal(result(await s.call('login')).alreadyLoggedIn, true);
});

test('logout after cancellation asks again before revoking an existing account', posix, async t => {
  const s = await setup(t);
  writeFileSync(join(s.repo, 'signed-out'), '');
  const browser = await s.answer(await s.call('login'), true);
  assert.equal(browser.params.mode, 'url');
  rmSync(join(s.repo, 'signed-out'));
  const cancel = await s.call('logout');
  s.write({id:cancel.id, result:{action:'accept', content:{confirm:true}}});
  const messages = [await s.read(), await s.read()];
  const revoke = messages.find(m => m.method === 'elicitation/create');
  assert.match(revoke.params.message, /EVERY machine/);
  assert.equal(existsSync(join(s.repo, 'out')), false);
  assert.equal(result(await s.answer(revoke, true)).loggedIn, false);
});

test('headless login can explicitly remember file storage through the CLI', {skip:process.platform !== 'linux', timeout:30000}, async t => {
  const s = await setup(t, true, '2025-11-25', true);
  writeFileSync(join(s.repo, 'signed-out'), '');
  const form = await s.call('login');
  assert.deepEqual(form.params.requestedSchema.properties.storage.enum, ['configured','file','remember-file']);
  s.write({id:form.id, result:{action:'accept', content:{confirm:true, storage:'remember-file'}}});
  const browser = await s.read();
  assert.equal(browser.params.mode, 'url');
  assert.equal(readFileSync(join(s.repo,'store'), 'utf8'), 'file');
  s.write({id:browser.id, result:{action:'decline'}});
  assert.equal((await s.read()).result.isError, true);
});

test('Cloud status restricts the receipt to one checkout and thread', posix, async t => {
  const s = await setup(t);
  const status = async () => result(await s.call('cloud_recording_status'));
  assert.deepEqual(await status(), {installed:false,state:'unobserved'});
  const profile = join(s.home, '.entire-codex-bin', 'cloud-recordings', id);
  mkdirSync(profile, {recursive:true,mode:0o700});
  const receipt = join(profile, 'last.json');
  const counts = {saved:123,turns:2,commands:3,patches:1,unavailable:0};
  const write = thread => writeFileSync(receipt, JSON.stringify({...counts,thread,repo:s.repo,extra:'never expose'}), {mode:0o600});
  write(id);
  assert.deepEqual(await status(), {installed:false,state:'snapshot',...counts});
  write(id.replace('1','2'));
  assert.equal((await status()).state, 'unobserved');
  assert.ok((await s.call('cloud_recording_status', {thread:id})).result.isError);
});

test('Cloud reader installation and validation fail closed', posix, async t => {
  const s = await setup(t);
  const base = join(s.home, '.entire-codex-bin');
  const bundle = join(base, 'cloud-v1');
  mkdirSync(bundle, {recursive:true,mode:0o700});
  for (const name of ['entire-cloud','entire-cloud-reader','entire-cloud-import','entire','capture.py']) {
    writeFileSync(join(bundle,name), '', {mode:0o700});
  }
  const call = () => s.call('cloud_recording_status');
  const empty = {installed:true,state:'unobserved'};
  assert.deepEqual(result(await call()), empty);
  const folder = join(base, 'cloud-recordings', id);
  mkdirSync(folder, {recursive:true,mode:0o700});
  const path = join(folder, 'last.json');
  const save = overrides => writeFileSync(path, JSON.stringify({
    thread:id,repo:s.repo,saved:123,turns:1,commands:0,patches:0,unavailable:0,...overrides
  }), {mode:0o600});
  save({repo:dirname(s.repo)});
  assert.deepEqual(result(await call()), empty);
  for (const bad of [{turns:0},{commands:-1},{patches:0.1},{saved:0},{extra:'x'.repeat(8200)}]) {
    save(bad);
    assert.ok((await call()).result.isError);
  }
  save({});
  assert.equal(result(await call()).state, 'snapshot');
  chmodSync(path, 0o644);
  assert.ok((await call()).result.isError);
  rmSync(path);
  symlinkSync(join(bundle,'entire'), path);
  assert.ok((await call()).result.isError);
});

test('a dotfiles checkout has no implicit Cloud recording', posix, async t => {
  const s = await setup(t);
  mkdirSync(join(s.home,'.git'));
  assert.deepEqual(result(await s.call('cloud_recording_status')), {installed:false,state:'unobserved'});
});
