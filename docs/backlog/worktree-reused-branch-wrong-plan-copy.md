---
worth: yes
where: pkg/git/service.go:CreateWorktreeForPlan
added: 2026-12-24
---
# a worktree run on an existing branch can use the wrong copy of the plan

`CreateWorktreeForPlan` decides whether to copy the plan from its git status in the source checkout. It does not
look at what an existing feature branch holds. Both cases were reproduced with the binary at 3755e7c.

- **Retry after an interrupted run.** The branch has the plan with finished tasks ticked, and the source copy is
  still untracked. `copyToWorktree` puts the unticked copy over the branch's plan and `CommitPlanFile` commits it
  as `add plan: <branch>`, so finished tasks run again. The README's advice to resume by running the same command
  leads here. [Inference] When no task changed the plan before the interruption, the copy equals the branch's
  plan and `CommitPlanFile` fails on an empty commit; this one was read from the code, not run.
- **Old branch with an archived plan of the same name.** The new plan is committed on master, so nothing is
  copied, and the old branch does not have it. `planLocator.Path` falls back to `completed/<name>` and the run
  reports the old plan as done. The ignored-plan error (#527) tells the user to pass a new `--branch`, but nothing
  enforces it.

Decide first what happens when the branch has ticks and the source copy has edits. The README also tells users
to stop, edit the plan and run again, so keeping the branch's copy would drop those edits, and taking the source
copy drops the ticks. The options are to merge the two, to pick one, or to stop and ask.

The second case can refuse when the worktree has no live copy of the plan, under either date form of its name.
A branch where this same plan was already archived must stay allowed, or that needs its own decision.

Surfaced by the reviews of #527.
