---
worth: later
where: pkg/processor/phase/task.go:TaskPhase.Run
added: 2026-12-23
---
# the copilot wrapper checks the old path after a plan is renamed during the run

`TaskPhase.Run` builds the task prompt once, before the iteration loop, so every Copilot run gets the plan
path the task phase started with. When a session renames the plan (moves it into `completed/`, or switches
the date prefix), `planLocator.Path` finds the new file, but `task_complete_fallback` in
`scripts/copilot-as-claude/copilot-as-claude.sh` still tests the old path and sends nothing. If Copilot also
exits without a signal, ralphex starts it again on a finished plan until the iteration limit.

Reproduced with a stub Copilot and a finished plan moved into `completed/`: no signal.

Two candidate fixes:

- build the prompt inside the loop, so every executor gets the current path. It changes the prompt for all
  of them, not only Copilot.
- probe the `plan.CandidatePaths` locations in the wrapper. It is local to Copilot, but adds one more rule
  that must match Go.

Surfaced reviewing #518. Rare: it needs a rename during the run and a Copilot exit without a signal.
