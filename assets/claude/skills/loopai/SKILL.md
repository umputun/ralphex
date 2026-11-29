---
description: Run loopai autonomous plan execution with progress monitoring
argument-hint: 'optional plan file path'
allowed-tools: [Bash, Read, AskUserQuestion, TaskOutput, Glob]
---

# loopai - Autonomous Plan Execution

**SCOPE**: This command ONLY launches loopai, monitors progress, and reports status. Do NOT take any other actions.

## Skill Contract Check

Run this first and read the printed line:

```bash
expected=5
if ! command -v loopai >/dev/null 2>&1; then
  actual=missing
else
  actual=$(loopai --skill-contract 2>/dev/null) || actual=0
  case $actual in ''|*[!0-9]*) actual=0 ;; esac
fi
echo "skill contract: skill=$expected binary=$actual"
```

- `binary=missing`: continue with this skill's existing handling of a missing CLI.
- `binary` lower than `skill`: tell the user "the installed loopai binary is older than these skills; run `/loopai:loopai-update`", then continue.
- `binary` higher than `skill`: tell the user "these skills are older than the installed loopai binary; run `/loopai:loopai-update`, then `/reload-plugins` or restart the session", then continue.
- equal: continue silently.

Never stop on a mismatch.

## Step 0: Verify CLI Installation

Check if loopai CLI is installed:
```bash
which loopai
```

**If not found**, explain that this personal fork is installed from source:

```bash
git clone https://github.com/echeg/loopai
make -C loopai install
```

`make install` puts the binary in `~/.local/bin` (or `$LOOPAI_BIN_DIR`), which must be on `PATH`. **Do not proceed until `which loopai` succeeds.**

## Step 1: Check for Plan Argument

Check `$ARGUMENTS` for optional plan file path:
- if argument provided: validate file exists using Read tool, skip plan selection in Step 3
- if no argument: will ask for plan selection in Step 3

## Step 2: Ask Execution Mode

Use AskUserQuestion:
- header: "Mode"
- question: "Which execution mode should loopai use?"
- options:
  - label: "Full (Recommended)"
    description: "Tasks + internal reviews + cross-provider review + final review"
  - label: "Review"
    description: "Skip tasks and run the configured review pipeline"
  - label: "External-only"
    description: "Start at external review, then run conditional post-review and finalize"

## Step 3: Plan Selection (if no argument provided)

**If Full mode selected:**
- Use Glob: `docs/plans/*.md` (excludes completed/)
- Plan is REQUIRED
- **IMPORTANT**: Glob returns oldest-first, so REVERSE the list to get most recent first
- Build AskUserQuestion with up to 4 most recent plans
- First option (most recent) should have "(Recommended)" suffix
- User MUST select one

**If Review or External-only mode selected:**
- Use Glob: `docs/plans/**/*.md` (includes completed/ for context)
- Plan is OPTIONAL
- **IMPORTANT**: Glob returns oldest-first, so REVERSE the list to get most recent first
- Build AskUserQuestion with up to 4 most recent plans PLUS "None" option at the end
- First plan option (most recent) should have "(Recommended)" suffix
- "None" option description: "Review existing changes without a plan file"
- If user selects "None", run without plan file

## Step 4: Ask Max Iterations

Use AskUserQuestion:
- header: "Iterations"
- question: "Maximum number of task iterations?"
- options:
  - label: "50 (Recommended)"
    description: "Default - suitable for most plans"
  - label: "25"
    description: "Shorter plans or quick iterations"
  - label: "100"
    description: "Large plans with many tasks"

## Step 5: Launch loopai in Background

Build and run the command:

```bash
loopai \
  [--review]              # if user selected "Review" mode
  [--external-only]       # if user selected "External-only" mode
  [--max-iterations N]    # from user selection (25, 50, or 100)
  [plan-file]             # from argument OR plan selection (omit if "None" selected)
```

Run using Bash tool with `run_in_background: true`. **Save the task_id from the response** - needed for status checks later.

**Determine progress filename** based on mode and plan selection:
- Full mode + plan: `.loopai/progress/progress-{plan-stem}.txt`
- Review mode + plan: `.loopai/progress/progress-{plan-stem}-review.txt`
- External-only + plan: `.loopai/progress/progress-{plan-stem}-codex.txt`
- Full mode + no plan: `.loopai/progress/progress.txt`
- Review mode + no plan: `.loopai/progress/progress-review.txt`
- External-only + no plan: `.loopai/progress/progress-codex.txt`

Where `{plan-stem}` is the plan filename without extension (e.g., `fix-bugs` from `fix-bugs.md`).

## Step 6: Confirm Launch

1. Wait 10-15 seconds for initialization
2. Read last 20 lines of progress file: `tail -20 [progress-filename]`
3. Confirm loopai started by checking for "Plan:", "Branch:", "Started:" lines
4. Report launch confirmation:

```
loopai started. Task ID: [task_id]

Plan: [plan file from progress file]
Branch: [branch from progress file]
Mode: [mode from progress file]
Progress file: [progress-filename]

Manual monitoring:
  tail -f [progress-filename]      # live stream
  tail -50 [progress-filename]     # recent activity

loopai runs autonomously (can take hours). Process continues if you close this conversation.
Ask "check loopai" to get status update.
```

**STOP HERE after reporting launch status. Do not continue monitoring automatically.**

## Step 7: Progress Check (only on explicit user request)

If user explicitly asks "check loopai", "loopai status", or "how is loopai doing":

1. Use TaskOutput tool with `block: false` to check process status (use task_id from Step 5)
2. Read last 40 lines of progress file (use filename from Step 5)

**If process still running:**
- Report current phase from progress file:
  - "task iteration N" → Task Execution phase
  - "codex iteration N" → Codex External Review phase
  - "review pass 1/2" → Claude Review phase
- Show recent activity lines

**If process exited (TaskOutput shows completion):**
- Exit code 0 → success, report "loopai completed successfully", then report the finalize outcome from the last summary lines and tell the user the matching next step:
  - `PR merged` → finalize already merged the pull request on GitHub; nothing is left to close out
  - `PR: <url>` without `PR merged` → finalize opened the pull request; it is reviewed and merged on GitHub. A `finalize incomplete: <reason>` line after it (checks failed or timed out, merge refused or only queued) means that pull request is still open: report the reason; it is fixed or merged on GitHub, not with `/loopai-merge`
  - `finalize incomplete: <reason>` with no `PR:` line, a `finalize:` line with no `PR:` line (`finalize = sync` merged the base and validated), or no finalize lines at all (finalize is off by default) → tell the user to invoke `/loopai-merge <plan>` to review the completion report and choose merge, PR, or cancel
- Exit code non-zero → failure, report "loopai failed"
- Read final lines of progress file for summary

**After reporting status, STOP. Do not offer to do anything else.**

## Constraints

- This command is ONLY for launching and monitoring loopai
- Do NOT offer to help with code, commits, PRs, or anything else
- Do NOT make suggestions or recommendations beyond status reporting
- Do NOT take any actions on the codebase
- After launch confirmation: wait for user to explicitly request status check
- After status check: report and stop

## Nested Claude Code Sessions

loopai automatically strips the Claude Code session env vars (`CLAUDECODE`, `CLAUDE_CODE_SESSION_ID`, and the rest of that family) from child processes, allowing it to run from inside Claude Code. If the nested session error is somehow encountered, loopai detects it via error pattern matching and exits gracefully instead of looping.

Running from a standalone terminal is still recommended for the best experience.
