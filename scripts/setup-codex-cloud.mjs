// Run from a trusted marketplace snapshot during private environment
// provisioning. Never run this from a task checkout or from a plugin hook.
import {execFileSync} from 'node:child_process';
import {readFileSync, realpathSync} from 'node:fs';
import {isAbsolute, join} from 'node:path';
import {fileURLToPath} from 'node:url';
import {configure} from '../plugins/entire-cli/skills/entire-cli/scripts/setup.mjs';

const root = realpathSync(fileURLToPath(new URL('../', import.meta.url)));
const plugin = join(root, 'plugins', 'entire-cli');
const manifest = path => JSON.parse(readFileSync(join(path, 'plugin.json'), 'utf8'));

async function provision(codex) {
  if (!isAbsolute(codex || '') || !isAbsolute(process.env.HOME || '') ||
      !isAbsolute(process.env.CODEX_HOME || '')) {
    throw Error('Provide absolute paths for the Codex executable, HOME and CODEX_HOME.');
  }
  const run = (...args) => execFileSync(codex, ['plugin', ...args], {
    cwd:root, encoding:'utf8', stdio:['ignore', 'pipe', 'pipe'], timeout:60000
  });
  const expected = manifest(plugin);
  try {
    run('marketplace', 'add', root);
  } catch (error) {
    if (error.stderr?.includes('already added from a different source')) {
      throw Error('Entire marketplace already registered elsewhere. Reuse the original snapshot path or a fresh CODEX_HOME.');
    }
    throw error;
  }
  const result = JSON.parse(run('add', 'entire-cli@entire-cli', '--json'));
  if (result.pluginId !== 'entire-cli@entire-cli' || result.version !== expected.version ||
      !isAbsolute(result.installedPath || '') || manifest(result.installedPath).version !== expected.version) {
    throw Error('Installed Entire plugin does not match the trusted marketplace.');
  }
  // Use the trusted source for provisioning, never execute a returned path.
  const setup = await configure(process.env, process.cwd(), ['--cloud-auto']);
  return {plugin:result.pluginId, version:result.version, installedPath:result.installedPath, setup};
}

provision(process.argv[2]).then(result => console.log(JSON.stringify(result))).catch(error => {
  console.error(error.code || error.status != null || error instanceof SyntaxError
    ? 'Cloud setup failed. Check Codex plugin support, permissions and release network access.'
    : error.message);
  process.exitCode = 1;
});
