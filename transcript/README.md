# transcript

Package `github.com/entireio/cli/transcript` converts native agent transcripts
into the Entire Transcript Format and reads that format into typed Go values.

The library is versioned with CLI releases. Its API and the format may change;
consumers should pin a version.

## Bounded Pi accounting

`ReadPiAccounting` is an opt-in, final-only native Pi reader, independent of the
stored transcript format and display APIs:

```go
accounting, err := transcript.ReadPiAccounting(reader, transcript.PiAccountingOptions{
    MaxLineBytes: 1024 * 1024,
    MaxEntries: 100_000,
    MaxChargedBytes: 64 * 1024 * 1024,
    ToolInputKeys: []string{"path", "command"}, // caller policy, in priority order
    MaxToolInputBytes: 16_384,
})
```

It returns visible user/assistant messages on the final active branch, in first
message-entry order, with native IDs/timestamps, per-call `Usage`, and ordered
tool IDs/normalized names. A nil `Usage` means unreported; reported zero remains
nonnil on a visible message. There are no prose, image, result-output, status or
timing fields. Native full-entry/block validation precedes projection; malformed
blocks do not hide valid siblings (unlike the older v0.12.2 Pi converter).

All three limits must be positive; there is no unlimited mode. Lines of
`MaxLineBytes` **or more** fail (excluding newline, including CR); the maximum
allowed option is 10 MiB. Blank-only input succeeds. Otherwise the first
nonblank line must be a positive-version Pi session header; invalid headers
fail. `Lines` counts physical lines, including blanks and final unterminated
lines. `Entries` counts every valid topology event with an ID, including
non-message entries and repeated IDs. Invalid full messages can still move
the branch tip; valid invisible replacements remove earlier visible messages.

`ChargedBytes` is cumulative logical charging, **not measured heap usage**:
currently 256 bytes per topology event plus its ID/parent bytes; visible
message role/timestamp/model bytes; and 128 bytes per tool plus its ID/name/input
bytes. Replacements receive no refund. These private charges bound cardinality
as well as retained scalars; JSON decoding can temporarily use a multiple of one
bounded line. No raw argument object or discarded body is retained.

Input selection skips absent/non-string/empty values, taking the first nonempty
JSON string by caller key priority, without trimming. Duplicate JSON keys use
the last decoded value. The selected string is copied and capped in decoded
UTF-8 bytes at a rune boundary; `InputTruncated` reports whether it exceeded the
cap. Empty keys select no input; nonempty keys require a positive input cap.
Absent message/tool slices are nil. The reader never closes the caller's stream.
All errors return a nil result, never partial success. Resource failures support
`errors.As` to `*transcript.PiAccountingLimitError` (`line_bytes`, `entries`, or
`charged_bytes`, with line/limit/observed); line observations are lower bounds
because scanning stops at the cap. I/O errors remain available via `errors.Is`.

## Entire Transcript Format v1

The format has been called the "compact transcript" (CLI code, metadata key
`compact_transcript`) and the "unified transcript" (entire-api). All three names
refer to the same thing. Stored names are unchanged: the file is
`transcript.jsonl`, the metadata key is `compact_transcript`, and the line field
is `cli_version`.

One JSON object per line, each line terminated by `\n`.

| Field | Type | Required | Notes |
| --- | --- | --- | --- |
| `v` | int | yes | Always `1`. |
| `type` | string | yes | `user` or `assistant`, or `anchor` for a turn anchor line (see Turn anchors). Readers skip types they do not know. |
| `agent` | string | no | The CLI agent registry name (`claude-code`, `codex`, `copilot-cli`, `cursor`, `factoryai-droid`, `opencode`, `pi`, `antigravity`); otherwise the agent type string, e.g. for external agents. An open set. |
| `cli_version` | string | no | Version of the producer that wrote the line. The name is historical. |
| `ts` | string | no | Source timestamp where available, normally RFC 3339. May be omitted or empty when the native transcript has no timestamp. The generic JSONL converter copies source timestamps verbatim, so a non-string value can occur; readers ignore it. |
| `id` | string | no | Assistant message ID. Streaming fragments with the same ID are merged into one line. The Codex item path writes the item ID on user lines too. |
| `model` | string | no | Assistant lines only. The model the source reports for this call, verbatim; omitted when it reports none. Never inferred from a session-wide default, and never a placeholder: a value the agent writes in place of a model (Claude Code's `<synthetic>` on API-error entries) is omitted. |
| `input_tokens` | int | no | Assistant lines only. Input not counted in the line's `cache_read_tokens` or `cache_write_tokens`; see below. |
| `output_tokens` | int | no | Assistant lines only; includes reasoning tokens when the source reports them as part of output. |
| `cache_read_tokens`, `cache_write_tokens` | int | no | Assistant lines only; per-call cached input read and total cached input written. Cache counts are separate from fresh `input_tokens`. |
| `cache_write_5m_tokens`, `cache_write_1h_tokens` | int | no | Assistant lines only; an optional breakdown of `cache_write_tokens`, emitted only when the source reports the split (even when a reported value is zero). Absence means unknown, not zero or all 5m. Do not add the split to the total when summing usage. |
| `reasoning_tokens` | int | no | Assistant lines only; subset of `output_tokens` when reported by the source, not additional output. |
| `content` | array of blocks, string, or `null` | yes | Normally an array. A string can appear when an assistant message's source content was a string. `null` can appear because the writer does not omit empty content. |

Usage and model fields are per call, never copied from a session aggregate. A zero omitted by JSON encoding does not assert that the source reported zero.

On every line, `input_tokens` excludes the tokens in that line's `cache_read_tokens` and `cache_write_tokens`, so adding them never double counts. The sum is the call's total input only on lines from a converter that writes the cache fields. Lines written before that carry no cache fields, and their `input_tokens` is one of two things:

- Fresh input only (Claude Code, and Pi except as below): the cached input is missing from the line, so the sum understates the call's input.
- Fresh plus cached input (Codex, and Pi on Google models before pi-ai subtracted cached tokens in March 2026): the total is right, but its cache share is unknown, so pricing it at the fresh-input rate overstates the cost.

Other agents' lines copy the native input count as the agent defines it. Only `agent` and the `cli_version` that wrote a line tell these cases apart; no field marks a line as old or new, and `model` in particular says nothing about how `input_tokens` was counted.

Converters fill only what the native transcript reports per call. Claude Code, Codex and Pi record per-call usage and model, and their converters write them (below). Copilot CLI has only a shutdown aggregate, Cursor is hook-only, and external plugins and Antigravity report usage out of band, so their lines do not get these fields. Native timestamps are preserved where present; a missing one stays empty rather than fabricated.

### Per-call usage

An assistant line can carry usage with empty content (`"content":[]` or `"content":null`, for example an aborted or thinking-only call): readers that render transcripts should skip it, and readers that count usage must keep it.

Claude Code (`Options.Agent` `claude-code`, and `NewClaudeAdapter`; Cursor and Droid keep legacy counts): streaming fragments of one message ID become one line carrying the whole usage row with the strictly highest `output_tokens` (earlier wins ties) and the model of the first fragment that reports one, skipping Claude Code's `<synthetic>` placeholder; `ts` is the last fragment's. The 5m/1h cache-write split is emitted only when both durations are reported. A message with no usage object on any fragment has no model or usage fields. User entries holding only tool results between fragments of one ID do not split the call: the later fragments become separate lines without usage, and the best row stays on the call's first line (the first with visible content, since a thinking-only message has no line), so a call's usage is counted once. Read per-call usage from the full converted transcript: in a checkpoint slice (`ConvertWithBoundary`), a usage row that arrives after a tool result goes to the call's first line, which can sit before the slice boundary.

Codex, `response_item` path (rollouts from Codex versions that do not record items): one assistant line per model call, made of the reasoning, message and tool-call items up to the `token_count` that closes it (real order: call, output, `token_count`; outputs attach to their call by `call_id`). Usage is the difference between consecutive cumulative `info.total_token_usage` snapshots, and `ts` is the closing snapshot's when present, otherwise the last item's. Fresh input is `input - cached` clamped at zero; Codex lines carry no cache-write fields. Repeated snapshots and snapshots missing the input, cached-input or output counter are ignored, `reasoning_tokens` needs both adjacent snapshots to report it, and a decrease in any counter stops usage on later lines. A call with usage but no text or tool calls (for example reasoning-only) emits `"content":null` (as the item path's usage-only lines do), so consumers may see assistant lines without content; a call with neither usage nor content is omitted. Without usable `total_token_usage` snapshots (flat per-event totals are not read), no `token_count` closes a call, so consecutive assistant items merge into one line until the next user line or tool output; with usable snapshots, a tool output does not end its call. After a counter decrease, total snapshots still close calls but carry no usage, starting with the call the decrease closes. With `StartLine`, the last line before the boundary is part of the slice when its tool output or closing snapshot arrives after it (a one-line head overlap, which can repeat that call's usage); a later output for any earlier call lands only on that call's earlier line.

Codex, item path (current rollouts; see Blocks): one line per item, not per call. A call is the items up to the `token_count` that closes it, and its usage is computed exactly as on the `response_item` path: the same snapshot differences, fresh input, cached reads and reasoning, the model from `turn_context`, repeated snapshots ignored, and a counter decrease stopping usage. The usage goes on the call's last assistant line, so the call's earlier lines carry none. A call with usage but no assistant line (reasoning only) gets a usage-only line with `"content":null` and no `id`, whose `ts` is the closing snapshot's; other lines keep their item's `ts`. A user message ends the open call. With `StartLine`, the skipped lines seed the usage baseline, and the last line before the boundary is part of the slice when its call's closing snapshot arrives after it (a one-line head overlap).

Pi, one native message per call (no fragments to merge): `model` is `message.model`, and Pi's `input` is used as `input_tokens` unchanged, since the backends that report cached tokens already exclude them from it (a backend that folds cache reads into `input` cannot be told apart per call). `cache_write_1h_tokens` is Pi's `cacheWrite1h` and `cache_write_5m_tokens` the rest of `cacheWrite` (clamped at 0 if 1h exceeds it), only when Pi reports `cacheWrite1h`. `reasoning_tokens` is Pi's `reasoning` when reported. An assistant message with no visible content but non-zero usage (thinking-only, aborted) gets a line with `"content":null` (`"content":[]` before Pi went through the fold), so per-line usage sums to the session totals; one with zero usage gets none. Abandoned branches are excluded. Read per-call usage from the full converted transcript. Pi user `image` items pass through verbatim in Pi's native shape (`data`, `mimeType`) and in source order, so an image-only user message still has a line; `data` is the inline base64, or an `entire-asset:assets/…` placeholder when image externalization (`redaction.externalize_images`) moved the image to the checkpoint's assets.

OpenCode: one assistant message per call. `model` is the source's `modelID`
(OpenCode 2's `model.id` after normalization); cache reads and writes come from
`tokens.cache`, and `reasoning_tokens` from `tokens.reasoning`. Output follows
the agent's existing `Tokens.OutputWithReasoning` rule: when a positive
`total` equals input + output + cache read + cache write, reasoning is already
included; otherwise it is added to output. A missing total uses that same
fallback. Older messages whose output includes reasoning can therefore be
counted twice after migration into OpenCode 2, which drops total. The converter
retains the existing fallback rather than guessing version history. A message
without visible content still gets a `"content":null` line when any input,
output or cache count is non-zero. Snapshot updates replace the whole usage
record, including zeros; re-exporting unchanged usage does not count it again.

### Blocks

- User text: `{"id"?: string, "text": string}`. There is no `type` field (a v1 quirk).
- Assistant text: `{"type": "text", "text": string}`.
- Tool use: `{"type": "tool_use", "id"?: string, "name": string, "input": any, "result"?: {"output": string, "status": "success"|"error", "exitCode"?: int, "declined"?: bool, "cwd"?: string, "file"?: {"filePath": string, "numLines"?: int}, "matchCount"?: int, "agent"?: {"id": string}}}`.
  Tool results are inlined into the `tool_use` block that requested them,
  matched by tool call ID where the agent records one, including the results
  of parallel calls that the agent writes separately.
  `agent.id` is the agent's own ID for the subagent session or thread the call
  launched (never the tool call ID, which is the block's `id`), when the parent
  transcript records one: Claude Code's `toolUseResult.agentId` (Agent, and
  forked Skill calls), Codex's `SubAgentActivity` thread for a `spawn_agent`
  call, OpenCode's `task` session (`state.metadata.sessionId`), and Copilot's
  `subagent.started` agent for a task call.
  `exitCode` is the exit code of the command the call ran, when the agent
  records one: `0` is a recorded success, and absence means unknown, never
  success. `declined` is `true` for a call the user declined, which never
  ran; its `status` is `error`, as it was before the field existed, so a
  reader that only checks `status` counts it as failed. `cwd` is the
  working directory of the call as the agent records it. The Codex item
  path writes all three: a command's exit code and own `cwd`, and
  for a file change (whose paths are absolute) the `cwd` of its turn, from
  the rollout's latest `turn_context`. The Codex `response_item` path also
  writes `exitCode` when a `function_call_output` is the JSON envelope older
  shell tools write, `{"output":…,"metadata":{"exit_code":N}}`: the
  envelope's `output` becomes the result's output, and a non-zero code sets
  `status` to `error`. Only an object with exactly those two keys,
  matched case-sensitively, is read this way, and never the output of an MCP
  or other namespaced tool (a name containing `__`, or a `namespace` field),
  whose schema is its own. Other agents' lines have none of these fields.
- Image: passed through from the source verbatim. The image source is either
  inline base64 or an `entire-asset:assets/…` placeholder left by image
  externalization.
- Session intent: `{"type": "session_intent", "text": string}`, on assistant
  lines only, right after the `tool_use` block that published it. An agent
  publishes its session's goal by running a shell command that is a single
  `echo "Entire-Session-Intent: <goal>"` and nothing else; every converter and
  the fold recognize that call, whatever the agent names its shell tool, from
  the tool input's `command` or `cmd` (a string, or an argument vector such as
  `["bash", "-lc", "<script>"]`). The `tool_use` block itself is kept as it
  is. `text` has control characters and runs of whitespace collapsed to single
  spaces and is cut to 200 characters. An echo chained with other commands,
  redirected, or with an argument the shell would expand (`$`, a backtick, an
  unquoted `*`, `?`, `[`, `{`, `}`, `~`, `#`, `^` or `=`) is
  not an intent. Neither is an echo with a flag (`-n`, `-e`, `-E`) or with a
  backslash left in its text, because shells disagree on what those print. A
  word must be one piece, all unquoted or one quoted string: a word joined
  from several pieces (`ACME-""1234`) is not an intent, so each word of `text` appears whole in the command. An
  argument vector is either `echo` with its arguments or a shell (`sh`,
  `bash`, `zsh`, `dash` or `ksh`, bare or as a path) with `-c` or `-lc` and a
  script. `text` still has its whitespace collapsed, so it can hold text
  that redaction of the command did not match: redact a line that has a
  `session_intent` block again before storing it. The latest block in a transcript is the session's current
  intent; `SessionIntents` lists them in order.
- Anchor: `{"type": "anchor", "session": string, "turn": string}`, the one
  block of an anchor line (see Turn anchors).
- Any other block type is passed through verbatim. Thinking blocks are dropped
  by the converters.

Codex: rollouts from Codex versions that record items (the first turn has a
user message `item_completed` event) convert item by item: each
`item_completed` item becomes its own line or lines.
Commands are `Bash` tool uses whose input is the script inside `<shell> -lc`
or `<shell> -c` (other commands are shown whole), with the command's output,
exit code and working directory; file changes are `FileChange` with each
file's diff, and their turn's working directory on the result; a command or
file change the user declined has an `error` result marked `declined`; MCP calls are named
`server.tool`; web searches are `WebSearch` and image views
`ImageView`; a sub-agent spawn is `spawn_agent`, an interrupt
`interrupt_agent` and any other interaction (a message or a follow-up task,
which the item doesn't tell apart) `interact_agent`, each with the
sub-agent's `agent.id`. Code-mode
wrapper calls no longer appear. Lines carry their item's time (RFC 3339 UTC
with milliseconds), and usage is per model call (see Per-call usage).
Items it can't read (such as one without an ID) or doesn't map (reasoning,
plans such as `update_plan`, compaction and other items) are skipped and
add no line. Older rollouts keep the `response_item` path, and so do
rollouts whose first turn has its prompt only as a `response_item` (a
guardian sub-session, whose agent message is an item) and thread_spawn
sub-agent rollouts (no items in the first turn, the task prompt as a
`response_item`).
A rollout takes the item path when its first turn (to its `task_complete`
or `turn_aborted`, or the next `task_started`) has a user message item.

For local analysis, `ReadCodexRollout` returns tool calls, deliveries and usage
deltas in file order. The events can contain sensitive input and output.
Item events use the item's start or completion time when available. Response
events use the source line's timestamp. In a `Bash` event, `input.command` is
a string for a shell script and an array for literal arguments. Preserve those
argument boundaries when classifying commands. External response tools retain
their namespace as `namespace.name`, so a tool named `exec_command` on an MCP
server keeps its own output format.

Function and custom tool outputs can contain a list of blocks. The reader
concatenates `input_text` chunks verbatim, keeps blank lines between legacy
`text` paragraphs and ignores non-text blocks. For native commands and
code-mode cells, the timeline separates process and script headers from
the delivered bytes, including when a poll echoes a multiline command.

`NewCodexRolloutAdapter` streams an item-path rollout with the same
mapping, and `CodexItemRolloutDecider`, fed the rollout as it grows, tells a
live reader when it can: a rollout still undecided once final takes the
`response_item` path, which `NewCodexResponseRolloutAdapter` streams (see
Records and fold).
`CodexNotificationRecords` maps a Codex app-server `item/started` or
`item/completed` notification to records with the same mapping, so a live
stream of a Codex session shows a completed item exactly as it is stored.
Its `CodexLive` argument carries what the stream knows beyond the item: the
agent text and command output so far, whether the turn ended while the item
was running (shown failed), a fallback time, and the turn's working
directory (`TurnCWD`, shown on a file change's result as the stored line
shows its `turn_context` cwd). Usage is not part of it:
a stream attaches each call's usage itself, as an `OpUsage` record.

### Turn anchors

An anchor line marks where a turn starts in the agent's own session log and names it:

```json
{"v":1,"agent":"claude-code","cli_version":"0.13.6","type":"anchor","ts":"2026-11-29T10:00:00Z","id":"<native id>","content":[{"type":"anchor","session":"claude-code:<agent session id>","turn":"a1b2c3d4e5f6"}]}
```

`session` is `<agent name>:<agent session ID>` (the CLI keys session state by the agent session ID alone), and `turn` is the turn ID the CLI generated for the turn, the value checkpoint metadata records as `turn_id`. Both are made only of ASCII letters, digits, `.`, `_` and `-` (with the one `:` in `session`), and each value (agent name, agent session ID, turn ID) is 1 to 128 characters long (`MaxTurnAnchorTokenLen`); anything longer is neither written nor read. An anchor line has no model or token fields. `id` is the ID the agent gave the entry that held the anchor, when it has one; `ts` is that entry's timestamp.

At the start of every turn the CLI injects the anchor text into the agent's context as the first line of the text it injects (`FormatTurnAnchor` writes it, `ParseTurnAnchor` reads it):

```
<entire-anchor v="1" session="claude-code:<agent session id>" turn="a1b2c3d4e5f6"/>
```

The agent stores that context in its session log right after the turn's user message, and converting the log turns it into an anchor line at the same place, so an anchor line normally follows the user line of the turn it names. That is not guaranteed: an anchor can follow an assistant fragment, and a slice that starts at `StartLine` can begin with one. Readers tie an anchor to its turn by `turn`, never by position. Only context that starts with the anchor counts: an anchor anywhere else (a prompt, a file, another hook's output, a later line) is not one. The converters read it from:

- Claude Code: an `attachment` entry of type `hook_additional_context`, from any of its content strings. `id` is the entry's `uuid`. Claude Code only; Cursor and Droid lines are never read for anchors.
- Codex: a `response_item` message with role `developer`, from any of its `input_text` parts, on both the item path and the `response_item` path. `id` is the message's `id`. App-server notifications (`CodexNotificationRecords`) carry none: the context is not an item.
- Pi: a `custom_message` entry of custom type `entire-context`. `id` is the entry's `id`. It is kept or dropped with the active branch, like a message, but it never decides the branch: on the live path it is sent once a message below it joins the branch, normally the turn's first assistant message.

`Line.Anchor` returns an anchor line's `TurnAnchor`. Readers that do not know anchor lines skip them as an unknown `type`.

### Evolution rules

1. Readers ignore unknown fields, keep unknown block types (available through
   `Block.Raw`), and return lines with an unknown `type` as they are, so
   consumers can skip them.
2. New fields, block types and line types are additive and optional. `v` stays `1`. Old v1 lines without the new usage and model fields remain valid.
3. `v` is bumped only for a breaking change.

## Reading

`Decode` returns every line it could read. If it skipped any, it also returns a
`*SkippedLinesError` listing each skipped line's 1-based physical line number
and the reason. Blank lines are ignored (but still counted in line numbers).

A line is skipped when it:

- is not a JSON object (including malformed JSON),
- has no `v`, or a `v` other than `1`,
- has no `type`, or
- has a known field of the wrong JSON type, for example `"agent": 42`
  or `"input_tokens": "x"` (reason `invalid field: <name>`). A `ts` that is
  not a string is ignored rather than skipped.

For optional scalar fields, JSON `null` is treated like absence, not a wrong
type: strings (including `model`) become empty, token totals (including the
historical `input_tokens` and `output_tokens`) become zero, and cache-write
splits remain unknown (`nil`). These values do not cause a line to be skipped.

`Decode` normalizes three v1 quirks:

- A block that has `text` but no `type` gets `Type` `"text"`, on any line type.
- A `content` value that is a JSON string becomes a single text block.
- A `content` value that is `null`, absent, or any other non-array, non-string
  JSON value becomes no blocks. The line is still returned.

Every block carries `Raw`, the block exactly as stored (for string content,
the synthesized text block). A block that is not a JSON object, or whose known
fields have the wrong JSON type, is returned with only `Raw` set; it never
causes its line to be skipped.

```go
lines, err := transcript.Decode(b)
// strict:   if err != nil { return err }
// tolerant: log err and use lines

var skipped *transcript.SkippedLinesError
if errors.As(err, &skipped) {
	for _, s := range skipped.Skipped {
		log.Printf("line %d: %s", s.Line, s.Reason)
	}
}
```

`Parse` accepts any supported format. Input whose first non-blank line is a JSON
object with an integer `v` and a non-empty string `type` is decoded as is and
the options are ignored. Anything else is converted first.

```go
lines, err := transcript.Parse(native, transcript.Options{Agent: "claude-code", CLIVersion: "0.5.1"})
```

Converting detects the native format from the content. `Options.Format`
names it instead, as one of the `Format` constants (`KnownFormat` checks a
value); an unknown value is an error. A named format converts exactly as
detection does for that format, with two differences:

- `FormatClaudeCode` selects Claude Code's per-call usage whatever `Agent` is.
- `FormatPi` converts a Pi session whose header is not its first line (Oh My
  Pi writes a title slot first), which detection does not recognize.

The format is not checked against the content: content in another format
mostly converts to nothing, without an error.

An external agent whose transcript is a built-in agent's format, such as a
Codex fork, can import this package and call it from its own
`compact-transcript` with the format named, pinning the CLI version it was
tested against:

```go
lines, err := transcript.Parse(native, transcript.Options{Agent: "sarvam", CLIVersion: "0.5.1", Format: transcript.FormatCodex})
```

To get one checkpoint's portion of a session, convert with the boundary and
slice the decoded lines:

```go
full, boundary, err := transcript.ConvertWithBoundary(native, transcript.Options{
	Agent: "claude-code", CLIVersion: "0.5.1", StartLine: checkpointStart,
})
if err != nil {
	return err
}
lines, err := transcript.Decode(full)
// ...
checkpointLines := lines[boundary:]
```

There is no general-purpose writer for the format; the converters and the fold
produce it.

## Records and fold

A `Record` is one append-only change to a transcript. Records are never revised
once emitted, so they can be streamed and stored as plain appends. `Fold`
applies records in order and returns the transcript lines.

In this repository the fold is used by `Convert`: for Claude Code, Cursor and
Droid, it runs a `JSONLAdapter` that turns the native transcript into records
and then folds them, for Pi a `PiAdapter`, for OpenCode the records
`OpenCodeAdapter` sends for each message, and for Codex the records of its
item path or a `CodexResponseRolloutAdapter`. The other converters still write
lines directly. The fold
is meant to be shared with a backend that folds the same records to show a live
session, so that a live view and a checkpoint's `transcript.jsonl` match byte
for byte.

A live producer uses the same adapter (`NewClaudeAdapter`, `NewCursorAdapter`,
`NewDroidAdapter`, `NewPiAdapter`, `NewCodexRolloutAdapter`,
`NewCodexResponseRolloutAdapter`; OpenCode's differs, see below). `Feed` accepts the transcript in chunks split anywhere and
returns the records for the lines it completed; `Flush` consumes a trailing
partial line and is called only once the transcript is final. Fold keys are
stable only when the adapter is fed from the transcript's first line, so a
producer that restarts replays from line 1. `Lines` reports how many source
lines have been consumed. Records carry the transcript's bytes as fed: redact
before feeding.

The Pi adapter keys each message by its Pi entry ID and sends it whole as a
`message` record, with its tool results spliced in; it sends the message again
when a result it shows changes, and `drop`s it when it leaves the active
branch (a `message` record restores it in place if the branch comes back). A
line that only grows the active branch is read without walking the tree, so a
session that only grows reads in linear time. Like the JSONL adapters, it has
no line size limit: a long line is held until its newline arrives and read
whole. `Convert` still fails on a Pi line of 10 MiB or more (newline
excluded), as it always has, so the fold matches `Convert` wherever `Convert`
succeeds.

The Codex `response_item` adapter keys each message by the line that
started it: `codex-user:line-N`, `codex-anchor:line-N` and
`codex-call:line-N` for a model call. A call is sent as an empty `message`
when it opens, which the fold hides, so it keeps its place before an anchor
that follows it, and grows by `append`, `result` and `usage`-carrying
records. Its text leads its content as one block, which no record can
extend, so text that grows the call sends it whole again, at most once per
`Feed` or `Flush`: when it closes or at the chunk's end, carrying the call's
other changes in that chunk. Fed whole, as `Convert` feeds it, a call is
sent with its text once; a live stream sends a call whose text grows over
many chunks once per chunk. Until the rollout's first
usable `total_token_usage` snapshot, a tool output ends its call; that
snapshot regroups the calls read before it once: the calls that merged into
an earlier one are `drop`ped and the others are sent again. A
`SubAgentActivity` read after its `spawn_agent` call's output sends a
`result` with the subagent's thread; only a `spawn_agent` call's result
takes a thread, as on the item path. The adapter keeps the lines before the
first snapshot, to replay them, and after it only the open call's content
and what a later output or `SubAgentActivity` needs; a rollout with no usable
snapshot keeps its lines throughout.

### OpenCode

OpenCode keeps a session in its database and rewrites a message's rows in
place as the message grows, so there is no append-only transcript to feed.
A live producer exports the session again once it changes (`opencode export
<id>` on 1.x, `opencode session export --standalone <id>` on 2.x) and feeds
`OpenCodeAdapter` (`NewOpenCodeAdapter`) snapshot lines: one message per
line, `{"info":{...},"parts":[...]}` in the OpenCode 1 shape, as
`OpenCodeSnapshotLines` splits an export of either version
(a 2.x export is converted by the internal `opencodev2` package). `FeedExport` does both:
it feeds every message of an export in order, then drops the messages sent
before that the export no longer has (a revert or a compaction), in the
order they were first sent. A producer feeding lines itself calls
`Drop(messageID)` for those.

A pending revert (OpenCode's undo sets the session's `info.revert`; the
next prompt deletes the reverted messages, redo clears it) hides what
OpenCode hides: `OpenCodeSnapshotLines` leaves out the reverted message and
every later one, or, for a revert of one of its parts, that message's parts
from it on. So an undo drops them from the stream at once and a redo
restores them. `Convert` still writes them, as the database holds them
until the next prompt.

Each message is keyed by its `info.id` (also the assistant line's `id`) and
sent whole as a `message` record. It is sent again only when its record
changed: a repeated snapshot, or a change that does not show (a
`step-finish` part, a completion time), sends nothing, and a changed one
replaces the message under the same key. A dropped message's next snapshot
restores it where it was first created. Its tokens are a usage snapshot
(`input_tokens` and `output_tokens`, as `Convert` writes them), replaced
whole with the message. An assistant message with no text or tool parts is
sent with content `[]`, which the fold hides but which keeps its place; once
it has tokens it is sent with no content, a `"content":null` line carrying
its usage. A tool still `pending` or `running` has no `result` yet.

Folding every record from a sequence of snapshots equals `Convert` of the
export made of each message's latest snapshot, dropped messages left out,
when messages are first fed in session order (a message keeps the position at
which it was first fed) and message IDs are present and unique, as OpenCode
writes them. Lines that are not such a message, or whose role is neither
`user` nor `assistant`, are consumed and ignored; `Lines` counts them.

### Record wire format v1

One JSON object per record. An omitted field and a zero-length one mean the same: in Go, a nil or empty `json.RawMessage` is absent. This is about the field, not its JSON value: `content` of `[]` or `null` is present, and the visibility rules below treat it differently from absent content.

| Field | Type | Ops | Notes |
| --- | --- | --- | --- |
| `op` | string | all | `message`, `append`, `result`, `usage`, `drop` or `anchor`. |
| `id` | string | all | The fold key: unique and stable within a session. Required. |
| `sourceId` | string | `message`, `anchor` | The agent's own message ID, printed as the line's `id`. Differs from `id` when the agent reuses an ID for a later, separate message. |
| `role` | string | `message` | `user` or `assistant`; becomes the line's `type`. Required on `message`. |
| `ts` | any JSON | `message`, `append`, `anchor` | Copied to the line's `ts` verbatim. An `append` without `ts` clears the timestamp. |
| `content` | any JSON | `message`, `append` | Normally an array of blocks. `message` replaces the content; `append` adds the blocks of an array and ignores anything else. Appending to content that is not an array discards that content, since it has no blocks. |
| `toolUseId` | string | `result` | The `tool_use` block to target, searching from the end. Empty targets the last `tool_use` block. |
| `result` | object | `result` | The tool result object described under Blocks. Required on `result`. |
| `usage` | object | `message`, `append`, `usage` | Optional per-call snapshot (`model`, `inputTokens`, `outputTokens`, `cacheReadTokens`, `cacheWriteTokens`, `cacheWrite5mTokens`, `cacheWrite1hTokens`, `reasoningTokens`). When present it replaces the message's whole snapshot, and the line's usage fields come from it instead of `inputTokens`/`outputTokens`. |
| `inputTokens`, `outputTokens` | int | `message`, `append`, `usage` | A non-zero value replaces the previous one; agents report cumulative usage. |
| `anchor` | object | `anchor` | The turn anchor, `{"session": string, "turn": string}` (see Turn anchors). Required, with both values in the anchor's character set and length limit. |

What each op does to the message `id` names:

- `message` creates it, or restates it: role, source ID, timestamp and content are replaced, token counts and any usage snapshot are updated, and a dropped message is restored. A message keeps the position where it was first created.
- `append` concatenates content blocks and replaces the timestamp. Appending to non-array content (a string, `null`, or none) replaces it with the appended blocks, possibly none: the result is always an array.
- `result` sets the result of one `tool_use` block. Nothing changes when the content is not an array, when one of its blocks is not an object, or when no block matches.
- `usage` updates token counts and, when it carries `usage`, the per-call snapshot.
- `drop` hides the message.
- `anchor` creates a turn anchor, or restates one: source ID, timestamp and anchor are replaced, and a dropped anchor is restored. It folds to an anchor line. `drop` hides an anchor and `message` turns it into a message; `append`, `result` and `usage` leave it as it is. An `anchor` on the ID of a user or assistant message, from this batch or an earlier one, is rejected: agents store the anchor in an entry of its own.

Every op except `message` and `anchor` must target a message created earlier, in this batch or a previous one.

Compatibility: new optional fields may be added, and readers ignore fields they do not know. `Apply` rejects a batch containing an op it does not know, so a new op reaches a consumer only once that consumer folds with a `Folder` that knows it, or keeps unknown records out of its fold. `anchor` is such an op, added after the others. The minimum consumer that accepts it is entire-api with change 1054 (trail 4614): its live ingest stores records with an op or role it does not know verbatim and leaves them out of its fold. Producers send `anchor` records only to consumers at or past that point.

### Incremental folding

A `Folder` folds incrementally. `Apply` validates a whole batch before changing anything and returns the IDs of the messages it touched. `Line(id)` returns one message's current line, or not visible when the message is dropped or is an assistant message whose content is `[]` or `null`. An assistant message with no content at all is visible and prints `"content":null`, as `Convert` always has. A live view re-renders the touched messages and removes those that are no longer visible:

```go
f := transcript.NewFolder(transcript.Options{Agent: "claude-code", CLIVersion: "0.5.1"})
touched, err := f.Apply(records)
if err != nil {
	return err
}
for _, id := range touched {
	if line, ok := f.Line(id); ok {
		render(id, line)
	} else {
		remove(id)
	}
}
```

Decode each streamed record into a zero `Record`. `encoding/json` leaves fields the input omits unchanged, so a reused variable would carry an earlier `ts` into an `append` that has none.

### Resource use

A `Folder` keeps every message in memory and has no limits of its own. Applying a record costs time in the record's size, with one exception: the first `append` or `result` after a `message` record splits that record's content into blocks, once. Until an `append` or a matching `result` takes the split blocks over as the content, they are kept beside the original bytes, so such a message briefly costs twice its size. Producing a line costs time in that message's size, and `Lines` in the size of all messages. A caller folding records from an untrusted source must bound the number and size of records and messages itself.

Codex desktop `response_item` records also preserve assistant `agent_message`
text from `author.role` and text blocks from custom-tool output arrays. Event
mirrors and encrypted reasoning stay excluded; tool results remain paired by call ID.
