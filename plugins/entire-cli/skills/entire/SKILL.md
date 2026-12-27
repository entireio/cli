---
name: entire
description: Explicit Entire shortcut for status, help, setup, capture, login, logout, stream, stream off, stream status, and other Entire CLI requests in Codex.
---

# Entire

Read [the installed Entire CLI workflow](../entire-cli/SKILL.md) before acting.
Follow its approval, checkout and verification rules for every request.
Use the entire-cli plugin tools. Treat trailing words as a request, never
as shell code. With no arguments, show status.
If a hosted client exposes only this skill, check for an installed CLI
outside the checkout and follow its agent-help for ordinary reads. For
missing tools, explain that a trusted environment administrator can run
`node /opt/entire/scripts/setup-codex-cloud.mjs /absolute/path/to/codex`
from a trusted marketplace snapshot with a private HOME and CODEX_HOME.
Never run that command from the task checkout. Do not claim native tool
or hook access until this session exposes it.

| Request | Action |
| --- | --- |
| status | Call overview. Report capture, login and local upload separately. |
| help | Call command_map. Show these shortcuts and relevant installed commands. |
| setup or update CLI | Follow the managed setup section. |
| enable capture | Follow capture setup for this checkout only. |
| login or logout | Use the matching tool after explaining scope. |
| stream or stream resume | Check readiness and use stream_start with fresh approval. |
| stream off or stream stop | Call stream_stop immediately. Never stop session tracking. |
| stream status | Call stream_status. Lead with localState. If stopped and remoteOpen, say upload stopped and the remote session remains open. |
| Anything else | Use the installed CLI workflow and agent-help for the request. |
