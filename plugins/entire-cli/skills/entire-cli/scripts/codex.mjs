// Local Codex companion. The CLI owns credentials, repository resolution,
// redaction and capture. Never forward raw command output to the conversation.
import {alignPath, preferences} from './managed.mjs';
import {fork, spawn, spawnSync} from 'node:child_process';
import {accessSync, constants, existsSync, realpathSync, statSync} from 'node:fs';
import {delimiter, dirname, isAbsolute, join, relative, sep} from 'node:path';
import {createInterface} from 'node:readline';
import {randomUUID} from 'node:crypto';
import {isDeepStrictEqual} from 'node:util';
import {pathToFileURL} from 'node:url';

function check(condition, message) {
  if (!condition) throw new Error(message);
}

function inside(root, path) {
  const rel = relative(root, path);
  return !isAbsolute(rel) && rel !== '..' && !rel.startsWith('..' + sep);
}

// Discard relative PATH entries, including the empty entry. Never launch a
// checkout's entire, including a symlink from another directory into it.
export function discover(env = process.env, cwd = process.cwd()) {
  let root = realpathSync(cwd);
  const start = root;
  while (!existsSync(join(root, '.git')) && dirname(root) !== root) root = dirname(root);
  if (dirname(root) === root) root = start;
  const dirs = [];
  for (const dir of (env.PATH || '').split(delimiter)) {
    if (!isAbsolute(dir)) continue;
    try {
      const path = realpathSync(dir);
      if (!inside(root, path)) dirs.push(path);
    } catch { /* missing PATH entry */ }
  }
  const name = process.platform === 'win32' ? 'entire.exe' : 'entire';
  const override = env.ENTIRE_CODEX_BIN;
  check(!override || isAbsolute(override), 'ENTIRE_CODEX_BIN must be absolute.');
  for (const candidate of override ? [override] : dirs.map(dir => join(dir, name))) {
    let file;
    try {
      file = realpathSync(candidate);
      accessSync(file, constants.X_OK);
      if (!statSync(file).isFile()) continue;
    } catch { continue; }
    check(!inside(root, file) && !inside(root, candidate), 'Refusing checkout executable.');
    check(process.platform !== 'win32' || /\.exe$/i.test(file), 'Expected a Windows executable.');
    return {file, cwd, env: {...env, PATH: dirs.join(delimiter)}};
  }
  throw new Error('Trusted Entire executable unavailable. Check PATH or ENTIRE_CODEX_BIN.');
}

// Let the CLI resolve the user's global pin. Never parse a repository's
// settings or hook command to choose an executable.
function selected(binary) {
  let first;
  try { first = discover({...binary.env, ENTIRE_CODEX_BIN:''}, binary.cwd).file; }
  catch { /* a pin can be the only executable */ }
  return client(first === binary.file ? binary : alignPath(binary));
}

export function installed(env = process.env, cwd = process.cwd(), hook = false) {
  env = preferences(env, cwd);
  if (env.ENTIRE_CODEX_CLOUD === '1' && env.ENTIRE_TOKEN_STORE === undefined && !env.ENTIRE_TOKEN) {
    env = {...env, ENTIRE_TOKEN_STORE:'file'};
  }
  const home = env.HOME;
  const search = (env.PATH || '').split(delimiter);
  // Desktop launcher shells often omit the installer's default directory.
  if (home && isAbsolute(home)) search.push(join(home, '.local', 'bin'), join(home, '.entire-codex-bin', 'current'));
  const initial = client(discover({...env, PATH: search.join(delimiter)}, cwd));
  if (env.ENTIRE_CODEX_BIN) return selected(initial.binary);
  let settings;
  try {
    // The hidden hook query skips foreground hook repair. Older CLIs
    // reject the flag, so retain the trusted bootstrap binary on failure.
    if (hook) {
      const env = {...initial.binary.env, ENTIRE_PLUGIN_HOOK_PROBE:'codex'};
      const probe = client({...initial.binary, env}, 400);
      settings = {user_hooks_binary:JSON.parse(probe.run(['hooks','--print-binary']))};
    } else {
      settings = initial.json('status');
    }
  }
  catch { return initial; } // e.g. outside a checkout
  const pin = settings.user_hooks_binary;
  // A negative preflight saves a second CLI start. Never cache eligibility
  // across events: the user can switch modes or change hook ownership.
  if (hook && pin === false) return null;
  if (typeof pin !== 'string' || !pin || settings.user_hooks_binary_problem) return initial;
  try {
    return selected(discover({...initial.binary.env, ENTIRE_CODEX_BIN: pin}, cwd));
  } catch (error) {
    // A pin can disappear after the CLI checks it. Keep hook capture
    // available through the already verified bootstrap executable.
    if (hook) return initial;
    throw error;
  }
}

export function client(binary, timeout = 20000) {
  function run(args) {
    const result = spawnSync(binary.file, args, {
      env: binary.env, cwd: binary.cwd, encoding: 'utf8', timeout, maxBuffer: 16 * 1024 * 1024,
      stdio: ['ignore', 'pipe', 'pipe'], windowsHide: true
    });
    const label = args[0] === 'auth' ? 'Login state unknown. Check keyring and network.' :
      'Check permissions, connectivity and installed versions.';
    check(!result.error && result.status === 0, 'Entire ' + args[0] + ' failed. ' + label);
    return result.stdout.trim();
  }
  function json(...args) {
    const raw = run([...args, '--json']);
    try { return JSON.parse(raw); }
    catch { throw new Error('Invalid JSON from Entire ' + args[0]); }
  }
  return {run, json, binary};
}

export function auth(cli) {
  const a = cli.json('auth', 'status');
  check(typeof a?.logged_in === 'boolean' && !a.error, 'Login state unknown.');
  if (!a.logged_in) return {loggedIn: false};
  check([a.user, a.context, a.server].every(v => typeof v === 'string' && v.length),
    'Invalid account details.');
  return {loggedIn: true, account: a.user, context: a.context, server: a.server};
}

// Device login is available even when Entire suppresses prompts in agents.
// Send the approval link only to a browser or host URL prompt, never a tool result.
function openApproval(url) {
  if (process.platform !== 'darwin') return false;
  const result = spawnSync('/usr/bin/osascript', ['-l', 'JavaScript', '-e', `
    ObjC.import('AppKit');
    const data = $.NSFileHandle.fileHandleWithStandardInput.readDataToEndOfFile;
    const url = $.NSString.alloc.initWithDataEncoding(data, $.NSUTF8StringEncoding);
    if (!$.NSWorkspace.sharedWorkspace.openURL($.NSURL.URLWithString(url))) throw Error();
  `],
    {input: url, stdio: ['pipe', 'ignore', 'ignore'], timeout: 10000});
  return result.status === 0;
}

export async function login(cli, open = openApproval, output = report, signal, remember = false, onReady) {
  const {file, env} = cli.binary;
  check(!env.ENTIRE_TOKEN, 'Environment token overrides saved logins.');
  if (open === openApproval) {
    check(process.platform === 'darwin' && !env.SSH_CONNECTION && !env.SSH_CLIENT && !env.SSH_TTY,
      'Use Codex browser approval or device login in your own terminal.');
  }
  const args = ['login', '--device'];
  if (remember) args.push('--remember-file-store');
  const child = spawn(file, args, {
    env, cwd: cli.binary.cwd, stdio: ['ignore', 'pipe', 'ignore'], timeout: 900000, signal
  });
  const exit = new Promise(resolve => {
    child.once('error', () => resolve(null));
    child.once('close', resolve);
  });
  let code;
  let next = false;
  let offered = false;
  const lines = createInterface({input: child.stdout});
  // Keep draining stdout during browser approval. Only one URL can be
  // offered and its user code must match this particular CLI challenge.
  let approval;
  lines.on('line', line => {
    if (approval || signal?.aborted) return;
    if (!next) {
      const match = /^Device code:\s*([A-Za-z0-9-]+)$/.exec(line.trim());
      if (match) code = match[1];
      next = line.trim() === 'Login URL:';
      return;
    }
    next = false;
    const match = /^(https:\/\/(?:[a-z0-9-]+\.)*entire\.(?:io|com)\/cli\/auth)(?:\?user_code=([A-Za-z0-9-]+))?$/.exec(line.trim());
    if (!match || !code || (match[2] && match[2] !== code)) {
      approval = Promise.resolve(false);
      child.kill();
      return;
    }
    const url = match[1] + '?user_code=' + code;
    offered = true;
    approval = Promise.resolve().then(() => !signal?.aborted && open(url)).catch(() => false)
      .then(accepted => {
        if (!accepted || signal?.aborted) {
          child.kill();
          return false;
        }
        onReady?.(() => !signal?.aborted && open(url));
        output({pending: 'Complete sign-in in the browser.'});
        return true;
      });
  });
  const result = await exit;
  if (result === 0) await approval;
  // A user may approve in a different browser and then dismiss the URL
  // prompt. Only a completed device login and verified account count.
  check(offered && result === 0 && !signal?.aborted,
    'Login incomplete. Check status or use device login in your terminal.');
  const account = auth(cli);
  check(account.loggedIn, 'Login not verified.');
  output(account);
}

function caller(cli) {
  const id = cli.binary.env.CODEX_THREAD_ID;
  check(/^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/i.test(id), 'No Codex thread ID.');
  const session = cli.json('session', 'current');
  check(session.agent === 'Codex' && session.session_id === id &&
    ['caller-env', 'ancestry'].includes(session.resolution) &&
    ['active', 'idle'].includes(session.status) && session.worktree_path &&
    realpathSync(session.worktree_path) === realpathSync(cli.binary.cwd),
    'Cannot verify this Codex session. Run from its checkout root.');
  return id;
}

export function remoteSession(cli, id = caller(cli)) {
  const {sessions} = cli.json('stream', 'list', '--live');
  check(Array.isArray(sessions) && sessions.every(s => typeof s?.sessionId === 'string' &&
    typeof s.agent === 'string'), 'Live status unknown.');
  const matches = sessions.filter(s => s.sessionId === id);
  check(matches.length <= 1 && (!matches.length || matches[0].agent.toLowerCase() === 'codex'),
    'Ambiguous remote session.');
  if (!matches.length) return null;
  const {streamId, state, you, lastEventAt, messageCount} = matches[0];
  return {streamId, state, you, lastEventAt, messageCount};
}

export function live(cli) {
  return Boolean(remoteSession(cli));
}

// Only pass known state codes through. Cloud messages or session details can
// contain repository data. This optional input comes from CLI change 2067
// (status_codex_cloud.go). The plugin branch CLI omits the report.
const cloudStates = new Set(['disabled', 'unavailable', 'unidentified', 'unobserved',
  'worktree_mismatch', 'profile_mismatch', 'ended', 'stale', 'degraded', 'no_turn',
  'active', 'recorded']);

export function status(cli) {
  const s = cli.json('status');
  if (s.error || typeof s.enabled !== 'boolean') {
    // CLI settings errors may include private file names or content.
    const reason = ['not set up', 'not a git repository'].includes(s.error) ? s.error :
      'failed to load settings or invalid status';
    return {error: reason};
  }
  const projectAgents = Array.isArray(s.agents) ? s.agents : [];
  const userHooks = Array.isArray(s.user_hooks) ? s.user_hooks : [];
  const agents = new Set([...projectAgents, ...userHooks]);
  // Older CLIs expose plugin health only as a report. Selection alone
  // does not establish that an enabled plugin has delivered a hook.
  if (s.enabled && Array.isArray(s.recent_plugin_agents)) {
    for (const agent of s.recent_plugin_agents) agents.add(agent);
  }
  return {enabled: s.enabled, enabledBy: s.enabled_by, agents: [...agents], projectAgents, userHooks,
    backend: s.checkpoint_backend,
    ...(s.codex_cloud == null ? {} : {
      codexCloudState: cloudStates.has(s.codex_cloud.state) ? s.codex_cloud.state : 'unknown'
    }),
    uncovered: s.uncovered_agents, outdated: s.hooks_outdated,
    pluginCapture: s.plugin_capture, shadowed: s.user_hooks_shadowed, codexHookIssue: s.codex_hooks?.state,
    ignoredSettings: Boolean(s.user_settings_error || s.user_settings_ignored?.length)};
}

export function preview(cli, stopped) {
  const {env, file} = cli.binary;
  for (const key of ['ENTIRE_TOKEN', 'ENTIRE_STREAM_ALLOW_BUILTIN_REDACTION', 'ENTIRE_STREAM_API',
    'ENTIRE_STREAM_REPO_ID', 'ENTIRE_STREAM_ATTACH_DETACHED', 'ENTIRE_WEB_BASE_URL']) {
    check(!env[key], 'Unsupported stream override: ' + key);
  }
  check(discover({...env, ENTIRE_CODEX_BIN: ''}, cli.binary.cwd).file === file,
    'Stream requires the selected Entire CLI first on PATH.');
  const id = caller(cli);
  const capture = status(cli);
  check(!capture.error, 'Capture status unavailable. Check settings before streaming.');
  check(!capture.ignoredSettings, 'Resolve ignored settings before streaming.');
  const account = auth(cli);
  check(account.loggedIn && account.account && account.context && account.server, 'Verify your Entire login.');
  const repo = cli.json('repo', 'view');
  check(repo.repoId && /^(gh|et)\/[^/\s]+\/[^/\s]+$/.test(repo.repo) &&
    typeof repo.private === 'boolean' && /^https:\/\//.test(repo.apiUrl),
    'Repository, visibility or destination unknown.');
  const destination = new URL(repo.apiUrl);
  check(/^(?:[a-z0-9-]+\.)*entire\.io$/.test(destination.hostname) && !destination.port &&
    !destination.username && !destination.password && !destination.search &&
    !destination.hash && destination.pathname === '/', 'Invalid API origin.');
  const version = cli.run(['stream', 'version']);
  // Restrict automatic uploads to the reviewed 0.3 release line.
  // Require a build identity, then check the installed attach contract.
  check(/^entire-stream 0\.3\.(?:0|[1-9]\d*) \([a-f0-9]{12,40}\)$/.test(version),
    'Expected a stable entire-stream 0.3.x release with a recorded commit.');
  const help = cli.run(['agent-help', 'stream', 'attach']).replace(/\s+/g, ' ');
  check(help.includes('<agent>:<session-id>') && /\bCodex\b/.test(help) &&
    help.includes('whole session so far with built-in, repository, and user redaction rules applied') &&
    help.includes('runs in the foreground'), 'Cannot verify Codex attach and redaction support.');
  // An attach stop deliberately leaves a resumable server record. Only this
  // server's clean stop for the same target can explain an open record.
  const remote = remoteSession(cli, id);
  const target = {id, ...account, repo: repo.repo, repoId: repo.repoId,
    visibility: repo.private ? 'private' : 'public', destination: destination.origin};
  if (remote) {
    check(stopped?.cwd === cli.binary.cwd && isDeepStrictEqual(stopped.target, target) &&
      remote.you === true && remote.state === 'open' && typeof remote.streamId === 'string' &&
      remote.streamId.length > 0 && stopped.streamId === remote.streamId &&
      typeof remote.lastEventAt === 'string' && Date.parse(remote.lastEventAt) <= stopped.at,
      'Open session without a matching clean stop. Check for another uploader.');
  }
  // Use the same machine interface as entire-stream. Retain all rule contents
  // in memory for comparison, never print them or put them in command arguments.
  const rules = cli.json('redaction-config');
  const scanners = ['betterleaks', 'goredact'].filter(k => rules.scanners?.[k] === true);
  check(rules.user_rules_checked === true && !rules.warnings?.length && scanners.length,
    'Redaction coverage incomplete. Resolve warnings before streaming.');
  const scope = {...target, resume: Boolean(remote), version, scanners, pii: rules.pii?.enabled === true, packs: rules.packs?.length ?? 0,
    repositoryRules: Object.keys(rules.inline ?? {}).length, userRules: rules.user_rules?.length ?? 0};
  const stat = statSync(file);
  return {scope, target, remote, rules, executable: [file, stat.dev, stat.ino, stat.mtimeMs]};
}

function report(data) {
  console.log(JSON.stringify(data));
}

export async function stream(cli, input = process.stdin, output = report, previousStop) {
  check(process.platform !== 'win32', 'Use foreground attach in your own terminal on Windows.');
  const initial = preview(cli, previousStop);
  const nonce = randomUUID();
  const lines = createInterface({input, terminal: false});
  let child;
  let stopped = false;
  let ready = false;
  let timeout;
  function stop() {
    if (stopped) return;
    stopped = true;
    clearTimeout(timeout);
    if (child?.connected) child.disconnect();
    lines.close();
  }
  process.once('SIGINT', stop);
  process.once('SIGTERM', stop);
  process.once('SIGHUP', stop);
  const expires = Date.now() + 120000;
  timeout = setTimeout(stop, 120000);
  try {
    const action = initial.remote ? 'Resume this stopped stream?' : 'Start streaming?';
    const request = {preview: initial.scope,
      notice: action + ' Shares prior history and future activity. Redaction may miss secrets.',
      confirm: 'start ' + nonce, cancel: 'cancel', expires};
    const answer = await new Promise(resolve => {
      lines.once('line', line => {
        lines.on('line', stop);
        lines.on('close', stop);
        resolve(line);
      });
      lines.once('close', () => resolve('cancel'));
      output(request);
    });
    if (stopped || answer !== 'start ' + nonce) return output({cancelled: true});
    const current = preview(cli, previousStop);
    await new Promise(resolve => setImmediate(resolve));
    check(!stopped && Date.now() < expires && isDeepStrictEqual(initial, current),
      'Stream scope changed or expired. Request fresh consent.');
    clearTimeout(timeout);
    const {id} = current.scope;
    child = fork(new URL('./supervisor.mjs', import.meta.url), [], {
      env: cli.binary.env, cwd: cli.binary.cwd, execArgv: [],
      stdio: ['ignore', 'pipe', 'ignore', 'ipc']
    });
    child.send({file: cli.binary.file, id}, error => { if (error) stop(); });
    timeout = setTimeout(stop, 30000);
    let streamId = current.remote?.streamId;
    const messages = createInterface({input: child.stdout});
    messages.on('line', line => {
      if (ready || stopped) return;
      const prefix = 'entire stream: live: session ' + id + ' at ';
      if (!line.startsWith(prefix)) return;
      const link = line.slice(prefix.length).split(' ')[0];
      if (link !== 'https://entire.com/' + current.scope.repo + '/live/' + id) return stop();
      clearTimeout(timeout);
      // Bind a new upload to its remote record before returning the link.
      // A missing listing must not prevent stopping the foreground upload.
      if (!streamId) {
        try {
          const attached = remoteSession(cli, id);
          if (attached?.you === true && attached.state === 'open') streamId = attached.streamId;
        } catch {
          // Keep immediate resume disabled when the identity is unavailable.
        }
      }
      ready = true;
      output({streaming: id, link, stop: 'Send stop and a newline to this same terminal.'});
    });
    const code = await new Promise(resolve => {
      child.once('error', () => resolve(null));
      child.once('exit', resolve);
    });
    check(ready && stopped && code === 0, 'Attach ended unexpectedly. Verify live status before retrying.');
    output({localUploadStopped: id, resumable: Boolean(streamId)}, {
      cwd: cli.binary.cwd, target: current.target, at: Date.now(), streamId
    });
  } finally {
    stop();
    process.off('SIGINT', stop);
    process.off('SIGTERM', stop);
    process.off('SIGHUP', stop);
  }
}

export async function main(action) {
  const cli = installed();
  switch (action) {
    case 'path': return process.stdout.write(cli.binary.env.PATH);
    case 'version': return report({executable: cli.binary.file, version: cli.run(['version']).split('\n')[0]});
    case 'login': return login(cli);
    case 'auth': return report(auth(cli));
    case 'status': return report(status(cli));
    case 'stream-status': {
      const remoteOpen = live(cli);
      return report({remoteOpen, localState:'unknown', live:remoteOpen});
    }
    case 'stream-check': return report(preview(cli).scope);
    case 'stream': return stream(cli);
    default: throw new Error('Expected version, auth, login, status, stream-status, stream-check or stream.');
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  main(process.argv[2]).catch(err => {
    console.error(err.code ? 'Runtime failed: ' + err.code : err.message);
    process.exitCode = 1;
  });
}
