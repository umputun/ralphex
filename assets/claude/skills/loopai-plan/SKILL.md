---
description: Create a structured loopai implementation plan in docs/plans/
---

# Implementation Plan Creation

Create an implementation plan in `docs/plans/YYYYMMDD-<task-name>.md` with interactive context gathering.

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

## Prerequisites: Verify CLI Installation

Check if loopai CLI is installed (needed to execute the plan after creation):
```bash
which loopai
```

**If not found**, inform the user that this personal fork is installed from source:

```bash
git clone https://github.com/echeg/loopai
make -C loopai install
```

Proceed with plan creation regardless, but remind user to install before execution.

## Step 0: Parse Intent and Gather Context

Before asking questions, understand what the user is working on:

1. **Parse user's command arguments** to identify intent:
   - "add feature Z" / "implement W" → feature development
   - "fix bug" / "debug issue" → bug fix plan
   - "refactor X" / "improve Y" → refactoring plan
   - "migrate to Z" / "upgrade W" → migration plan
   - generic request → explore current work

2. **Launch Explore agent** (via Task tool with `subagent_type: Explore`) to gather relevant context based on intent:

   **For feature development:**
   - locate related existing code and patterns
   - check project structure (README, config files, existing similar implementations)
   - identify affected components and dependencies

   **For bug fixing:**
   - look for error logs, test failures, or stack traces
   - find related code that might be involved
   - check recent git changes in problem areas

   **For refactoring/migration:**
   - identify all files/components affected
   - check test coverage of affected areas
   - find dependencies and integration points

   **For generic/unclear requests:**
   - check `git status` and recent file activity
   - examine current working directory structure
   - identify primary language/framework from file extensions and config files

3. **Synthesize findings** into context summary:
   - what work is in progress
   - which files/areas are involved
   - what the apparent goal is
   - relevant patterns or structure discovered

4. **File adjacent problems to the backlog**, do not widen the plan to cover them:
   - real issues discovered during exploration that are outside this plan's goal go to `docs/backlog/<kebab-slug>.md` (or the project's configured `backlog_dir`)
   - entry format: a `# <short problem title>` heading, then `- found: <YYYY-MM-DD>, plan: <plan-name>, phase: planning`, `- severity: minor|major`, `- area: <primary file or package>`, then a short description with file:line references and a suggested fix direction
   - list existing files in the backlog directory first - update a similar entry instead of creating a duplicate
   - do NOT fix them now; commit that entry on its own right away with `git add <entry>` then
     `git commit -m "docs: add backlog entry" -- <entry>` - the pathspec keeps anything the user had already staged out of this commit
   - commit it before loopai runs the plan: loopai tolerates exactly one uncommitted path, the plan file, so an untracked backlog entry makes branch and worktree creation fail with `worktree has uncommitted changes`

## Step 1: Present Context and Ask Focused Questions

Show the discovered context, then ask questions **one at a time** using the AskUserQuestion tool:

"Based on your request, I found: [context summary]"

**Ask questions one at a time (do not overwhelm with multiple questions):**

When the request comes from `loopai-brainstorm` or `loopai-brainstorm-v2`, treat its approved design as authoritative. Preserve its goal, scope, constraints, chosen approach, and rejected alternatives; ask only for missing information.

1. **Plan purpose**: use AskUserQuestion - "What is the main goal?"
   - provide multiple choice with suggested answer based on discovered intent
   - wait for response before next question

2. **Scope**: use AskUserQuestion - "Which components/files are involved?"
   - provide multiple choice with suggested discovered files/areas
   - wait for response before next question

3. **Constraints**: use AskUserQuestion - "Any specific requirements or limitations?"
   - can be open-ended if constraints vary widely
   - wait for response before next question

Do not ask about the testing approach. Use regular (code first, then tests) unless the user's request explicitly asks for TDD.

Do not ask for a plan title. Derive a short descriptive title from the answered goal, and the `<task-name>` slug from that title: lowercase, ASCII-only, words joined by `-`, at most ~50 characters. The slug also becomes the branch name, so keep it specific. The user can rename the file before running it.

After all questions answered, synthesize responses into plan context.

## Step 1.5: Explore Approaches

Once the problem is understood, propose implementation approaches:

When invoked from `loopai-brainstorm` or `loopai-brainstorm-v2`, skip this step and carry its approved and rejected approaches into `## Decisions`.

1. **Propose 2-3 different approaches** with trade-offs for each
2. **Lead with recommended option** and explain reasoning
3. **Present conversationally** - not a formal document yet

Example format:
```
I see three approaches:

**Option A: [name]** (recommended)
- How it works: ...
- Pros: ...
- Cons: ...

**Option B: [name]**
- How it works: ...
- Pros: ...
- Cons: ...

Which direction appeals to you?
```

Use AskUserQuestion tool to let user select preferred approach before creating the plan.

**Skip this step** if:
- the implementation approach is obvious (single clear path)
- user explicitly specified how they want it done
- it's a bug fix with clear solution

## Step 2: Create Plan File

Check `docs/plans/` for existing files, then create `docs/plans/YYYYMMDD-<task-name>.md`:

### Plan Structure

```markdown
# [Plan Title]

## Overview
- Clear description of the feature/change being implemented
- Problem it solves and key benefits
- How it integrates with existing system

## Decisions
<!-- Optional. When invoked from loopai-brainstorm or loopai-brainstorm-v2, record its approved design here. -->
- **Context**: [why a decision was needed]
- **Chosen approach**: [approved direction and rationale]
- **Rejected alternatives**: [other approaches considered and why they were not selected]
- **Verified facts**: [facts established during discovery that constrain the implementation]

## Context (from discovery)
- Files/components involved: [list from step 0]
- Related patterns found: [patterns discovered]
- Dependencies identified: [dependencies]

## Development Approach
- **Testing approach**: Regular (code first, then tests) [TDD only if the user's request explicitly asked for it]
- Complete each task fully before moving to the next
- Make small, focused changes
- **CRITICAL: every task MUST include new/updated tests** for code changes in that task
  - tests are not optional - they are a required part of the checklist
  - write unit tests for new functions/methods
  - write unit tests for modified functions/methods
  - add new test cases for new code paths
  - update existing test cases if behavior changes
  - tests cover both success and error scenarios
- **CRITICAL: all tests must pass before starting next task** - no exceptions
- **CRITICAL: update this plan file when scope changes during implementation**
- Run tests after each change
- Maintain backward compatibility

## Testing Strategy
- **Unit tests**: required for every task (see Development Approach above)
- **E2E tests**: if project has UI-based e2e tests (Playwright, Cypress, etc.):
  - UI changes → add/update e2e tests in same task as UI code
  - Backend changes supporting UI → add/update e2e tests in same task
  - Treat e2e tests with same rigor as unit tests (must pass before next task)
  - Store e2e tests alongside unit tests (or in designated e2e directory)

## Progress Tracking
- Mark completed items with `[x]` immediately when done
- Add newly discovered tasks with ➕ prefix
- Document issues/blockers with ⚠️ prefix
- Update plan if implementation deviates from original scope
- Keep plan in sync with actual work done

## What Goes Where
- **Implementation Steps** (`[ ]` checkboxes): tasks achievable within this codebase - code changes, tests, documentation updates
- **Post-Completion** (no checkboxes): items requiring external action - manual testing, changes in consuming projects, deployment configs, third-party verifications
- **Checkbox placement**: Checkboxes belong only in Task sections (`### Task N:` or `### Iteration N:`). Do not put checkboxes in Success criteria, Overview, Context, Decisions, or Decision Log — they cause extra loop iterations.

## Decision Log
<!-- Omit this whole section from a first-time plan. Add it only when the plan was revised after feedback or
     critique (loopai-grill, draft review), or when loopai-brainstorm-v2 asks for it, and then replace this
     comment with one list item per point:
     - <YYYY-MM-DD> <source>: **accepted** - <what changed and where>
     - <YYYY-MM-DD> <source>: **rejected** - "<the point>" - <one-line reasoning>
     NEVER put checkboxes in this section. -->

## Implementation Steps

<!--
Task structure guidelines:
- Each task = ONE logical unit (one function, one endpoint, one component)
- Use specific descriptive names, not generic "[Core Logic]" or "[Implementation]"
- Aim for ~5 checkboxes per task (more is OK if logically atomic)
- **CRITICAL: Each task MUST end with writing/updating tests before moving to next**
  - tests are not optional - they are a required deliverable of every task
  - write tests for all NEW code added in this task
  - write tests for all MODIFIED code in this task
  - include both success and error scenarios in tests
  - list tests as SEPARATE checklist items, not bundled with implementation

Example (NOTICE: tests are separate checklist items):

### Task 1: Add password hashing utility
- [ ] create `auth/hash` module with HashPassword and VerifyPassword functions
- [ ] implement secure hashing with configurable cost
- [ ] write tests for HashPassword (success + error cases)
- [ ] write tests for VerifyPassword (success + error cases)
- [ ] run project tests - must pass before task 2

### Task 2: Add user registration endpoint
- [ ] create `POST /api/users` handler
- [ ] add input validation (email format, password strength)
- [ ] integrate with password hashing utility
- [ ] write tests for handler success case with table-driven cases
- [ ] write tests for handler error cases (invalid input, missing fields)
- [ ] run project tests - must pass before task 3
-->

### Task 1: [specific name - what this task accomplishes]
- [ ] [specific action with file reference - code implementation]
- [ ] [specific action with file reference - code implementation]
- [ ] write tests for new/changed functionality (success cases)
- [ ] write tests for error/edge cases
- [ ] run tests - must pass before next task

### Task N-1: Verify acceptance criteria
- [ ] verify all requirements from Overview are implemented
- [ ] verify edge cases are handled
- [ ] run full test suite (unit tests)
- [ ] run e2e tests if project has them
- [ ] run linter - all issues must be fixed
- [ ] verify test coverage meets project standard (80%+)

*Note: manual testing, deployment verification, and external checks go in Post-Completion (no checkboxes). Task section checkboxes must be automatable by the agent.*

### Task N: [Final] Update documentation
- [ ] update README.md if needed
- [ ] update project knowledge docs if new patterns discovered

*Note: loopai automatically moves completed plans to `docs/plans/completed/`*

## Technical Details
- Data structures and changes
- Parameters and formats
- Processing flow

## Post-Completion
*Items requiring manual intervention or external systems - no checkboxes, informational only*

**Manual verification** (if applicable):
- Manual UI/UX testing scenarios
- Performance testing under load
- Security review considerations

**External system updates** (if applicable):
- Consuming projects that need updates after this library change
- Configuration changes in deployment systems
- Third-party service integrations to verify
```

## Commit the Prepared Plan

After writing the finished plan or applying agreed revisions, commit that plan on the current branch before offering execution or returning the final result. Do this even when execution is postponed, unless the user explicitly asked to leave it uncommitted. Commit once per finished preparation/revision round, not during drafting. This keeps other prepared plans from blocking loopai's clean-checkout checks.

From the repository root, set `PLAN_PATH` to the exact repository-relative output path and inspect its diff (read the file too when it is new). If that path has no changes, skip the commit. Otherwise run:

```bash
git --literal-pathspecs add -- "$PLAN_PATH"
git --literal-pathspecs commit --only -m "docs: save plan $(basename "$PLAN_PATH" .md)" -- "$PLAN_PATH"
```

The explicit file path and `--only` keep unrelated staged changes out of the commit. Never stage the whole plans directory, other plans, or source code; never push or stash as part of this step. Verify that this plan is clean afterward and report the commit hash with its path. If Git is unavailable, the destination is outside a repository, or the commit fails, keep the saved plan, explain why it remains uncommitted, and do not launch execution automatically. Do not bypass hooks or change Git configuration to force a commit.

## Step 3: Offer to Start

**When the invoking skill pre-selected a grill round** (`loopai-brainstorm-v2` does), invoke the `loopai-grill` skill with the plan path right after the plan is committed and before the first question below, exactly as the "Grill the plan first" option does, then ask the questions below without that option. The user did not review the decisions that skill made alone, so the round is not optional here.

After creating the file, detect Orca and T3 Code and build the launch lines before speaking to the user:

1. **Detect Orca.** `ORCA=${ORCA_CLI_COMMAND:-orca}`; on Linux outside an Orca terminal use `orca-ide` instead of bare `orca` (there `orca` is the GNOME screen reader). Orca is available when `command -v "$ORCA"` succeeds. Do not call `orca status`; the `loopai-orca` skill runs its own preflight.
   **Detect T3 Code.** T3 Code is available when this conversation has the T3 Code tools: `mcp__t3-code__orchestrator_capabilities` appears among the available tools, and a deferred tool listed by name only counts (it loads through ToolSearch). Do not call a T3 tool here; the `loopai-t3` skill runs its own preflight and asks how to show the run. The tools can be present in a conversation that is not a T3 thread; the `loopai-t3` skill then stops and says so, so offer T3 Code anyway and let that preflight decide.
2. **Derive `FLAGS` from the effective loopai configuration.** For each key `task_model`, `review_model`, `external_reviewers`, take the first uncommented `key = value` line from `<repo root>/.loopai/config`, falling back to `${LOOPAI_CONFIG_DIR:-$HOME/.config/loopai}/config`:

   ```bash
   cfgval() {
     for f in "$(git rev-parse --show-toplevel)/.loopai/config" "${LOOPAI_CONFIG_DIR:-$HOME/.config/loopai}/config"; do
       v=$(grep -E "^[[:space:]]*${key}[[:space:]]*=" "$f" 2>/dev/null | head -1 | sed -E 's/^[^=]*=[[:space:]]*//; s/[[:space:]]+$//')
       [ -n "$v" ] && { printf '%s\n' "$v"; return; }
     done
   }
   ```

   Set `key` before each call (`key=task_model; cfgval`): the helper reads the key from that variable and takes no positional argument, because Claude Code replaces a `$` followed by a digit in this skill's text with the words of the skill's arguments.

   Map: `task_model` → `--task-model <value>`; `review_model` → `--review-model <value>`; `external_reviewers` → `--external-reviewers <value>`. Skip a key with no value. Skip a value that does not match `^[A-Za-z0-9._:,+-]+$` (the `loopai-orca` and `loopai-t3` skills reject it) and name the skipped key in the message. Join the results with single spaces into `FLAGS`.

   Read `FINALIZE_CFG` the same way (`key=finalize; cfgval`) and keep it only when it is `none`, `sync`, `pr`, or `merge`. It never enters `FLAGS`; the close-out question below uses it.
3. **Read `HISTORY`, `LAST_LAUNCHER`, and `LAST_FLAGS` from the launch history.** loopai itself writes `${LOOPAI_CONFIG_DIR:-$HOME/.config/loopai}/launch-history` on every plan-executing launch: one line per launch, newest first, `<UTC time>\t<launcher>\t<flags>`, where the launcher is `orca`, `t3-terminal` (a T3 Code terminal tab in an existing thread), `t3-thread` (a loopai thread of its own), `t3` (either T3 Code mode, written by older loopai builds), or `cli`. The file holds flag strings only, never tokens or paths. Read it only; never write to it.

   ```bash
   HIST="${LOOPAI_CONFIG_DIR:-$HOME/.config/loopai}/launch-history"
   HISTORY=$(awk -F'\t' '
     function ok(s,   n, t, i, seen) {
       n = split(s, t, " ")
       if (n == 0 || n % 2) return 0
       for (i = 1; i <= n; i += 2) {
         if (t[i] !~ /^--(task-model|review-model|external-reviewers|finalize)$/ || seen[t[i]]++) return 0
         if (t[i] == "--finalize") { if (t[i+1] !~ /^(none|sync|pr|merge)$/) return 0; continue }
         if (t[i+1] !~ /^[A-Za-z0-9._:,+-]+$/) return 0
         if (t[i] != "--external-reviewers" && t[i+1] !~ /^(claude|codex)(:|$)/) return 0
       }
       return 1
     }
     function models(s) { sub(/ --finalize [a-z]+/, "", s); sub(/^--finalize [a-z]+ ?/, "", s); return s }
     $(2) ~ /^(orca|t3-terminal|t3-thread|t3|cli)$/ && ok($(3)) && !dup[models($(3))]++ { print $(3); if (++k == 3) exit }
   ' "$HIST" 2>/dev/null)
   LAST=$(awk -F'\t' '
     function ok(s,   n, t, i, seen) {
       n = split(s, t, " ")
       if (n == 0 || n % 2) return 0
       for (i = 1; i <= n; i += 2) {
         if (t[i] !~ /^--(task-model|review-model|external-reviewers|finalize)$/ || seen[t[i]]++) return 0
         if (t[i] == "--finalize") { if (t[i+1] !~ /^(none|sync|pr|merge)$/) return 0; continue }
         if (t[i+1] !~ /^[A-Za-z0-9._:,+-]+$/) return 0
         if (t[i] != "--external-reviewers" && t[i+1] !~ /^(claude|codex)(:|$)/) return 0
       }
       return 1
     }
     $(2) ~ /^(orca|t3-terminal|t3-thread|t3)$/ && ($(3) == "" || ok($(3))) { print $(2) "\t" $(3); exit }
   ' "$HIST" 2>/dev/null)
   LAST_LAUNCHER=$(printf '%s' "$LAST" | cut -f1)
   LAST_FLAGS=$(printf '%s' "$LAST" | cut -f2)
   ```

   `HISTORY` holds up to three flag strings, newest first, one per line, distinct in their model and reviewer flags: of two launches that differ only in `--finalize`, the newer one is listed. A line the skill cannot validate is skipped, never offered: an unknown launcher, a token other than `--task-model`, `--review-model`, `--external-reviewers`, or `--finalize` (or one given twice), a value outside `^[A-Za-z0-9._:,+-]+$`, a model spec without the `claude`/`codex` provider, or a `--finalize` value other than `none`, `sync`, `pr`, or `merge`. A line with no flags is not listed; the "No flags" option below covers it. `LAST_LAUNCHER` and `LAST_FLAGS` come from the newest line whose launcher is `orca`, `t3-terminal`, `t3-thread`, or `t3` and whose flags are empty or pass that same validation: a `cli` run never changes them, and a line that cannot be replayed is skipped. A missing, unreadable, or empty file yields all three empty, and everything below behaves as it would without history.

   **The last launch is replayable** when `LAST_LAUNCHER` is `orca` with Orca available, or `t3-terminal`, `t3-thread`, or `t3` with T3 Code available. Its summary `<LAST>` is "Orca", "T3 Code, terminal in this thread", "T3 Code, new loopai thread", or "T3 Code" (for `t3`, whose mode was not recorded), followed by `LAST_FLAGS` in backticks, or by "no flags" when it is empty.

**With Orca or T3 Code available**, tell the user (print only the lines for what is available):

"Created plan: `docs/plans/YYYYMMDD-<task-name>.md`

Run in Orca:
`/loopai:loopai-orca docs/plans/YYYYMMDD-<task-name>.md <FLAGS>`

Run in T3 Code:
`/loopai:loopai-t3 docs/plans/YYYYMMDD-<task-name>.md <FLAGS>`"

When `FLAGS` is empty, add one line: "No `task_model`/`review_model`/`external_reviewers` set in `.loopai/config`, so the run uses loopai defaults — append `--task-model`, `--review-model`, `--external-reviewers` to the line above or set those keys in `.loopai/config`." When the last launch is replayable, add: "Last launch: <LAST>". When `HISTORY` is non-empty, add: "Recent flag combinations from earlier launches are offered once you pick a launcher."

**When the last launch is replayable**, use AskUserQuestion — "How do you want to proceed?" — with the options below, always in this order:
- "Run as last time: <LAST>" (Recommended): launch with `LAST_FLAGS` exactly, without asking the flags or the close-out (a `--finalize MODE` recorded in `LAST_FLAGS` is replayed as part of them; without one the run follows the `finalize` config key): for `orca`, invoke the `loopai-orca` skill with the plan path followed by `LAST_FLAGS`; for the T3 launchers, invoke the `loopai-t3` skill with the plan path followed by `LAST_FLAGS` and then `--mode terminal` for `t3-terminal` or `--mode thread` for `t3-thread` (nothing for `t3`, so that skill asks its mode question). `loopai-t3` asks nothing more unless its Mode 1 gate fails for `--mode terminal`, when it asks the mode naming the failed condition. The grill offer is not repeated: choosing this launches now.
- "Grill the plan first", until a grill round of this plan has run in this conversation: invoke the `loopai-grill` skill with the plan path (grill mode, which critiques the plan with Claude and Codex, applies the verified findings the repository decides, and asks only about forks), then ask this question again without this option. The flags are chosen only after that second question, so a grill never fixes them in advance.
- "Choose launcher and flags": ask the launcher question below, without its grill option.
- "Not now": stop.

**The launcher question** is the first question when the last launch is not replayable, and the second one after "Choose launcher and flags". Use AskUserQuestion — "How do you want to proceed?" — with the options below, always in this order. "(Recommended)" goes to the option for `LAST_LAUNCHER` (the launcher of the newest replayable history line, the three T3 tags all meaning T3 Code) when that launcher is available; otherwise, including when `LAST_LAUNCHER` is empty, it goes to the first launcher offered:
- "Run in Orca now", only with Orca available: choose the flags and then the close-out as described under "Choosing the flags" and "Choosing the close-out", then invoke the `loopai-orca` skill with the plan path followed by the resulting string.
- "Run in T3 Code now", only with T3 Code available: choose the flags and the close-out the same way, then invoke the `loopai-t3` skill with the plan path followed by the resulting string. That skill then asks only its mode question (a terminal tab in this thread or a new loopai thread that shows Working), never the flags again.
- "Start implementation here": begin with task 1
- "Grill the plan first", only when this is the first question and until a grill round of this plan has run in this conversation: invoke the `loopai-grill` skill with the plan path as above, then ask this question again without this option. The flags are chosen only after that second question, so a grill never fixes them in advance.
- "Not now": stop. AskUserQuestion takes at most four options: when Orca and T3 Code are both available and the grill option is offered, leave "Not now" out; the user can still decline by choosing "Other". It returns once the grill option is gone.

**Choosing the flags** (after the user picks Orca or T3 Code; `<launcher>` below is "Orca" or "T3 Code"):
- `HISTORY` empty and `FLAGS` non-empty: do not ask; use exactly the `FLAGS` printed above.
- `HISTORY` non-empty: ask AskUserQuestion — "Which loopai flags should the <launcher> run use?" — with one option per `HISTORY` entry labelled by its flags, newest first and the newest marked "(Recommended)"; then, when `FLAGS` is non-empty and not already among them, "From .loopai/config: <FLAGS>"; then "No flags (models and reviewers from .loopai/config and loopai defaults)" and "Cancel". AskUserQuestion takes at most four options: when the list is longer, drop the oldest `HISTORY` entries until it fits, always keeping the newest one, the config option, "No flags", and "Cancel".
- `HISTORY` and `FLAGS` both empty: ask "Which loopai flags should the <launcher> run use? Choose Other and type them, e.g. `--task-model codex:gpt-5.6-sol:high --review-model claude:opus:high --external-reviewers claude:opus:high,codex:gpt-6.2-astra:high,claude:fable:high`" with the options "No flags (loopai defaults: Claude for every phase)" and "Cancel".
- A selected history or config option is used exactly as listed, without the "From .loopai/config: " prefix or the "(Recommended)" suffix. "No flags" is the empty string. "Cancel" stops without launching. "Other" is the manual-entry path: accept only `--task-model SPEC`, `--review-model SPEC`, `--external-reviewers LIST` with values matching `^[A-Za-z0-9._:,+-]+$`, where each `SPEC` starts with `claude` or `codex` (`provider[:model[:effort]]`), and `--finalize MODE` with `MODE` one of `none`, `sync`, `pr`, `merge`; on any other token repeat the question naming it verbatim.
- The chosen string, possibly empty, then goes through "Choosing the close-out".

**Choosing the close-out** (after the flags are chosen, on every Orca or T3 Code launch except "Run as last time"): the finalize mode is what loopai does with the plan branch after a successful run.
- `DEFAULT_FINALIZE` is the `--finalize` value in the chosen flags; without one, `FINALIZE_CFG`; without that, `none`, loopai's own default.
- Ask AskUserQuestion — "What should loopai do with the plan branch after a successful run?" — with the four options below, always in this order, "(Recommended)" on the one for `DEFAULT_FINALIZE`:
  - "Open a pull request" (`pr`): merge the base branch into the plan branch, validate, push, and open a pull request whose body is the completion report.
  - "Open a pull request and merge it" (`merge`): the same, then merge the pull request on GitHub once its checks pass.
  - "Only sync with the base branch" (`sync`): merge the base branch into the plan branch and validate; nothing is pushed.
  - "Leave the branch as it is" (`none`): close it out later with `/loopai:loopai-merge`.
- `pr` and `merge` need the `gh` CLI and a GitHub `origin`. A close-out that cannot finish never fails the run; loopai reports it as `finalize incomplete`.
- "Other" accepts only one of the four mode names; on anything else repeat the question naming it verbatim.
- Remove any `--finalize MODE` pair from the chosen flags and append `--finalize <mode>` for the answer, `none` included: an explicit `none` overrides a `finalize` config key, and loopai records the flag in the launch history, so "Run as last time" replays this answer.
- Pass the resulting string to `loopai-orca`/`loopai-t3` exactly. The flag and close-out choices are made here, so those skills must not ask again.

**Without Orca or T3 Code**, tell the user:

"Created plan: `docs/plans/YYYYMMDD-<task-name>.md`"

Then use AskUserQuestion — "How do you want to proceed?" — with "Start implementation here" (begin with task 1), "Grill the plan first" (as above: invoke `loopai-grill` with the plan path, then ask again without it), and "Not now" (stop).

## Execution Enforcement

**CRITICAL testing rules during implementation:**

1. **After completing code changes in a task**:
   - STOP before moving to next task
   - Add tests for all new functionality
   - Update tests for modified functionality
   - Run project test command
   - Mark completed items with `[x]` in plan file
   - **Use TodoWrite tool to track progress and mark todos completed immediately (do not batch)**

2. **If tests fail**:
   - Fix the failures before proceeding
   - Do NOT move to next task with failing tests
   - Do NOT skip test writing

3. **Only proceed to next task when**:
   - All task items completed and marked `[x]`
   - Tests written/updated
   - All tests passing

4. **Plan tracking during implementation**:
   - Update checkboxes immediately when tasks complete
   - Add ➕ prefix for newly discovered tasks
   - Add ⚠️ prefix for blockers
   - Modify plan if scope changes significantly

5. **On completion**:
   - Verify all checkboxes marked
   - Run final test suite
   - *loopai automatically moves plan to `docs/plans/completed/`*

6. **Partial implementation exception**:
   - If a task provides partial implementation where tests cannot pass until a later task:
     - Still write the tests as part of this task (required)
     - Add TODO comment in test code noting the dependency
     - Mark the test checkbox as completed with note: `[x] write tests ... (fails until Task X)`
     - Do NOT skip test writing or defer until later
   - When the dependent task completes, remove the TODO comment and verify tests pass

This ensures each task is solid before building on top of it.

## Key Principles

- **One question at a time** - do not overwhelm user with multiple questions in a single message
- **Multiple choice preferred** - easier to answer than open-ended when possible
- **YAGNI ruthlessly** - remove unnecessary features from all designs, keep scope minimal
- **Lead with recommendation** - have an opinion, explain why, but let user decide
- **Explore alternatives** - always propose 2-3 approaches before settling (unless obvious)
- **Duplication vs abstraction** - when code repeats, ask user: prefer duplication (simpler, no coupling) or abstraction (DRY but adds complexity)? explain trade-offs before deciding
