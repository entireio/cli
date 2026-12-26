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
