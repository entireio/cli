// Writes a pi-durable SQLite session through the real @earendil-works/pi-durable
// storage, for the Go converter's tests. No model is called: entries are
// appended in commits, as generation, tool tasks, compaction and reset do.
//
// Regenerate session.sql (WriteSession loads it into a fresh database):
//
//	npm install --ignore-scripts @earendil-works/pi-durable@1.12.0 @earendil-works/pi-ai @earendil-works/chord
//	node gen-durable-fixture.mjs ./node_modules /tmp/fixture.sqlite
//	cp /tmp/fixture.sqlite /tmp/copy.sqlite && sqlite3 /tmp/copy.sqlite .dump > session.sql
//
// (The copy is opened read-write: the store is in WAL mode, and a read-only
// connection cannot open it once the harness has closed.) Update the
// expectations in ../pidurable_test.go if the entries change.
import { pathToFileURL } from "node:url";
import { join } from "node:path";
import { rmSync } from "node:fs";

const [modules, out] = process.argv.slice(2);
if (!modules || !out) {
	console.error("usage: gen-durable-fixture.mjs <node_modules dir> <output .sqlite>");
	process.exit(2);
}
const load = (p) => import(pathToFileURL(join(modules, p)).href);
const durable = await load("@earendil-works/pi-durable/dist/index.js");
const { openNodeSqliteStorage } = await load("@earendil-works/pi-durable/dist/storage/sqlite/node.js");
const { createModels } = await load("@earendil-works/pi-ai/dist/models.js");
const { BACKGROUND_CONTEXT: ctx } = await load("@earendil-works/chord/dist/context/index.js");
const { AssistantEntry, CompactionEntry, ResetEntry, SystemEntry, ToolResultEntry, UserEntry, Harness, createRegistry } = durable;

for (const suffix of ["", "-wal", "-shm"]) rmSync(out + suffix, { force: true });

// Fixed clock: 2026-12-26T07:00:00Z plus one second per message.
let clock = Date.UTC(2026, 11, 26, 7, 0, 0);
const now = () => (clock += 1000);
const usage = (input, output, cacheRead, cacheWrite) => ({
	input, output, cacheRead, cacheWrite, totalTokens: input + output + cacheRead + cacheWrite,
	cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
});
const user = (text) => ({ role: "user", content: [{ type: "text", text }], timestamp: now() });
const assistant = (content, stopReason, u) => ({
	role: "assistant", content, api: "anthropic-messages", provider: "anthropic", model: "claude-sonnet-5-5",
	usage: u, stopReason, timestamp: now(),
});
const toolResult = (toolCallId, toolName, text) => ({
	role: "toolResult", toolCallId, toolName, content: [{ type: "text", text }], isError: false, timestamp: now(),
});

const storage = await openNodeSqliteStorage(out);
const harness = await Harness.open(storage, { models: createModels(), registry: createRegistry() }, ctx);
const root = await harness.root(ctx, { agent: { model: { provider: "anthropic", modelId: "claude-sonnet-5-5" } } });
const append = (token, draft) => root.commit((tx) => tx.appendEntry(token, root.id, draft), ctx);

await append(SystemEntry, { model: [{ role: "system", content: "", timestamp: now() }] });
await append(UserEntry, { model: [user("Add a hello function to main.go")] });
await append(AssistantEntry, { model: [assistant([
	{ type: "thinking", thinking: "I should write main.go." },
	{ type: "text", text: "Writing main.go." },
	{ type: "toolCall", id: "call_write_1", name: "write", arguments: { path: "main.go", content: "package main\n\nfunc hello() string { return \"hello\" }\n" } },
], "toolUse", usage(120, 40, 1000, 200))] });
await append(ToolResultEntry, { model: [toolResult("call_write_1", "write", "Wrote main.go")], data: { diagnostics: [] } });
const done = await append(AssistantEntry, { model: [assistant([{ type: "text", text: "Added hello() to main.go." }], "stop", usage(30, 12, 1200, 0))] });
await append(CompactionEntry, {
	head: done.id,
	model: [user("The conversation history before this point was compacted into the following summary:\n\n<summary>\nThe user asked for hello() in main.go; it was written.\n</summary>")],
	data: { reason: "manual" },
});
await append(UserEntry, { model: [user("Now add a test for it")] });
await append(AssistantEntry, { model: [assistant([
	{ type: "toolCall", id: "call_edit_1", name: "edit", arguments: { path: "main_test.go", oldText: "", newText: "package main\n" } },
], "toolUse", usage(50, 20, 1300, 0))] });
await append(ToolResultEntry, { model: [toolResult("call_edit_1", "edit", "Edited main_test.go")], data: { diagnostics: [] } });
// A plain reset, then one carrying a handoff (head "self" in both).
await append(ResetEntry, { head: "self" });
await append(ResetEntry, { head: "self", model: [user("Continue from: hello() and its test exist.")] });
await append(UserEntry, { model: [user("Thanks, that's all")] });
await append(AssistantEntry, { model: [assistant([{ type: "text", text: "You're welcome." }], "stop", usage(10, 5, 1400, 0))] });

// Conversations that are not the session's main transcript: an ownerless
// side conversation and a fork of the root.
await harness.commit(async (tx) => {
	const side = await tx.createConversation({ ownership: { kind: "ownerless" } });
	await tx.appendEntry(UserEntry, side.id, { model: [user("SIDE CONVERSATION PROMPT")] });
	const fork = await tx.forkConversation(root.id, done.id, { ownership: { kind: "ownerless" } });
	await tx.appendEntry(UserEntry, fork.id, { model: [user("FORKED CONVERSATION PROMPT")] });
}, ctx);

await harness.close(ctx);
console.log(`wrote ${out}`);
