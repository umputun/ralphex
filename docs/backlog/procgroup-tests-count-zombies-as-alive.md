---
worth: later
where: pkg/executor/procgroup_test.go:processExists
added: 2026-12-13
---
# process-group tests count a zombie child as alive

`processExists` checks a PID with `syscall.Kill(pid, 0)`, which succeeds for a zombie. The killed `sleep`
in `TestExecClaudeRunner_KillsProcessGroup` and `TestExecClaudeRunner_KillsOrphansOnNormalExit` is
reparented to PID 1, and where PID 1 does not reap children (a container started without `--init`, whose
PID 1 is `sleep` or the test runner) it stays in state `Z`, so both `Eventually` checks time out although
the process group kill worked. GitHub CI and a normal host reap it, so the tests pass there; they failed in
a docker check run during the #500 review, on master and the PR head alike. A probe in the same image showed
`state=Z` and `kill -0` succeeding without `--init`, and the PID gone with it.

Fix: treat a zombie as gone in `processExists`, reading the state from `/proc/<pid>/stat` on Linux (macOS
has no `/proc`; `ps -o stat= -p <pid>` works on both), or reap with `wait4` where the test owns the child.
