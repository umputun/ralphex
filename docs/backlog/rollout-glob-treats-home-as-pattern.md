---
worth: maybe
where: pkg/executor/codex.go:CodexExecutor.findRolloutFile
added: 2026-12-13
---
# rollout lookup treats the codex home path as a glob pattern

`findRolloutFile` joins the codex home into the pattern it hands to `filepath.Glob`, so pattern characters
in `$CODEX_HOME` (or `$HOME`) are read as pattern syntax; codex itself opens the path literally. With
`CODEX_HOME=/tmp/home[1]` the pattern matches `/tmp/home1` and misses the real directory, so codex
progress output is silently lost; a `*` can also match other directories. Fix: glob only the relative
part, `fs.Glob(os.DirFS(home), "sessions/*/*/*/rollout-*-<id>.jsonl")`, and join the match back onto the
home. Nobody has reported it. Surfaced reviewing PR #499.
