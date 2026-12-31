---
description: Log in to Entire with a device code (fallback for /entire login)
allowed-tools: Bash(entire auth status:*), Bash(entire login:*), Bash(ENTIRE_TOKEN_STORE=file entire login:*), Bash(printenv CLAUDE_CODE_REMOTE), Bash(printenv ENTIRE_TOKEN_STORE), Bash(printenv DBUS_SESSION_BUS_ADDRESS), Bash(uname -s), Read, AskUserQuestion
disable-model-invocation: true
---

The user explicitly asked to log in to Entire. Do this now, without asking for confirmation.

1. Run `entire auth status --json`. If its `logged_in` field is `true`, tell the user they are already logged in (and as whom, if the output says) and stop. It exits 0 when logged out, so read the field, not the exit code. If the command itself fails (not found, or exit 1), report the error and stop; if the error is a network or proxy failure such as `CONNECT tunnel failed, response 403`, add the network note from step 6.

2. Run `printenv CLAUDE_CODE_REMOTE`, then `printenv ENTIRE_TOKEN_STORE`, as two separate commands. Each prints only the value; empty output with exit 1 means the variable is unset, which is not an error. If `CLAUDE_CODE_REMOTE` is `true` (a Claude Code cloud session, which has no OS keyring) and `ENTIRE_TOKEN_STORE` is unset, the login command below must be prefixed with `ENTIRE_TOKEN_STORE=file `. If it is not a cloud session, `ENTIRE_TOKEN_STORE` is unset, `uname -s` prints `Linux` and `printenv DBUS_SESSION_BUS_ADDRESS` prints nothing, the system keyring most likely cannot work: ask the user with AskUserQuestion whether to keep the login in a file or use the system keyring, use the prefix if they choose a file (and tell them to put `{"token_store": "file"}` in Entire's `config.json` so later sessions find it), and stop if they answer neither. Otherwise run it without the prefix.

3. Start `entire login --device` (with the prefix from step 2 if it applies) using the Bash tool with `run_in_background: true`. It prints the code and URL, then blocks while it waits for approval until the code expires (the login server decides when, usually after about 10 minutes), so it must not run in the foreground.

4. After a second or two, read the background task's output file. Find the line `Device code: <CODE>` and the URL on the indented line after `Login URL:`. If they are not there yet, wait briefly and read again; if the command has already exited, report its output as the error.

5. Show the user the URL and the code, each on its own line, and tell them to open the URL, check that the code matches, and approve.

6. Wait for the background task to finish. On exit 0 (the output contains `✓ Login complete`), tell the user they are logged in. On any other exit, show the last lines of its output. If it mentions a network or proxy failure such as `CONNECT tunnel failed, response 403`, explain that in a cloud session the environment's network settings must allow Entire's domains (`entire.io`, `entire.com` and their subdomains).

Never print or echo a token, and do not run any other `entire` command.
