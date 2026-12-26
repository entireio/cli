// Exercise the exact fake release tree used by the official shell installer.
// The injected transport only reads the fixture, never a public release.
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {join} from 'node:path';
import {setup} from '../plugins/entire-cli/skills/entire-cli/scripts/setup.mjs';

const [home, origin, installed] = process.argv.slice(2);
const get = async url => {
  const target = new URL(url);
  assert.equal(target.origin, 'https://install.entire.com');
  return readFileSync(join(origin, target.pathname));
};
const {bin} = await setup({HOME:home, PATH:''}, home, () => true,
  new AbortController().signal, undefined, get);
for (const file of ['entire', 'git-remote-entire']) {
  assert.deepEqual(readFileSync(join(bin, file)), readFileSync(join(installed, file)));
}
