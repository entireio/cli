// Live streaming for the Entire plugin, with the user's approval.
//
// Grok runs `entire stream attach --detach grok:this-session`, which on its own
// is refused: "this-session" is not a session ID. Only this script's PreToolUse
// hook turns it into a start that works, once, and makes Grok ask the user
// first. So a hook that crashed, timed out or was switched off uploads nothing.
import {randomUUID} from 'node:crypto';
import {spawn, spawnSync} from 'node:child_process';
import {accessSync, constants, existsSync, mkdirSync, readFileSync, realpathSync, renameSync, rmSync, statSync, writeFileSync} from 'node:fs';
import {delimiter, dirname, isAbsolute, join, relative, sep} from 'node:path';
import {setTimeout as sleep} from 'node:timers/promises';
import {fileURLToPath} from 'node:url';
import {isDeepStrictEqual} from 'node:util';

const self = fileURLToPath(import.meta.url);
const COMMANDS = {
  'entire stream attach --detach grok:this-session': 'start',
  'entire stream status grok:this-session': 'status',
  'entire stream stop grok:this-session': 'stop',
};
// A command that starts a stream another way, wherever it is in the command:
// after a wrapper, in quotes, with options. This keeps Grok from skipping the
// question by accident or by a simple variation; it is not a sandbox.
const DIRECT = /(?<![\w.-])(?:entire(?:\.exe)?["']?(?:\s+-\S+(?:\s+[^-\s]\S*)?)*\s+["']?stream|entire-stream(?:\.exe)?)["']?(?:\s+-\S+(?:\s+[^-\s]\S*)?)*\s+["']?(?:attach|claude|codex|cursor|droid|grok|opencode|pi)(?![\w.-])(?![^;&|\n]*\s(?:-h|--help)\b)/;
// A single command that only prints or searches text.
const MENTION = /^\s*(?:echo|printf|grep|rg|git\s+(?:commit|log|grep))\s[^;&|`$()<>\n]*$/;
const SESSION = /^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$/i;
const APPROVAL_MS = 5 * 60 * 1000;
// Settings that would send the stream elsewhere, as someone else or less redacted
// than the prompt says.
const OVERRIDES = ['ENTIRE_TOKEN', 'ENTIRE_STREAM_ALLOW_BUILTIN_REDACTION', 'ENTIRE_STREAM_API', 'ENTIRE_STREAM_REPO_ID',
  'ENTIRE_STREAM_ATTACH_DETACHED', 'ENTIRE_WEB_BASE_URL'];

function check(condition, message) {
  if (!condition) throw new Error(message);
}

function readJSON(file) {
  try { return JSON.parse(readFileSync(file, 'utf8')); } catch { return undefined; }
}

function writeJSON(file, value) {
  const temporary = file + '.' + randomUUID();
  writeFileSync(temporary, JSON.stringify(value), {mode: 0o600});
  renameSync(temporary, file);
}

const requestFile = (data, id) => join(data, id + '.request.json');
// Present while the session may stream. Only start creates it, so once anyone
// removes it nothing brings the stream back. What its worker reports is apart.
const streamFile = (data, id) => join(data, id + '.stream.json');
const workerFile = (data, id) => join(data, id + '.worker.json');

function alive(pid) {
  try { process.kill(pid, 0); return true; } catch (error) { return error.code === 'EPERM'; }
}

// The stream this plugin runs for session id, if it is starting or running.
function running(data, id) {
  const starter = readJSON(streamFile(data, id));
  if (!starter) return undefined;
  const stream = readJSON(workerFile(data, id)) ?? starter;
  return alive(stream.pid) && isOurs(stream.pid, id) ? stream : undefined;
}

// Whether process pid is this script working for session id, not a later
// process that was given the same number.
function isOurs(pid, id) {
  const {stdout} = spawnSync('ps', ['-ww', '-o', 'args=', '-p', String(pid)], {encoding: 'utf8'});
  return !stdout || stdout.includes(id);
}

function inside(root, path) {
  const rel = relative(root, path);
  return !isAbsolute(rel) && rel !== '..' && !rel.startsWith('..' + sep);
}

// The entire on PATH, never one from the repository Grok is working in.
function findEntire(cwd) {
  let root = realpathSync(cwd);
  while (!existsSync(join(root, '.git')) && dirname(root) !== root) root = dirname(root);
  check(dirname(root) !== root, 'Streaming needs a git repository.');
  const dirs = [];
  for (const dir of (process.env.PATH || '').split(delimiter)) {
    try { if (isAbsolute(dir) && !inside(root, realpathSync(dir))) dirs.push(dir); } catch { /* missing */ }
  }
  for (const dir of dirs) {
    try {
      const file = realpathSync(join(dir, 'entire'));
      accessSync(file, constants.X_OK);
      if (!statSync(file).isFile() || inside(root, file)) continue;
      // The stream runs `entire` from PATH itself: it must be this one.
      return {file: join(dir, 'entire'), path: [dir, ...dirs.filter(d => d !== dir)].join(delimiter)};
    } catch { /* not here */ }
  }
  throw new Error('The Entire CLI is not installed: run /entire setup.');
}

function entire({file, path}, cwd, args) {
  const result = spawnSync(file, args, {cwd, env: {...process.env, PATH: path}, encoding: 'utf8', timeout: 12000,
    maxBuffer: 16 * 1024 * 1024, stdio: ['ignore', 'pipe', 'pipe']});
  check(!result.error && result.status === 0, '`entire ' + args.join(' ') + '` failed.');
  // Help is on stderr.
  return args.at(-1) === '-h' ? result.stderr + result.stdout : result.stdout;
}

function entireJSON(cli, cwd, ...args) {
  try { return JSON.parse(entire(cli, cwd, [...args, '--json'])); }
  catch (error) { throw error instanceof SyntaxError ? new Error('`entire ' + args.join(' ') + '` gave no JSON.') : error; }
}

// Everything the user approves: who streams what, where, how it is redacted
// and with which CLI. Compared again just before the upload.
function scope(cli, cwd, id) {
  for (const key of OVERRIDES) check(!process.env[key], key + ' is set: unset it to stream from Grok.');
  const help = entire(cli, cwd, ['stream', 'attach', '-h']).replace(/\s+/g, ' ');
  check(help.includes('grok:<session-id>') && help.includes('built-in, repository, and user redaction rules'),
    'The stream plugin does not support Grok yet: run `entire plugin upgrade stream`.');
  const auth = entireJSON(cli, cwd, 'auth', 'status');
  check(auth.logged_in === true && auth.user && auth.server, 'Not logged in to Entire: run /entire login.');
  const repo = entireJSON(cli, cwd, 'repo', 'view');
  check(repo.repoId && repo.repo && typeof repo.private === 'boolean' && repo.apiUrl, 'This repository is not on Entire.');
  const rules = entireJSON(cli, cwd, 'redaction-config');
  const scanners = Object.keys(rules.scanners ?? {}).filter(name => rules.scanners[name] === true);
  check(rules.user_rules_checked === true && !rules.warnings?.length && scanners.length,
    'The redaction rules have problems: run `entire redaction-config` and fix them first.');
  const {ino, mtimeMs, size} = statSync(cli.file);
  return {id, cwd, user: auth.user, context: auth.context, server: auth.server, repo: repo.repo, repoId: repo.repoId,
    private: repo.private, apiUrl: repo.apiUrl, rules, cli: [cli.file, ino, mtimeMs, size]};
}

// Grok's prompt shows at most 256 characters of this, on one line: what matters
// most comes first. The command above it has the session's ID.
function question(s) {
  const scanners = Object.keys(s.rules.scanners).filter(name => s.rules.scanners[name] === true).join('+');
  const repository = Object.keys(s.rules.inline ?? {}).length + (s.rules.packs?.length ?? 0);
  return 'Stream this session live, all of it so far included? ' +
    (s.private ? 'Anyone with access to ' + s.repo + ' can watch.' : s.repo + ' is PUBLIC: anyone may watch.') +
    ' Redaction can miss secrets (' + scanners + ', ' + repository + ' repo + ' + (s.rules.user_rules?.length ?? 0) + ' own rules, PII ' +
    (s.rules.pii?.enabled ? 'on' : 'off') + '). As ' + s.user + ' on ' + s.server + '.';
}

const quote = text => "'" + text.replaceAll("'", "'\\''") + "'";

// hook answers Grok's PreToolUse event. It says nothing about commands that
// don't stream.
function hook(event, data) {
  const command = event.toolInput?.command;
  if (typeof command !== 'string') return undefined;
  const action = COMMANDS[command.trim()];
  if (action && event.toolName === 'monitor') return {decision: 'deny', reason: 'Not run: use the shell tool for this command, not monitor.'};
  if (!action) {
    return DIRECT.test(command) && !MENTION.test(command) ? {decision: 'deny', reason: 'Not run: streaming from Grok needs the user\'s approval. Follow "Streaming a session" in the entire-cli skill.'} : undefined;
  }
  const id = event.sessionId;
  try {
    check(SESSION.test(id), 'Unknown Grok session.');
    const own = ' The user can stream it from their own terminal, in this repository. That starts at once, sharing the session so far: entire stream attach grok:' + id;
    check(process.platform !== 'win32', 'Streaming from inside Grok is not available on Windows yet.' + own);
    let args = [action, data, id];
    let reply = {};
    if (action === 'start') {
      check(!event.subagentType, 'A subagent cannot stream the session.');
      check(!running(data, id), 'This session is already streaming.');
      check(event.permissionMode !== 'bypassPermissions', 'Grok approves everything without asking right now, so it cannot ask about this.' + own);
      const cli = findEntire(event.cwd);
      const approved = scope(cli, event.cwd, id);
      const nonce = randomUUID();
      mkdirSync(data, {recursive: true, mode: 0o700});
      writeJSON(requestFile(data, id), {nonce, expires: Date.now() + APPROVAL_MS, cli, approved});
      args = [...args, nonce];
      reply = {permissionDecision: 'ask', permissionDecisionReason: question(approved)};
    }
    const rewritten = [process.execPath, self, ...args].map(quote).join(' ');
    return {hookSpecificOutput: {hookEventName: 'PreToolUse', ...reply, updatedInput: {...event.toolInput, command: rewritten}}};
  } catch (error) {
    return {decision: 'deny', reason: error.message};
  }
}

// The Grok process this command runs under: its end stops the stream too.
function grokProcess() {
  // On Linux comm is a thread's name, which a program can change.
  const column = process.platform === 'linux' ? 'args=' : 'comm=';
  const table = spawnSync('ps', ['-axo', 'pid=,ppid=,' + column], {encoding: 'utf8', maxBuffer: 16 * 1024 * 1024}).stdout || '';
  const processes = new Map(table.split('\n').map(line => /^\s*(\d+)\s+(\d+)\s+(.*)$/.exec(line)).filter(Boolean)
    .map(([, pid, parent, name]) => [Number(pid), {parent: Number(parent), name}]));
  for (let pid = process.ppid; processes.has(pid); pid = processes.get(pid).parent) {
    const {name} = processes.get(pid);
    const program = column === 'args=' ? name.split(' ')[0] : name;
    if (/^(?:grok|gork$|agent$)/.test(program.split('/').pop())) return pid; // the names Grok installs
  }
  return undefined;
}

async function start(data, id, nonce) {
  const request = readJSON(requestFile(data, id));
  rmSync(requestFile(data, id), {force: true}); // one use
  check(request?.nonce === nonce && Date.now() < request.expires, 'Not started: the approval is missing or too old. Ask again.');
  const {cli, approved} = request;
  check(isDeepStrictEqual(JSON.parse(JSON.stringify(scope(cli, approved.cwd, id))), approved),
    'Not started: the account, repository, redaction rules or CLI changed since the approval. Ask again.');
  const grok = grokProcess();
  check(grok, 'Not started: cannot tell when this Grok session ends.');
  check(!running(data, id), 'This session is already streaming.');
  rmSync(workerFile(data, id), {force: true});
  writeJSON(streamFile(data, id), {pid: process.pid});
  const worker = spawn(process.execPath, [self, 'worker', data, id, cli.file, String(grok)],
    {cwd: approved.cwd, env: {...process.env, PATH: cli.path}, detached: true, stdio: 'ignore'});
  worker.unref();
  for (let waited = 0; waited < 30000 && alive(worker.pid); waited += 100) {
    const {link} = readJSON(workerFile(data, id)) ?? {};
    if (link) return 'Streaming this session to Entire: ' + link + '\nIt stops when the user runs /entire stream off or ends the session.';
    await sleep(100);
  }
  const {error} = readJSON(workerFile(data, id)) ?? {};
  await stop(data, id);
  throw new Error('Streaming did not start. ' + (error || 'Entire did not answer in time.'));
}

// worker owns the upload. Removing the session's stream file stops it.
async function worker(data, id, file, grok) {
  writeJSON(workerFile(data, id), {pid: process.pid});
  const child = spawn(file, ['stream', 'attach', 'grok:' + id], {detached: true, stdio: ['ignore', 'pipe', 'pipe']});
  const signal = name => { try { process.kill(-child.pid, name); } catch { /* gone */ } };
  let output = '';
  let ended = false;
  let link;
  const read = chunk => {
    if (link) return;
    output = (output + chunk).slice(-16384);
    link = /^entire stream: live: session \S+ at (\S+)/m.exec(output)?.[1];
    if (link) writeJSON(workerFile(data, id), {pid: process.pid, link});
  };
  child.stdout.on('data', read);
  child.stderr.on('data', read);
  const exit = new Promise(resolve => {
    child.once('error', resolve);
    child.once('close', resolve);
  }).then(() => { ended = true; });
  while (!ended && existsSync(streamFile(data, id)) && alive(Number(grok))) await Promise.race([exit, sleep(250)]);
  if (!ended) {
    signal('SIGTERM');
    await Promise.race([exit, sleep(4000)]);
    signal('SIGKILL');
  }
  if (!link) writeJSON(workerFile(data, id), {pid: process.pid, error: output.trim().split('\n').slice(-3).join('\n')});
  process.exit(0);
}

async function stop(data, id) {
  const stream = running(data, id);
  rmSync(streamFile(data, id), {force: true});
  if (!stream || stream.pid === process.pid) return 'This session is not streaming from this plugin.';
  for (let waited = 0; waited < 6000; waited += 100) {
    if (!alive(stream.pid)) return 'Stopped streaming. What was already shared stays on Entire.';
    await sleep(100);
  }
  throw new Error('The stream is still stopping: check /entire stream status.');
}

function status(data, id) {
  const stream = running(data, id);
  if (!stream) return 'This session is not streaming from this plugin.';
  return stream.link ? 'Streaming: ' + stream.link : 'Starting to stream.';
}

async function main([action, ...args]) {
  if (action === 'hook' || action === 'session-end') {
    const event = JSON.parse(readFileSync(0, 'utf8'));
    const data = process.env.GROK_PLUGIN_DATA;
    if (!data) return undefined;
    if (action === 'hook') {
      const reply = hook(event, data);
      return reply && JSON.stringify(reply);
    }
    if (SESSION.test(event.sessionId)) {
      for (const file of [requestFile, streamFile]) rmSync(file(data, event.sessionId), {force: true});
    }
    return undefined;
  }
  const run = {start, stop, status, worker}[action];
  check(run && SESSION.test(args[1]), 'Run /entire stream in Grok.');
  return run(...args);
}

main(process.argv.slice(2)).then(text => { if (text) console.log(text); }, error => {
  console.error(error.message);
  process.exitCode = 1;
});
