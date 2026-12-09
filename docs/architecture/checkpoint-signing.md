# Checkpoint Commit Signing

Entire can sign checkpoint commits (metadata branch and per-checkpoint refs) using the same key configured for regular git commits. Signing is **best-effort**: if the signer is unavailable or fails, the commit is created unsigned and a warning is logged to `.entire/logs/`.

## Requirements

All of the following must be true for checkpoint commits to be signed:

1. **`commit.gpgsign = true`** in git config at **global** or **system** scope. 
2. **A supported signer is available**: SSH (via `ssh-agent`) or GPG.
3. **The Entire setting `sign_checkpoint_commits`** is either `true` or not set (defaults to `true`).

## Supported Signing Formats

| Format | Config value (`gpg.format`) | Notes |
|--------|----------------------------|-------|
| GPG | `openpgp` (default) | Uses the GPG keyring |
| SSH | `ssh` | Requires a running `ssh-agent` (`SSH_AUTH_SOCK`) |

The format is determined by the `gpg.format` git config key. When unset, GPG is used.

### SSH key types the Go library cannot parse

SSH signing normally runs in-process through `golang.org/x/crypto/ssh`, which has to parse `user.signingKey` to pick the matching agent key. It does not know every key type OpenSSH supports: a type newer than the `x/crypto` release Entire was built with, or the hybrid `ssh-mldsa44-ed25519` added in OpenSSH 10.6 in a build without ML-DSA (Go before 1.27, or FIPS 140-3 v1.0 mode). Official builds parse `ssh-mldsa44-ed25519` and sign it in-process. When `user.signingKey` names a public key (`key::…`, a bare `ssh-…` literal, or a `.pub` path) of a type it cannot parse, Entire signs through `ssh-keygen -Y sign -U` instead, as git does. This needs an `ssh-keygen` on `PATH` that knows the key type, and the key must be in the agent: `-U` stops `ssh-keygen` from loading the private key, so it never prompts for a passphrase inside a hook. A private key path of such a type is not signed.

## Disabling Signing

Users may opt-out from checkpoint commit signing. This does not affect signing of regular user commits.

Add to `.entire/settings.json` (shared with the team) or `.entire/settings.local.json` (personal, gitignored):

```json
{
  "sign_checkpoint_commits": false
}
```

## Best-Effort Behavior

`SignCommitBestEffort` never blocks a commit from being created. If any step in the signing pipeline fails — signer unavailable, encoding error, signing error — the failure is logged and the commit proceeds unsigned. This ensures that:

- Users with hardware tokens that require a touch are not blocked during automated checkpoint saves.
- Temporary `ssh-agent` unavailability does not cause data loss.
- CI environments without signing keys continue to work.
