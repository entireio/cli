import test from 'node:test';
import assert from 'node:assert/strict';
import {existsSync, readFileSync} from 'node:fs';

const file = path => new URL(path, import.meta.url);
const json = path => JSON.parse(readFileSync(file(path), 'utf8'));

test('marketplace installs the declared skill, icons and local runtime', () => {
  const manifest = json('plugin.json');
  const entry = json('../../.agents/plugins/marketplace.json').plugins.find(p => p.name === manifest.name);
  assert.deepEqual(entry.source, {source: 'local', path: './plugins/entire-cli'});
  assert.equal(entry.category, 'Developer Tools');
  assert.equal(entry.policy.authentication, 'ON_USE');
  const ui = manifest.extensions['com.openai'].interface;
  for (const path of [ui.logo, ui.logoDark, 'skills/entire-cli/SKILL.md',
    'skills/entire/SKILL.md', 'skills/entire-cli/scripts/setup.mjs', 'skills/entire-cli/scripts/codex.mjs', 'skills/entire-cli/scripts/supervisor.mjs']) assert.ok(existsSync(file(path)));
  const server = json('mcp.json').mcpServers[manifest.name];
  assert.equal(server.type, 'stdio');
  assert.equal(server.command, 'node');
  assert.deepEqual(server.args, ['${PLUGIN_ROOT}/skills/entire-cli/scripts/server.mjs']);
  const source = readFileSync(file(server.args[0].replace('${PLUGIN_ROOT}/', '')), 'utf8');
  assert.ok(source.includes("version: '" + manifest.version + "'"));
});

test('hosted Entire uses its own OAuth transport alongside the local CLI', () => {
  const servers = json('mcp.json').mcpServers;
  assert.deepEqual(Object.keys(servers).sort(), ['entire', 'entire-cli']);
  assert.deepEqual(servers.entire, {
    type: 'streamable-http', url: 'https://mcp.entire.com/mcp'
  });
});

test('portable manifest explicitly routes all seven Codex lifecycle hooks', () => {
  const hooks = json('plugin.json').extensions['com.openai'].hooks;
  assert.equal(hooks, './hooks/hooks.json');
  const events = json(hooks).hooks;
  assert.deepEqual(Object.keys(events).sort(), [
    'PostToolUse', 'SessionEnd', 'SessionStart', 'Stop', 'SubagentStart', 'SubagentStop', 'UserPromptSubmit'
  ]);
  for (const [event, groups] of Object.entries(events)) {
    const verb = event.replace(/[A-Z]/g, c => '-' + c.toLowerCase()).slice(1);
    assert.equal(groups[0].hooks[0].command, 'node "${PLUGIN_ROOT}/skills/entire-cli/scripts/hook.mjs" ' + verb);
  }
  assert.ok(existsSync(file('skills/entire-cli/scripts/hook.mjs')));
});
