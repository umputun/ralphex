---
worth: later
where: scripts/
added: 2026-12-13
---
# shellcheck reports 133 diagnostics across the wrapper scripts

`shellcheck` over the tracked `*.sh` files reports 133 diagnostics, almost all in the provider wrappers
and their tests: opencode 45, agy 30, gemini 24, copilot 22, pi 6, hg2git 2, internal 2, codex 1, plus one
refusal on `scripts/ralphex-dk.sh`, which is a Python script with a `.sh` name. Most are SC2097/SC2098 (an
assignment prefixed to a command that the same line's expansion cannot see), SC2016 (single-quoted `$` in
test strings) and SC2317 (unreachable code inside trap or dispatch functions), plus a few SC2034/SC2086.
CI does not run shellcheck, so nothing gates on them. Some SC2097/SC2098 hits may hide real test bugs
where a mock variable never reaches the code under test; worth a pass per script before adding shellcheck
to CI.
