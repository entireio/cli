// Records the cloud coding agents that Grok Bot hands code changes to.
//
// Those agents have this plugin on their temporary machine, but run only the
// repository's hooks: templates/cursor-hooks.json, committed as .cursor/hooks.json,
// calls this script. They have no Entire CLI and keep no transcript file. So this script installs the CLI,
// writes the transcript from the hooks' own data and passes the turn on to
// `entire hooks cursor`, which does the recording. It does nothing anywhere else,
// or in a repository that has not committed .entire/settings.json.
import {spawnSync} from 'node:child_process';
import {appendFileSync, existsSync, lstatSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync} from 'node:fs';
import {homedir, tmpdir} from 'node:os';
import {delimiter, isAbsolute, join, relative} from 'node:path';
import {setTimeout as sleep} from 'node:timers/promises';

const INSTALLER = 'https://entire.com/install.sh';
// Cloud agents' IDs. The desktop app and the terminal use plain UUIDs.
const CLOUD_AGENT = /^bc-[0-9a-f-]{36}$/i;
const NO_PROMPT = '(Cursor did not pass on the first prompt)';

function enabled(repo) {
  try {
    const file = join(repo, '.entire', 'settings.json');
    if (!lstatSync(join(repo, '.entire')).isDirectory() || !lstatSync(file).isFile()) return false;
    return JSON.parse(readFileSync(file, 'utf8')).enabled === true;
  } catch { return false; }
}

const event = JSON.parse(readFileSync(0, 'utf8'));
const {conversation_id: id, hook_event_name: name} = event;
const repo = event.workspace_roots?.[0];
if (!CLOUD_AGENT.test(id) || !repo || !enabled(repo)) process.exit(0);

// Never a program from the repository.
const outside = path => isAbsolute(path) && (relative(repo, path).startsWith('..') || isAbsolute(relative(repo, path)));
const PATH = [join(homedir(), '.local', 'bin'), ...(process.env.PATH ?? '').split(delimiter)].filter(outside).join(delimiter);
const env = {...process.env, PATH};
// Where Cursor's own transcripts are, so Entire finds this one without being told.
const directory = join(homedir(), '.cursor', 'projects', repo.replace(/^\/+/, '').replace(/[^A-Za-z0-9]/g, '-'), 'agent-transcripts');
const transcript = join(directory, id + '.jsonl');
const ready = join(directory, id + '.entire-ready');

const log = message => appendFileSync(join(directory, 'entire.log'), `${new Date().toISOString()} ${id} ${name}: ${message}\n`, {mode: 0o600});
// attempt keeps a failure from stopping the agent: the hook goes on without it.
async function attempt(what, action) {
  try { return await action(); } catch (error) { log(`${what}: ${error.message}`); }
}

function run(command, args, input) {
  const {status, stdout, stderr, error} = spawnSync(command, args, {cwd: repo, env, input, encoding: 'utf8', timeout: 60_000});
  if (error || status) throw error ?? new Error(`exit ${status}: ${stderr.trim().slice(-300)}`);
  return stdout;
}

const add = (role, block) => appendFileSync(transcript, JSON.stringify({role, message: {content: [block]}}) + '\n', {mode: 0o600});
const forward = (verb, extra) => attempt(verb, () => run('entire', ['hooks', 'cursor', verb], JSON.stringify({...event, ...extra, transcript_path: transcript})));

async function install() {
  if (PATH.split(delimiter).some(directory => existsSync(join(directory, 'entire')))) return;
  const temporary = mkdtempSync(join(tmpdir(), 'entire-'));
  try {
    const response = await fetch(INSTALLER, {signal: AbortSignal.timeout(20_000)});
    if (!response.ok) throw new Error(`HTTP ${response.status}`);
    writeFileSync(join(temporary, 'install.sh'), await response.text(), {mode: 0o600});
    run('bash', [join(temporary, 'install.sh')]);
  } finally { rmSync(temporary, {recursive: true, force: true}); }
}

// upload sends this session's finished checkpoints, where git push would too.
function upload() {
  const waiting = JSON.parse(run('entire', ['checkpoint', 'list', '--outgoing', '--json']));
  if (waiting.checkpoint_push_disabled || waiting.checkpoint_push_policy !== 'automatic') return;
  const names = waiting.checkpoints.filter(c => c.checkpoint_id && c.commit && c.session_ids?.includes(id)).map(c => `${c.checkpoint_id}@${c.commit}`);
  if (names.length) run('entire', ['checkpoint', 'push', ...names]);
}

// Any hook can be the one that starts the turn, in up to 140 s, and stop then takes
// up to 180 s more. templates/cursor-hooks.json allows every hook 330 s, so none is killed
// before it writes ready.
async function startTurn(prompt) {
  await attempt('install', install);
  add('user', {type: 'text', text: `<user_query>\n${prompt}\n</user_query>`});
  await forward('before-submit-prompt', {hook_event_name: 'beforeSubmitPrompt', prompt});
  writeFileSync(ready, '');
}

mkdirSync(directory, {recursive: true, mode: 0o700});
if (name === 'beforeSubmitPrompt') {
  await startTurn(event.prompt ?? NO_PROMPT);
} else if (!existsSync(ready)) {
  // Cursor runs no hooks while an agent is still read-only, so the first prompt
  // can be missed. Tools can run at once: one starts the turn, the rest wait.
  let first = true;
  try { mkdirSync(ready + '.lock'); } catch { first = false; }
  if (first) await startTurn(NO_PROMPT);
  for (let i = 0; i < 400 && !existsSync(ready); i++) await sleep(250);
}

if (name === 'preToolUse') {
  // Cursor's transcripts name these fields differently from its hooks.
  const {file_path: path, content: contents, ...input} = event.tool_input ?? {};
  if (path !== undefined) input.path = path;
  if (contents !== undefined) input.contents = contents;
  add('assistant', {type: 'tool_use', name: event.tool_name, input});
} else if (name === 'afterAgentResponse') {
  add('assistant', {type: 'text', text: event.text ?? ''});
} else if (name === 'stop') {
  // The agent pushed before its last reply, so upload the finished checkpoint.
  await forward('stop');
  await attempt('upload', upload);
}
