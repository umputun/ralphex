---
worth: later
where: cmd/ralphex/main.go:displayStats
added: 2026-12-24
---
# the summary prints the plan's original name after a date-form rename

When the plan is renamed during the run between `2026-05-12-foo.md` and `20260512-foo.md`,
`MovePlanToCompleted` archives it under its current name. `displayStats` builds the printed path from
`req.PlanFile`, so the summary names `completed/2026-05-12-foo.md`, which does not exist or belongs to an
earlier run with the same slug. The archive itself is correct, only the printed path is wrong.

The fix is to return the archive path from `MovePlanToCompleted` through `archivePlan` and print that. Found by
reading the code while reviewing PR #526, not run.
