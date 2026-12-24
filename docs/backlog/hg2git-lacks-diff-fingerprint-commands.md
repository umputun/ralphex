---
worth: later
where: scripts/hg2git/hg2git.sh
added: 2026-12-23
---
# review patience never stops an external review under Mercurial

`externalBackend.diffFingerprint` (`pkg/git/external.go`) runs `diff HEAD`, then
`ls-files -z --others --exclude-standard`, then `hash-object` for each untracked file. `hg2git.sh` supports
neither `ls-files` nor `hash-object`. The unsupported `ls-files` alone fails the whole fingerprint, so
`GitState` logs `warning: failed to get diff fingerprint`, and `stalemateState.Update` skips the round
without counting it.

The effect: with `vcs_command` set to `hg2git.sh`, `review_patience` / `--review-patience` never ends an
external review that makes no changes. It runs to `max_external_iterations` and spends the credits.

The fix is to translate both commands: untracked paths separated by NUL and a content hash per file. The
script also passes the git revision name in `diff HEAD` to hg unchanged, so check that call too. A failed
`hash-object` only leaves the content hash out of the fingerprint.

Surfaced reviewing PR #522, which does not touch the script. `ls-files` through the wrapper exits with 1
and `unsupported git command: ls-files`. The rest is from reading the code.
