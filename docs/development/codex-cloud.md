# Verifying Codex Cloud capture and delivery

See [Codex Cloud capture in status](cli-conventions.md#codex-cloud-capture-in-status) for the evidence reported by the CLI.

To probe a fresh hosted task, enable only a disposable checkout with consent,
review the hooks in the host, and submit a synthetic prompt. Compare
`entire session current --json` before and after a turn. Expect an identified
caller, the same session ID, and one additional completed turn. Repeat after
resume. Check the session record after exit from an independent process.
Record which of SessionStart, UserPromptSubmit, PostToolUse, Stop, SessionEnd,
SubagentStart and SubagentStop the host actually emitted. Mark events without
evidence unverified. A nested CLI run only verifies that CLI.

For delivery, use a private sandbox with a synthetic transcript. Commit a
sample file and check the Entire-Checkpoint trailer. Review the checkpoint
before an authorized push. Honor manual push settings. Check
`unpushed_checkpoints` before discarding the workspace. This local estimate
cannot prove remote delivery. From a fresh clone configured with the same
backend and remote, run `entire checkpoint explain --checkpoint <full-id>`
and verify the session ID and synthetic prompt. Record any proxy rejection
separately from hook delivery.
