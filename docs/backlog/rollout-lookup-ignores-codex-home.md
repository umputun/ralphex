---
worth: yes
where: pkg/executor/codex.go:CodexExecutor.findRolloutFile
added: 2026-12-09
---
# rollout lookup ignores CODEX_HOME

`findRolloutFile` always globs `~/.codex/sessions/*/*/*/rollout-*-<id>.jsonl`. codex itself resolves its
home from `CODEX_HOME` when that is set (`find_codex_home`, `codex-rs/utils/home-dir/src/lib.rs` at
rust-v0.175.0), so for a user with `CODEX_HOME` pointing elsewhere the lookup finds nothing after its 5s
poll and `tailRolloutFile` never starts: the run works, but no codex assistant text or reasoning titles
reach the progress output. Surfaced by the review of PR #498 (#497); the fix is to take the base from a
non-empty `CODEX_HOME` before falling back to `~/.codex`.
