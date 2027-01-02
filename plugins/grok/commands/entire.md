---
description: Entire CLI - status, help, login, logout, setup, enable, stream, connect, or any other Entire request
argument-hint: "[status | help | login | logout | setup | enable | stream | stream status | stream off | connect | <request>]"
disable-model-invocation: true
---

The user ran `/entire`. The text after the command says what they want. Follow the `entire-cli` skill's rules throughout, and do only what the matching line says.

First check that the CLI is there with `command -v entire` (`where.exe entire` on Windows). If it is missing, tell the user, and do **setup** if they agree. `help` and `status` only say that it is missing and that `/entire setup` installs it.

- **nothing, or `status`**: run `entire status` and `entire auth status --json`. Report recording and login separately, in a few lines, with the next step if either is off. Outside a git repository, report only the login.
- **`help`**: list the words on this page with a short description of each, then what `entire agent-help` lists.
- **`setup`**: follow "Installing and updating" in the skill, then report status. If the CLI is already there, say which version, and offer an update if there is a newer one. Typing this is not agreement to change an existing install.
- **`enable`**: follow "Recording Grok Build sessions" in the skill. If the words after it do not say which, ask: this repository, or all repositories? If nobody can answer, it means this repository. Typing this is the user's request to enable this repository, which you then run. All repositories is always theirs to run. In Grok Bot, do not ask which, and do not run it: ask the user to run `entire enable --agent grokbot` in the repository, in their own terminal. If it does not know that agent, the CLI is too old: offer to update it.
- **`login`**: follow "Logging in" in the skill. Typing this is the user's request to log in.
- **`logout`**: say that this logs out every saved login and ends its CLI sessions on their other machines too, ask whether to go ahead, and wait for the answer. Typing this is not that answer, and if nobody can answer, do not run it. Only after a yes, run `entire logout`, then check `entire auth status --json`.
- **`stream`, `stream status`, `stream off`**: follow "Streaming a session" in the skill.
- **`connect`**: follow "The hosted Entire server" in the skill to tell the user how to connect it. This does not need the CLI.
- **anything else**: treat it as a request about Entire and work it out with `entire agent-help`.
