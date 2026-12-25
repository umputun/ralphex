---
worth: later
where: pkg/git/service.go:MovePlanToCompleted
added: 2026-12-25
---
# a worktree is removed with a plan the agent archived but did not commit

With `--worktree`, when the agent moves the finished plan into `completed/` itself and does not commit the
move, `resolvePlanMoveTargets` finds the file there and returns `done=true`. `MovePlanToCompleted` then
returns `movedOnly=false`, which means committed, so `archivePlan` clears the preserve flag. The summary says
`committed on branch foo` and the worktree is removed with `--force`.

Reproduced on ede2cd0 with a stub agent that ticks the plan, commits the tick, then runs plain `mv`:

- the branch still has the plan at `docs/plans/2026-05-12-foo.md`, so it looks active
- the ticks that were committed are kept, the move and any uncommitted ticks are lost

The README says that a worktree whose plan archive was not committed is kept.

A fix has to check that git has the archived copy committed before the `done` branch reports it, and keep the
worktree when it does not. The `already_archived_plan_releases_worktree` test covers only the committed case.

Rare: the prompts do not ask the agent to archive the plan, and it also has to skip the commit. Surfaced
reviewing #531.
