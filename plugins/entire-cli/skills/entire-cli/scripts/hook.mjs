import {spawnSync} from 'node:child_process';
import {join, delimiter} from 'node:path';
import {discover} from './codex.mjs';
import {cloudSetup} from './setup.mjs';
import {endSession} from './lifecycle.mjs';

const verbs = new Set(['session-start', 'session-end', 'user-prompt-submit', 'stop',
  'post-tool-use', 'subagent-start', 'subagent-stop']);

async function run(verb) {
  if (!verbs.has(verb)) return;
  const cwd = process.cwd();
  const env = process.env;
  if (verb === 'session-start' && env.ENTIRE_CODEX_CLOUD === '1') {
    try { await cloudSetup(env, cwd, AbortSignal.timeout(90000)); }
    catch { console.error('Entire cloud setup unavailable. Check the release network and run $entire setup.'); }
  }
  let input;
  if (verb === 'session-end' || verb === 'session-start') {
    const chunks = [];
    let bytes = 0;
    for await (const chunk of process.stdin) {
      bytes += chunk.length;
      if (bytes > 1024 * 1024) return;
      chunks.push(chunk);
    }
    input = Buffer.concat(chunks);
    const payload = JSON.parse(input);
    const ending = verb === 'session-end';
    if (payload.hook_event_name !== (ending ? 'SessionEnd' : 'SessionStart')) return;
    if (ending || ['clear', 'resume'].includes(payload.source)) {
      try { endSession(env.HOME, cwd, payload.session_id); } catch { /* capture still runs */ }
    }
  }
  if (env.ENTIRE_CODEX_CAPTURE === 'off') return;
  // Never turn a workspace executable into a trusted hook. The CLI handles
  // eligibility, project/user hook precedence and stdin parsing.
  const search = [env.PATH];
  if (env.HOME) search.push(join(env.HOME, '.local/bin'), join(env.HOME, '.entire-codex-bin/current'));
  const binary = discover({...env, PATH:search.join(delimiter)}, cwd);
  const child = spawnSync(binary.file, ['hooks', 'codex', '--plugin-capture', '--scope=user/v1', verb],
    {cwd, env:binary.env, stdio:[input ? 'pipe' : 'inherit', 'pipe', 'ignore'], input,
      timeout:verb === 'session-end' ? 2400 : 27000, maxBuffer:1024 * 1024});
  if (child.status === 0 && child.stdout.length) process.stdout.write(child.stdout);
}

run(process.argv[2]).catch(() => {
  // No CLI, old CLI or missing checkout: leave ordinary Codex sessions alone.
});
