---
worth: later
where: pkg/git/external.go:commitFiles
added: 2026-12-24
---
# a plan name with brackets commits a neighbour's uncommitted edits

git reads the paths after `--` as patterns, so `completed/release[1].md` also matches `completed/release1.md`.
When the plan archive falls back to `os.Rename` (untracked plan) and that neighbour has uncommitted edits, both
files go into `move completed plan: release[1].md`. Reproduced through `MovePlanToCompleted` on 7a3fc84.
`fileHasChanges` and `add` pass their path the same way.

It needs a plan name with `[ ]`, `*` or `?`, a neighbour that matches it, and uncommitted edits in that
neighbour. Nothing is lost, but the commit holds a file the user did not mean to commit.

The fix is to have git take these paths literally. `GIT_LITERAL_PATHSPECS=1` in the child environment does that
without a new argument, so `scripts/hg2git/hg2git.sh` keeps receiving the same ones; a `:(literal)` prefix would
reach hg as part of the file name. Surfaced reviewing PR #526.
