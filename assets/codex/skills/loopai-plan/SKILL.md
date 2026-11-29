---
name: loopai-plan
description: Create a structured loopai implementation plan in docs/plans/ through interactive context gathering. Use when the user asks to plan a feature, bug fix, refactor, or migration, or explicitly requests a loopai plan.
metadata:
  short-description: Create a loopai plan
---

# loopai-plan - Create an Implementation Plan

Produce a plan, not an implementation. The output is one file at `docs/plans/YYYYMMDD-<slug>.md`.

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
- `binary` lower than `skill`: tell the user "the installed loopai binary is older than these skills; run `$loopai-update`", then continue.
- `binary` higher than `skill`: tell the user "these skills are older than the installed loopai binary; run `$loopai-update`, then restart the Codex session", then continue.
- equal: continue silently.

Never stop on a mismatch.

## Prerequisites

```bash
command -v loopai
```

Missing loopai does not block planning. Mention the source install once and continue:

```bash
git clone https://github.com/echeg/loopai
make -C loopai install
```

## Step 0: Read Intent, Then the Repository

Classify the request first - feature, bug fix, refactor, migration, or unclear - then gather context yourself with `rg`, `ls`, `git log`, and `git status`. Read repository instructions (`AGENTS.md`, `CLAUDE.md`, `README.md`) before proposing anything.

What to look for, by intent:

- **Feature**: existing code with the same shape, project structure, affected components and their dependencies.
- **Bug fix**: failing tests, error output, stack traces, and recent commits touching the suspect area.
- **Refactor or migration**: every affected file, the test coverage protecting it, and the integration points.
- **Unclear**: `git status`, recently modified files, and the primary language and framework.

Summarize what you found: work in progress, files involved, apparent goal, patterns worth following.

**File adjacent problems to the backlog instead of widening the plan.** A real issue outside this plan's goal goes to `docs/backlog/<kebab-slug>.md` (or the project's configured `backlog_dir`): a `# <short title>` heading, then `- found: <YYYY-MM-DD>, plan: <plan-name>, phase: planning`, `- severity: minor|major`, `- area: <primary file or package>`, then a short description with file:line references and a fix direction. List the existing backlog files first and update a similar entry rather than duplicating it. Do not fix it now. Commit the entry on its own immediately:

```bash
git add <entry> && git commit -m "docs: add backlog entry" -- <entry>
```

The pathspec keeps anything the user had already staged out of that commit. Commit it before loopai runs: loopai tolerates exactly one uncommitted path, the plan file, so an untracked backlog entry makes branch and worktree creation fail with `worktree has uncommitted changes`.

## Step 1: Ask Focused Questions

Show the discovered context, then ask **one question per message**, waiting for each answer. Offer concrete options as a numbered list with a recommendation, and accept a number in reply.

1. **Goal** - what is the main outcome?
2. **Scope** - which components and files are involved?
3. **Constraints** - requirements or limitations that shape the design?

Do not ask about the testing approach. Use regular (code first, then tests) unless the user's request explicitly asks for TDD.

Do not ask for a plan title. Derive a short descriptive title from the answered goal, and the `<slug>` from that title: lowercase, ASCII-only, words joined by `-`, at most ~50 characters. The slug also becomes the branch name, so keep it specific. The user can rename the file before running it.

When the request arrives from `$loopai-brainstorm` or `$loopai-brainstorm-v2`, its approved design is authoritative: preserve the goal, scope, constraints, chosen approach, and rejected alternatives, and ask only for what is genuinely missing.

## Step 1.5: Explore Approaches

Propose two or three meaningfully different approaches with trade-offs, lead with a recommendation and its reasoning, and ask which direction to take before drafting.

Skip this step when the approach is obvious, the user already specified it, or it is a bug fix with one clear solution. Skip it when invoked from `$loopai-brainstorm` or `$loopai-brainstorm-v2` and carry that dialogue's approved and rejected approaches into `## Decisions` instead.

## Step 2: Write the Plan File

Check `docs/plans/` for collisions, then write `docs/plans/YYYYMMDD-<slug>.md`.

### Required structure

```markdown
# <Plan Title>

## Overview
- what is being built and the problem it solves
- how it fits the existing system

## Decisions
<!-- Optional. Record an approved design from $loopai-brainstorm or $loopai-brainstorm-v2 here. -->
- **Context**: why a decision was needed
- **Chosen approach**: the approved direction and its rationale
- **Rejected alternatives**: what else was considered and why it lost
- **Verified facts**: what discovery established that constrains the work

## Context (from discovery)
- files and components involved
- patterns found in the codebase
- dependencies identified

## Development Approach
- **Testing approach**: regular (code first, then tests); TDD only if the request
  explicitly asked for it
- complete each task fully before starting the next
- **every task MUST include new or updated tests** for the code it changes -
  success and error paths, listed as their own checklist items
- **all tests must pass before the next task starts**
- update this plan file when scope changes during implementation

## Testing Strategy
- unit tests are required for every code-changing task
- when the project has UI e2e tests, changes to UI or its backing endpoints
  update those tests in the same task, held to the same standard

## Progress Tracking
- mark finished items `[x]` immediately
- prefix newly discovered tasks with a plus sign, blockers with a warning sign
- keep the plan in sync with the work actually done

## Decision Log
<!-- Omit entirely from a first-time plan. Add it only after the plan was revised
     following critique or draft review, then one list item per point:
     - <YYYY-MM-DD> <source>: **accepted** - <what changed and where>
     - <YYYY-MM-DD> <source>: **rejected** - "<the point>" - <one-line reasoning>
     NEVER put checkboxes in this section. -->

## Implementation Steps

### Task 1: <specific name saying what the task accomplishes>
- [ ] <concrete action naming the file>
- [ ] <concrete action naming the file>
- [ ] write tests for the new behavior (success cases)
- [ ] write tests for error and edge cases
- [ ] run project tests - must pass before task 2

### Task N-1: Verify acceptance criteria
- [ ] verify every requirement from Overview is implemented
- [ ] verify edge cases are handled
- [ ] run the full test suite
- [ ] run e2e tests when the project has them
- [ ] run the project linter - every issue must be fixed

### Task N: <Final> Update documentation
- [ ] update README and project docs when behavior changed

## Technical Details
- data structures, parameters, formats, processing flow

## Post-Completion
*Manual or external work - no checkboxes, informational only*
- manual verification, load or security review
- consuming projects, deployment config, third-party checks
```

### Format rules loopai enforces

- Task headings must use the structural English keyword: `### Task N: <title>` or `### Iteration N: <title>`. Localized keywords are not parsed, even when the rest of the plan is in another language.
- **Checkboxes belong only inside Task sections.** A checkbox in Overview, Context, Decisions, Decision Log, or success criteria causes extra executor iterations. `FileHasUncompletedCheckbox` counts a stray checkbox above `## Implementation Steps`, so such a plan never reads as complete.
- One task is one logical unit - a function, an endpoint, a component - with roughly five checkboxes.
- Each task ends with its own test checkboxes and a "run project tests" checkbox, phrased generically since the project may be in any language.
- loopai moves the finished plan to `docs/plans/completed/` itself.

## Commit the Prepared Plan

After writing the finished plan or applying agreed revisions, commit that plan on the current branch before offering execution or returning the final result. Do this even when execution is postponed, unless the user explicitly asked to leave it uncommitted. Commit once per finished preparation/revision round, not during drafting. This keeps other prepared plans from blocking loopai's clean-checkout checks.

From the repository root, set `PLAN_PATH` to the exact repository-relative output path and inspect its diff (read the file too when it is new). If that path has no changes, skip the commit. Otherwise run:

```bash
git --literal-pathspecs add -- "$PLAN_PATH"
git --literal-pathspecs commit --only -m "docs: save plan $(basename "$PLAN_PATH" .md)" -- "$PLAN_PATH"
```

The explicit file path and `--only` keep unrelated staged changes out of the commit. Never stage the whole plans directory, other plans, or source code; never push or stash as part of this step. Verify that this plan is clean afterward and report the commit hash with its path. If Git is unavailable, the destination is outside a repository, or the commit fails, keep the saved plan, explain why it remains uncommitted, and do not launch execution automatically. Do not bypass hooks or change Git configuration to force a commit.

## Step 3: Offer to Start

Detect Orca before speaking: `ORCA=${ORCA_CLI_COMMAND:-orca}`, and on Linux outside an Orca terminal use `orca-ide` instead of bare `orca`, which is the GNOME screen reader there. Orca is available when `command -v "$ORCA"` succeeds. Do not call `orca status`; `$loopai-orca` runs its own preflight. T3 Code is available when one bounded direct call of `mcp__t3_code__orchestrator_capabilities` succeeds and returns a non-null `parentThreadId` (in Codex code mode, `tools.mcp__t3_code__orchestrator_capabilities({})`). Make that single attempt, without retrying; a missing tool, an error, or a null `parentThreadId` means T3 Code is not available. `$loopai-t3` runs its own preflight.

Derive `FLAGS` from the effective configuration - the first uncommented `key = value` for `task_model`, `review_model`, and `external_reviewers`, taken from `<repo root>/.loopai/config` and falling back to `${LOOPAI_CONFIG_DIR:-$HOME/.config/loopai}/config`:

```bash
cfgval() {
  for f in "$(git rev-parse --show-toplevel)/.loopai/config" "${LOOPAI_CONFIG_DIR:-$HOME/.config/loopai}/config"; do
    v=$(grep -E "^[[:space:]]*${key}[[:space:]]*=" "$f" 2>/dev/null | head -1 | sed -E 's/^[^=]*=[[:space:]]*//; s/[[:space:]]+$//')
    [ -n "$v" ] && { printf '%s\n' "$v"; return; }
  done
}
```

Set `key` before each call (`key=task_model; cfgval`); the helper reads the key from that variable rather than from an argument.

Map the three keys to `--task-model <v>`, `--review-model <v>`, `--external-reviewers <v>`. Skip a key with no value, and skip a value that does not match `^[A-Za-z0-9._:,+-]+$` - `$loopai-orca` and `$loopai-t3` reject it - naming the skipped key. Join with single spaces.

Read `FINALIZE_CFG` the same way (`key=finalize; cfgval`) and keep it only when it is `none`, `sync`, `pr`, or `merge`. It never enters `FLAGS`; the close-out question below uses it.

Then read `HISTORY`, `LAST_LAUNCHER`, and `LAST_FLAGS` from the launch history. loopai itself writes `${LOOPAI_CONFIG_DIR:-$HOME/.config/loopai}/launch-history` on every plan-executing launch: one line per launch, newest first, `<UTC time>\t<launcher>\t<flags>`, where the launcher is `orca`, `t3-terminal` (a T3 Code terminal tab in an existing thread), `t3-thread` (a loopai thread of its own), `t3` (either T3 Code mode, written by older loopai builds), or `cli`. The file holds flag strings only, never tokens or paths. Read it only; never write to it.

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

`HISTORY` holds up to three flag strings, newest first, one per line, distinct in their model and reviewer flags: of two launches that differ only in `--finalize`, the newer one is listed. A line the skill cannot validate is skipped, never offered: an unknown launcher, a token other than `--task-model`, `--review-model`, `--external-reviewers`, or `--finalize` (or one given twice), a value outside `^[A-Za-z0-9._:,+-]+$`, a model spec without the `claude`/`codex` provider, or a `--finalize` value other than `none`, `sync`, `pr`, or `merge`. A line with no flags is not listed; the "No flags" choice below covers it. `LAST_LAUNCHER` and `LAST_FLAGS` come from the newest line whose launcher is `orca`, `t3-terminal`, `t3-thread`, or `t3` and whose flags are empty or pass that same validation: a `cli` run never changes them, and a line that cannot be replayed is skipped. A missing, unreadable, or empty file yields all three empty, and everything below behaves as it would without history.

**The last launch is replayable** when `LAST_LAUNCHER` is `orca` with Orca available, or `t3-terminal`, `t3-thread`, or `t3` with T3 Code available. Its summary `<LAST>` is "Orca", "T3 Code, terminal in this thread", "T3 Code, new loopai thread", or "T3 Code" (for `t3`, whose mode was not recorded), followed by `LAST_FLAGS` in backticks, or by "no flags" when it is empty.

With Orca available, report the plan path and the launch line `$loopai-orca <plan> <FLAGS>`; with T3 Code available, also the line `$loopai-t3 <plan> <FLAGS>`. When `FLAGS` came out empty, add one line saying no `task_model`/`review_model`/`external_reviewers` is set, so the run would use loopai defaults. When the last launch is replayable, add the line "Last launch: <LAST>". When `HISTORY` is non-empty, add that recent flag combinations from earlier launches are offered once a launcher is picked.

**When the last launch is replayable**, ask how to proceed as a numbered list, always in this order: "Run as last time: <LAST>" marked "(Recommended)", "Choose launcher and flags", or stop. "Run as last time" launches with `LAST_FLAGS` exactly, without asking the flags or the close-out (a `--finalize MODE` recorded in `LAST_FLAGS` is replayed as part of them; without one the run follows the `finalize` config key): for `orca`, invoke `$loopai-orca` with the plan and `LAST_FLAGS`; for the T3 launchers, invoke `$loopai-t3` with the plan, `LAST_FLAGS`, and then `--mode terminal` for `t3-terminal` or `--mode thread` for `t3-thread` (nothing for `t3`, so that skill asks its mode question). `$loopai-t3` asks nothing more unless its Mode 1 gate fails for `--mode terminal`, when it asks the mode naming the failed condition. "Choose launcher and flags" asks the launcher question below.

**The launcher question** is the first question when the last launch is not replayable, and the second one after "Choose launcher and flags". Ask how to proceed as a numbered list, always in this order: run it in Orca now, run it in T3 Code now (each only when available), start implementing here from task 1, or stop. Picking Orca or T3 Code first chooses the flags and then the close-out as described under "Choosing the flags" and "Choosing the close-out". Picking T3 Code then invokes `$loopai-t3` with the plan and the resulting string; it then asks only its mode question (a terminal tab in this thread or a new loopai thread that shows Working), never the flags again. "(Recommended)" goes to the choice for `LAST_LAUNCHER` (the launcher of the newest replayable history line, the three T3 tags all meaning T3 Code) when that launcher is available; otherwise, including when `LAST_LAUNCHER` is empty, it goes to the first launcher offered. Without Orca or T3 Code, offer the plain `loopai <plan>` run instead.

**Choosing the flags** (after the user picks Orca or T3 Code; `<launcher>` below is "Orca" or "T3 Code"):
- `HISTORY` empty and `FLAGS` non-empty: do not ask; use exactly the `FLAGS` reported above.
- `HISTORY` non-empty: ask "Which loopai flags should the <launcher> run use?" as a numbered list: one choice per `HISTORY` entry labelled by its flags, newest first and the newest marked "(Recommended)"; then, when `FLAGS` is non-empty and not already among them, "From .loopai/config: <FLAGS>"; then "No flags (models and reviewers from .loopai/config and loopai defaults)" and "Cancel".
- `HISTORY` and `FLAGS` both empty: ask "Which loopai flags should the <launcher> run use? Type them, e.g. `--task-model codex:gpt-5.6-sol:high --review-model claude:opus:high --external-reviewers claude:opus:high,codex:gpt-6.2-astra:high,claude:fable:high`" with the numbered choices "No flags (loopai defaults: Claude for every phase)" and "Cancel".
- A picked history or config choice is used exactly as listed, without the "From .loopai/config: " prefix or the "(Recommended)" suffix. "No flags" is the empty string. "Cancel" stops without launching. Typing flags instead of a number is the manual-entry path: accept only `--task-model SPEC`, `--review-model SPEC`, `--external-reviewers LIST` with values matching `^[A-Za-z0-9._:,+-]+$`, where each `SPEC` starts with `claude` or `codex` (`provider[:model[:effort]]`), and `--finalize MODE` with `MODE` one of `none`, `sync`, `pr`, `merge`; on any other token repeat the question naming it verbatim.
- The chosen string, possibly empty, then goes through "Choosing the close-out".

**Choosing the close-out** (after the flags are chosen, on every Orca or T3 Code launch except "Run as last time"): the finalize mode is what loopai does with the plan branch after a successful run.
- `DEFAULT_FINALIZE` is the `--finalize` value in the chosen flags; without one, `FINALIZE_CFG`; without that, `none`, loopai's own default.
- Ask "What should loopai do with the plan branch after a successful run?" as a numbered list with the four choices below, always in this order, "(Recommended)" on the one for `DEFAULT_FINALIZE`:
  1. "Open a pull request" (`pr`): merge the base branch into the plan branch, validate, push, and open a pull request whose body is the completion report.
  2. "Open a pull request and merge it" (`merge`): the same, then merge the pull request on GitHub once its checks pass.
  3. "Only sync with the base branch" (`sync`): merge the base branch into the plan branch and validate; nothing is pushed.
  4. "Leave the branch as it is" (`none`): close it out later with `$loopai-merge`.
- `pr` and `merge` need the `gh` CLI and a GitHub `origin`. A close-out that cannot finish never fails the run; loopai reports it as `finalize incomplete`.
- Typing one of the four mode names instead of a number picks that mode; on anything else repeat the question naming it verbatim.
- Remove any `--finalize MODE` pair from the chosen flags and append `--finalize <mode>` for the answer, `none` included: an explicit `none` overrides a `finalize` config key, and loopai records the flag in the launch history, so "Run as last time" replays this answer.
- Pass the resulting string to `$loopai-orca`/`$loopai-t3` exactly. The flag and close-out choices are made here, so those skills must not ask again.

## Key Principles

- One question per message; multiple choice beats open-ended.
- YAGNI ruthlessly - cut features, abstractions, and extensibility the success criteria do not need.
- Have an opinion: lead with a recommendation and its reasoning, then let the user decide.
- When code would repeat, ask whether the user prefers duplication (simpler, uncoupled) or abstraction (DRY, more indirection) rather than deciding silently.
