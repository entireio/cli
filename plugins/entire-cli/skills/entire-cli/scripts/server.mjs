// Local stdio transport. Keep the checkout, executable, scope and approval
// outside tool arguments. Never accept an arbitrary command, PID or path.
import {basename, dirname, isAbsolute, join, resolve} from 'node:path';
import {fileURLToPath} from 'node:url';
import {existsSync, realpathSync, lstatSync} from 'node:fs';
import {createInterface} from 'node:readline';
import {PassThrough} from 'node:stream';
import {randomUUID} from 'node:crypto';
import {isDeepStrictEqual} from 'node:util';
import {cloudRecording} from './cloud.mjs';
import {auth, installed, login, preview, remoteSession, status, stream} from './codex.mjs';
import {watchSession} from './lifecycle.mjs';
import {setup} from './setup.mjs';

const descriptions = {
  overview: 'Show combined Entire CLI, capture, account and local upload status for this checkout.',
  command_map: 'List Entire shortcuts and commands from the installed CLI.',
  setup_cli: 'Request installation or update of a managed Entire CLI and git-remote-entire. Preserve existing system installs.',
  diagnostics: 'Check Entire CLI installation, selected binary, checkout and optional stream extension.',
  enable_capture: 'Request approval to install Entire Codex and Git hooks in this checkout without history import.',
  cloud_recording_status: 'Check this exact Cloud thread and checkout for a locally saved snapshot. A receipt does not prove a live watcher or checkpoint upload.',
  capture_status: 'Inspect Entire capture and Codex hook health without exposing session prompts.',
  account_status: 'Check the current Entire login without returning credentials.',
  login: 'Request browser sign-in to Entire. Requires approval.',
  logout: 'Revoke all saved Entire CLI logins across machines. Requires approval.',
  stream_check: 'Check readiness and redaction coverage for this Codex session without uploading.',
  stream_status: 'Report localState and localUploading first. remoteOpen (legacy live) can remain true after upload stops.',
  stream_start: 'Request approval to start or resume uploading prior and future activity of this Codex session to Entire.',
  stream_stop: 'Stop only the upload owned by this server. Does not erase uploaded history.'
};
const tools = Object.entries(descriptions).map(([name, description]) => ({
  name, description, inputSchema: {type: 'object', properties: {}, additionalProperties: false},
  annotations: {readOnlyHint: name.endsWith('_status') || name.endsWith('_check') || ['diagnostics', 'overview', 'command_map'].includes(name),
    destructiveHint: name === 'logout'}
}));

function send(data) {
  process.stdout.write(JSON.stringify({jsonrpc: '2.0', ...data}) + '\n');
}

let forms = false;
let urlPrompts = false;
let closed = false;
let upload;
let lastUpload;
let lastThread;
let cleanStop;
const pending = new Map();
const calls = new Map();

function elicit(params, signal, read = () => true) {
  if (!forms || closed || signal.aborted) throw Error('Host confirmation unavailable. No action taken.');
  const id = randomUUID();
  return new Promise(resolve => {
    function finish(result) {
      clearTimeout(timer);
      pending.delete(id);
      signal.removeEventListener('abort', cancel);
      resolve(result?.action === 'accept' && (params.mode === 'url' || result.content?.confirm === true) && read(result.content));
    }
    const cancel = () => finish(null);
    const timer = setTimeout(cancel, params.mode === 'url' ? 900000 : 110000);
    pending.set(id, finish);
    signal.addEventListener('abort', cancel, {once: true});
    send({id, method: 'elicitation/create', params});
  });
}

function approve(message, signal) {
  return elicit({message, requestedSchema: {
    type: 'object', properties: {confirm: {type: 'boolean', title: 'Confirm this action', default: false}},
    required: ['confirm']
  }}, signal);
}

function start(cli, signal) {
  if (upload) throw Error('Already starting or streaming.');
  const input = new PassThrough();
  const controller = new AbortController();
  const cancel = () => { controller.abort(); input.end(); };
  const dispose = watchSession(cli.binary, cancel);
  const job = {cancel, thread: cli.binary.env.CODEX_THREAD_ID, cwd:cli.binary.cwd};
  upload = job;
  lastThread = job.thread;
  lastUpload = undefined;
  signal.addEventListener('abort', cancel, {once: true});
  return new Promise((resolve, reject) => {
    job.done = stream(cli, input, (event, receipt) => {
      if (event.preview) {
        approve(event.notice + ' Stopping leaves data on Entire. Scope: ' +
          JSON.stringify(event.preview), controller.signal).then(ok => {
          if (!controller.signal.aborted) input.write((ok ? event.confirm : 'cancel') + '\n');
        }, cancel);
      } else if (event.streaming) {
        cleanStop = undefined;
        job.link = event.link;
        resolve({link: job.link, session: event.streaming});
      } else {
        if (receipt) cleanStop = receipt;
        lastUpload = event;
        resolve(event);
      }
    }, cleanStop).catch(error => {
      cleanStop = undefined;
      lastUpload = {interrupted: true, verifyLiveStatus: true};
      reject(error);
    }).finally(() => {
      controller.abort();
      dispose();
      input.destroy();
      signal.removeEventListener('abort', cancel);
      upload = undefined;
    });
  });
}

let changingAccount = false;
let signIn;
let sessionStore;
let loginFailure = false;

function readAccount(cli) {
  const account = auth(cli);
  if (account.loggedIn) loginFailure = false;
  return account;
}

function loginApproval(cli, signal) {
  const {env} = cli.binary;
  const properties = {confirm: {type:'boolean', title:'Start sign-in', default:false}};
  const headless = process.platform === 'linux' && !env.DBUS_SESSION_BUS_ADDRESS &&
    env.ENTIRE_TOKEN_STORE === undefined;
  const stores = ['configured', 'file'];
  if (headless && inspect(() => cli.run(['agent-help','login']).includes('--remember-file-store')) === true) {
    stores.push('remember-file');
  }
  if (headless) properties.storage = {type:'string', title:'Credential storage',
    enum:stores, default:'configured'};
  return elicit({message:'Start Entire device sign-in and open your browser?' +
    (headless ? ' No desktop keyring detected. File storage keeps tokens on disk. Choose configured for CLI defaults or file for this server.' +
      (stores.includes('remember-file') ? ' Remember-file changes the default for future Entire CLI sessions on this machine.' : '') : ''),
    requestedSchema:{type:'object', properties, required:Object.keys(properties)}}, signal,
    content => !headless ? 'configured' : stores.includes(content.storage) && content.storage);
}

async function beginLogin(cli, signal) {
  const controller = new AbortController();
  const cancel = () => controller.abort();
  const job = {cancel, cwd:cli.binary.cwd, file:cli.binary.file, thread:cli.binary.env.CODEX_THREAD_ID};
  signIn = job;
  loginFailure = false;
  signal.addEventListener('abort', cancel, {once:true});
  let announce;
  const ready = new Promise(resolve => { announce = resolve; });
  const elicitationId = randomUUID();
  const open = urlPrompts ? url => elicit({
    mode:'url', message:'Approve this Entire CLI login in your browser.', url, elicitationId
  }, controller.signal) : undefined;
  job.done = (async () => {
    const choice = await loginApproval(cli, controller.signal);
    if (!choice || controller.signal.aborted) return {cancelled:true};
    if (choice !== 'configured') {
      cli.binary.env.ENTIRE_TOKEN_STORE = 'file';
    }
    const existing = inspect(() => auth(cli));
    if (existing.loggedIn) {
      if (choice !== 'configured') sessionStore = 'file';
      return {...existing, alreadyLoggedIn:true, preferenceSaved:false};
    }
    let result;
    await login(cli, open, event => {
      if (event.pending) announce({pending:true, storage:choice, message:'Complete browser approval, then check account_status.'});
      else result = event;
    }, controller.signal, choice === 'remember-file', reopen => { job.reopen = reopen; });
    if (choice !== 'configured') sessionStore = 'file';
    if (open && !closed) send({method:'notifications/elicitation/complete', params:{elicitationId}});
    return result;
  })().catch(error => {
    loginFailure = !controller.signal.aborted;
    throw error;
  }).finally(() => {
    controller.abort(); // Release a browser prompt if the device challenge expired.
    signIn = undefined;
    signal.removeEventListener('abort', cancel);
  });
  // Let fast approvals return verified account details. Once a browser
  // has accepted the challenge, keep CLI polling independent of the call.
  const response = await Promise.race([job.done, ready.then(async value => {
    await new Promise(resolve => setTimeout(resolve, 500));
    return value;
  })]);
  signal.removeEventListener('abort', cancel);
  return response;
}

async function accountAction(name, cli, signal) {
  if (upload || changingAccount) throw Error('Finish the active stream or account operation first.');
  if (signIn && (signIn.cwd !== cli.binary.cwd || signIn.file !== cli.binary.file)) {
    throw Error('Login pending in a different checkout or installation.');
  }
  if (name === 'login') {
    if (signIn) {
      const job = signIn;
      if (!job.reopen || job.reopening || job.thread !== cli.binary.env.CODEX_THREAD_ID) return {pending:true};
      job.reopening = true;
      try {
        const reopened = await job.reopen();
        return {pending:signIn === job, reopened:Boolean(reopened), message:'Check account_status after approval.'};
      } finally { job.reopening = false; }
    }
    const current = inspect(() => readAccount(cli));
    if (current.loggedIn) return {...current, alreadyLoggedIn:true};
    return beginLogin(cli, signal);
  }
  changingAccount = true;
  let loginCancelled = false;
  try {
    if (signIn) {
      const job = signIn;
      if (!await approve('Cancel the pending login? Revoking saved logins requires separate confirmation.', signal)) return {cancelled:true};
      if (signIn !== job) throw Error('Login already finished. Check account_status.');
      job.cancel();
      await job.done.catch(() => {});
      loginCancelled = true;
    }
    if (cli.binary.env.ENTIRE_TOKEN) throw Error('Environment token overrides saved logins.');
    const before = readAccount(cli);
    if (!before.loggedIn) return loginCancelled ? {...before, loginCancelled} : before;
    if (!await approve('Revoke ALL saved Entire CLI logins on EVERY machine, including ' +
      before.account + '? Browser logins remain.', signal)) return {cancelled:true, loginCancelled};
    if (signal.aborted || !isDeepStrictEqual(auth(cli), before)) throw Error('Account changed or cancelled.');
    cli.run(['logout']);
    return auth(cli);
  } finally {
    changingAccount = false;
  }
}

// Codex launches portable plugin servers in the plugin cache. Bind each
// request to the host's single Git workspace, never the server's own cwd.
function context(meta, stopping) {
  const raw = meta?.['x-codex-turn-metadata'];
  let turn;
  try { turn = typeof raw === 'string' ? JSON.parse(raw) : raw; }
  catch { throw Error('Invalid Codex turn metadata.'); }
  const thread = meta?.threadId;
  if (!/^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/i.test(thread) ||
      (turn?.thread_id && thread !== turn.thread_id)) throw Error('Cannot verify Codex thread.');
  // A removed checkout must not prevent an owner from stopping an upload.
  if (stopping) return {thread};
  const roots = Object.keys(turn?.workspaces ?? {});
  if (roots.length !== 1 || !isAbsolute(roots[0]) || !existsSync(join(roots[0], '.git'))) {
    throw Error('Open a single Git checkout in Codex or use the CLI in the target checkout.');
  }
  return {thread, cwd: realpathSync(roots[0]), sessions:[meta.sessionId, turn.session_id]};
}

// Codex filters CODEX_HOME out of the stdio environment. Only infer it
// from this installed module, never from tool arguments or the workspace.
function installedProfile() {
  const plugin = resolve(fileURLToPath(new URL('../../../', import.meta.url)));
  const cache = resolve(plugin, '../../..');
  if (basename(dirname(plugin)) === 'entire-cli' && basename(cache) === 'cache' &&
      basename(dirname(cache)) === 'plugins') return resolve(cache, '../..');
}

function localState(thread, cwd) {
  if (upload) return upload.link ? 'uploading' : 'starting';
  return cleanStop?.target.id === thread && cleanStop.cwd === cwd ? 'stopped' : 'unowned';
}

function inspect(read) {
  try { return read(); }
  catch { return {error: 'unknown'}; }
}

function capturePlan(env, cwd) {
  if (Object.keys(env).some(k => /^GIT_(DIR|WORK_TREE|COMMON_DIR|INDEX_FILE|CONFIG.*)$/.test(k))) {
    throw Error('Clear Git repository or configuration overrides before capture setup.');
  }
  const git = lstatSync(join(cwd, '.git'));
  if (realpathSync(cwd) !== cwd || !(git.isDirectory() || git.isFile())) throw Error('Invalid checkout.');
  const cli = installed(env, cwd);
  const file = lstatSync(cli.binary.file);
  const before = status(cli);
  if ((before.error && before.error !== 'not set up') || before.ignoredSettings) {
    throw Error('Check capture settings before enabling.');
  }
  return {cli, scope: {before, git: [git.dev, git.ino], binary: [cli.binary.file, file.dev, file.ino, file.mtimeMs]}};
}

async function enableCapture(env, cwd, signal) {
  const {cli, scope} = capturePlan(env, cwd);
  if (scope.before.enabled && scope.before.projectAgents?.includes('Codex')) return scope.before;
  const help = cli.run(['agent-help', 'enable']);
  if (!help.includes('--agent ') || !help.includes('--import-history')) throw Error('Update Entire first.');
  if (!await approve('Enable Entire for Codex in ' + cwd +
    '? Writes project settings and Codex and Git hooks. No history import. Future checkpoints can include transcripts ' +
    'and upload on git push, including to public repositories. Redaction may miss secrets.', signal)) return {cancelled: true};
  if (signal.aborted || !isDeepStrictEqual(scope, capturePlan(env, cwd).scope)) {
    throw Error('Checkout, CLI or capture state changed. Check status and retry.');
  }
  cli.run(['enable', '--agent', 'codex', '--import-history=false']);
  const after = status(cli);
  if (!after.enabled || !after.projectAgents?.includes('Codex')) throw Error('Capture unverified. Check hook coverage.');
  return after;
}

let installing = false;

async function invoke({name, arguments: args = {}, _meta}, signal) {
  if (!Object.hasOwn(descriptions, name) || !args || Array.isArray(args) ||
      typeof args !== 'object' || Object.keys(args).length) throw Error('Unsupported tool or arguments.');
  const {thread, cwd, sessions} = context(_meta, name === 'stream_stop');
  if (upload && upload.thread !== thread) {
    throw Error('Another thread owns the upload.');
  }
  if (upload && cwd && upload.cwd !== cwd) {
    upload.cancel();
    throw Error('Checkout changed. Stopping the prior upload. Verify status before starting another.');
  }
  if (name === 'stream_stop') {
    const job = upload;
    if (!job) return {owned: false, lastUpload: lastThread === thread ? lastUpload : undefined};
    job.cancel();
    let timer;
    try {
      return await Promise.race([
        job.done.then(() => lastUpload),
        new Promise(resolve => {
          timer = setTimeout(() => resolve({interrupted: true, verifyLiveStatus: true}), 5000);
        })
      ]);
    } finally {
      clearTimeout(timer);
    }
  }
  if (!forms && ['login', 'logout', 'stream_start'].includes(name)) {
    throw Error('Host confirmation unavailable. No action taken.');
  }
  const env = {...process.env, CODEX_THREAD_ID: thread};
  // Hook discovery and health are profile-specific just like streaming.
  const profile = installedProfile();
  if (!env.CODEX_HOME && profile) env.CODEX_HOME = profile;
  if (name.startsWith('stream_')) {
    // Forks and subagents can have a thread distinct from the root.
    // Without root metadata leave identification to CLI ancestry.
    const roots = [...sessions, env.CODEX_SESSION_ID].filter(id => id !== undefined);
    if (roots.some(id => id !== thread)) throw Error('Cannot stream a different Codex root session.');
    if (roots.length) env.CODEX_SESSION_ID = thread;
  }
  if (sessionStore) env.ENTIRE_TOKEN_STORE = sessionStore;
  if (installing) throw Error('CLI setup is pending.');
  if (name === 'setup_cli' || name === 'enable_capture') {
    if (upload || changingAccount || signIn) throw Error('Finish streaming or sign-in before setup.');
    installing = true;
    try {
      if (name === 'enable_capture') return await enableCapture(env, cwd, signal);
      return await setup(env, cwd, approve, signal);
    } finally {
      installing = false;
    }
  }
  if (name === 'cloud_recording_status') {
    if (sessions.some(id => id !== undefined && id !== thread)) throw Error('Conflicting Cloud session metadata.');
    return cloudRecording(env.HOME, cwd, thread);
  }
  const cli = installed(env, cwd);
  switch (name) {
    case 'overview':
      return {checkout: cwd, executable: cli.binary.file, version: inspect(() => cli.run(['version']).split('\n')[0]),
        capture: inspect(() => status(cli)), account: inspect(() => readAccount(cli)), localState: localState(thread, cwd)};
    case 'command_map': {
      const {subcommands} = cli.json('agent-help');
      if (!Array.isArray(subcommands)) throw Error('Command map unavailable.');
      return {shortcuts: ['status', 'help', 'setup', 'enable capture', 'login', 'logout', 'stream', 'stream off', 'stream status'],
        commands: subcommands.filter(c => typeof c?.name === 'string' && /^[a-z0-9-]+$/.test(c.name))
          .map(({name, audience}) => ({name, audience: ['read-only', 'task-driven', 'user-owned'].includes(audience) ? audience : 'unknown'}))};
    }
    case 'diagnostics': {
      let extension;
      try { extension = cli.run(['stream', 'version']).split('\n')[0]; }
      catch { extension = 'unavailable'; }
      return {checkout: cwd, executable: cli.binary.file,
        version: cli.run(['version']).split('\n')[0], extension,
        callerAvailable: Boolean(cli.binary.env.CODEX_THREAD_ID), forms, urlPrompts};
    }
    case 'capture_status': return status(cli);
    case 'account_status':
      if (signIn) return {loginPending:true};
      return {...readAccount(cli), ...(loginFailure ? {lastLoginFailed:true} : {}),
        ...(sessionStore ? {sessionStore} : {})};
    case 'login':
    case 'logout': return accountAction(name, cli, signal);
    case 'stream_check':
      if (upload) throw Error('Already starting or streaming.');
      return preview(cli, cleanStop).scope;
    case 'stream_status': {
      const remoteOpen = Boolean(remoteSession(cli));
      const state = localState(thread, cwd);
      return {localState:state, localUploading:state === 'uploading', remoteOpen,
        owned: Boolean(upload), link: upload?.link, live:remoteOpen,
        lastUpload: lastThread === thread ? lastUpload : undefined};
    }
    case 'stream_start':
      if (changingAccount || signIn) throw Error('Account change pending.');
      return start(cli, signal);
  }
}

async function receive({id, method, params, result}) {
  if (!method) return pending.get(id)?.(result);
  if (method === 'notifications/cancelled') return calls.get(params?.requestId)?.abort();
  if (id === undefined) return;
  if (method === 'initialize') {
    const elicit = params?.capabilities?.elicitation;
    forms = Boolean(elicit && (elicit.form || !Object.keys(elicit).length));
    // Codex can explicitly advertise URL support with another protocol date.
    urlPrompts = Boolean(elicit?.url);
    const versions = ['2025-11-25', '2025-06-18', '2025-03-26', '2024-11-05'];
    return send({id, result: {
      protocolVersion: versions.includes(params?.protocolVersion) ? params.protocolVersion : versions[0],
      capabilities: {tools: {}}, serverInfo: {name: 'entire-cli', version: '0.12.0'}
    }});
  }
  if (method === 'ping') return send({id, result: {}});
  if (method === 'tools/list') return send({id, result: {tools}});
  if (method !== 'tools/call') return send({id, error: {code: -32601, message: 'Method not found'}});
  const controller = new AbortController();
  calls.set(id, controller);
  try {
    const value = await invoke(params, controller.signal);
    send({id, result: {content: [{type: 'text', text: JSON.stringify(value)}]}});
  } catch (error) {
    const text = error.code || error instanceof TypeError ? 'Entire tool failed. Check installation.' : error.message;
    send({id, result: {isError: true, content: [{type: 'text', text}]}});
  } finally {
    calls.delete(id);
  }
}

const lines = createInterface({input: process.stdin});
lines.on('line', line => {
  try {
    const message = JSON.parse(line);
    if (!message || typeof message !== 'object' || Array.isArray(message)) throw Error();
    void receive(message);
  }
  catch { send({id: null, error: {code: -32700, message: 'Parse error'}}); }
});
function shutdown() {
  if (closed) return;
  closed = true;
  for (const controller of calls.values()) controller.abort();
  signIn?.cancel();
  upload?.cancel();
  lines.close();
  process.stdin.pause();
}
lines.on('close', shutdown);
process.on('SIGINT', shutdown);
process.on('SIGTERM', shutdown);
process.on('SIGHUP', shutdown);
