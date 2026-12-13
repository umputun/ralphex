---
worth: yes
where: pkg/executor/executor_test.go:TestClaudeExecutor_Run_IdleTimeoutNotFiredOnContinuousOutput
added: 2026-12-13
---
# idle-timeout test flakes under -race on a loaded box

`TestClaudeExecutor_Run_IdleTimeoutNotFiredOnContinuousOutput` got `"x"` instead of `"xxxxx"` once under
`go test -race` in a 4-CPU docker container (rr's PR checks on PR #499's head). It passed 5 of 5 runs on
macOS and in GitHub CI. Cause not established. The mock writes five lines 30ms apart against a 200ms idle
timeout, so the whole run (150ms) fits inside one timeout and a normal pass does not show that output
resets the timer. Needs the cause found and a test that proves the reset, not a retry.
