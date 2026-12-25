---
worth: yes
where: pkg/git/service.go:CreateWorktreeForPlan
added: 2026-12-24
---
# a worktree run on an existing branch can use the wrong copy of the plan

`CreateWorktreeForPlan` compares the plan with the copy on an existing feature branch only when the plan has
uncommitted changes, and keeps the branch's copy only when the plan was not edited. These cases still use the wrong
copy. The first and the last were reproduced with the binary at 3755e7c, before that comparison was added.

- **Retry with an edited plan.** The branch has the plan with finished tasks ticked, and the source copy is
  untracked and was edited since the last run, or is committed with an uncommitted edit. `copyToWorktree` puts
  the edited, unticked copy over the branch's plan and `CommitPlanFile` commits it as `add plan: <branch>`, so
  finished tasks run again. An untracked plan that was not edited keeps the branch's copy (`branchKeepsPlan`).
- **Retry of a committed plan with an old edit.** The plan is committed on master and was edited without a commit
  before the first run. It was not touched since, but `branchKeepsPlan` takes any uncommitted change to a committed
  plan as a new edit, so the retry copies it over the ticked one too. It cannot tell this from a plan that was
  unticked on purpose after its branch was squash-merged, which must run again. Committing the edit before the
  first run avoids it. [Speculation] Comparing the branch's copy with the one on master could tell the two apart.
  This case was read from the code, not run.
- **Old branch with an archived plan of the same name.** The new plan is committed on master, so nothing is
  copied, and the old branch does not have it. `planLocator.Path` falls back to `completed/<name>` and the run
  reports the old plan as done. The ignored-plan error (#527) tells the user to pass a new `--branch`, but nothing
  enforces it.

Decide first what happens when the branch has ticks and the source copy has edits. The README also tells users
to stop, edit the plan and run again, so keeping the branch's copy would drop those edits, and taking the source
copy drops the ticks. The options are to merge the two, to pick one, or to stop and ask.

The last case can refuse when the worktree has no live copy of the plan, under either date form of its name.
A branch where this same plan was already archived must stay allowed, or that needs its own decision.

Surfaced by the reviews of #527.
