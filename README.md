# loopai

Autonomous implementation-plan execution with Claude Code or OpenAI Codex.

loopai is a local CLI for running structured engineering plans from the root of a Git repository. Each task runs in a fresh agent session, validation is performed between tasks, and completed work can pass through internal and cross-provider review phases. The result is committed work with a persistent progress log, without requiring an IDE plugin or hosted service.

This repository is a personal fork. The loopai CLI is installed by building
from source; no packaged CLI releases are published here. Optional Claude Code
workflows are distributed through this repository's plugin marketplace.

## Features

- Executes Markdown plans one task at a time with automatic retries
- Executes comma-separated plan chains sequentially on stacked branches
- Creates plans interactively with `--plan`
- Runs each phase on Claude Code or Codex, chosen per phase by a `provider[:model[:effort]]` spec
- Runs configurable internal and external review phases
- Adds project-specific review agents, drafted for the repository by `--gen-agents`
- Creates a branch automatically and optionally uses isolated Git worktrees
- Commits after completed tasks and review fixes
- Writes a durable completion report with scope, risk, migrations, plan drift, backlog, and review outcomes
- Files out-of-scope findings to a committed backlog instead of fixing or dropping them
- Records accepted, rejected, and deferred plan-critique points in the plan's Decision Log
- Streams timestamped progress to `.loopai/progress/`
- Serves a real-time web dashboard with `--serve`
- Reports live and persistent completion status to the cmux sidebar when available
- Optionally hands a run off to its own cmux workspace with `--cmux-workspace[=always|auto]`
- Reports working, waiting, and completion state through Orca terminal titles with `--orca`
- Runs a plan as a detached process with `--detach` that survives its terminal, agent, and T3 Code,
  then follows, lists, and stops it with `--attach`, `--runs`, and `--stop`
- Lets a host process that spawns loopai follow a foreground run and read its result and per-session
  token usage through `--journal-dir` (see [docs/host-integration.md](docs/host-integration.md))
- Shows a detached run in T3 Code, either as a terminal tab and title prefix in the current thread or
  as a loopai thread that shows Working for the whole run, through the `loopai-acp` provider (see
  [docs/t3-code.md](docs/t3-code.md))
- Sends optional Telegram, email, Slack, webhook, or custom-script notifications

## Requirements

- Go 1.26 or newer to build loopai
- Git, or a Git-compatible `vcs_command` wrapper
- The CLI of every provider your model specs name (each is checked at startup):
  - Claude Code CLI for `claude:` specs, including the default `task_model = claude:opus:high`
  - Codex CLI 0.130.0 or newer for `codex:` specs
- Optional: the other provider's CLI for automatic cross-provider review
- Optional: `fzf` for interactive selection; a numbered fallback is built in
- Optional for `--pr` and `finalize = pr|merge`: authenticated GitHub CLI
  (`gh auth login`) and a GitHub repository remote named `origin`; `finalize = sync` needs only a
  fetchable `origin`
- Bash for `make install`, and `jq` for its Claude Code plugin steps (skipped with a warning
  without it)
- Development: Bash and `jq` for the full test suite, including plugin manifest
  validation and provider-wrapper tests
- Optional for development: `golangci-lint`

loopai must be run from the repository root. A custom `vcs_command` must accept
the same arguments as Git and return compatible output, including for
`rev-parse --show-toplevel`.

## Installation

Clone the repository and install every channel from the checkout with one command:

```bash
git clone https://github.com/echeg/loopai
cd loopai
make install
```

`make install` runs `scripts/install.sh`, which prints one `✓` (done) or `!` (needs your attention)
line per step:

1. `make build`; a failed build stops before anything is installed.
2. Installs `loopai` and the `loopai-acp` launcher into `${LOOPAI_BIN_DIR:-~/.local/bin}`.
3. When `claude` is on `PATH`: `claude plugin marketplace update loopai`, then `claude plugin update`
   for every installed plugin from that marketplace. If `loopai@loopai` is not installed it prints
   the `claude plugin install loopai@loopai` command instead of running it. On a fresh machine the
   marketplace does not exist yet, so the update warns and names `claude plugin marketplace add`
   (see [Claude Code plugin](#claude-code-plugin)).
4. When `${CODEX_HOME:-~/.codex}` exists: reinstalls the Codex skills (see
   [Codex CLI skills](#codex-cli-skills)); otherwise the step is skipped.
5. Verifies that the installed binary answers `loopai --skill-contract` with the number the skills
   expect, that the installed plugin version matches the checkout, and that `loopai` on `PATH` is the
   binary it just installed.
6. Warns about standalone `~/.claude/skills/loopai*` copies, which duplicate the plugin and never
   receive its updates, and prints the `rm -rf` command for each. It never deletes them, since they may
   hold your own edits.
7. Reminds you that open Claude Code sessions need `/reload-plugins` or a restart and open Codex
   sessions need a restart.

Only a failed build, a failed binary install, and a skill contract mismatch (including a checkout
whose `skillContract` cannot be read) exit non-zero; a missing
`claude` or Codex home is a warning. Ensure the bin directory is in `PATH`, then verify:

```bash
loopai --version
```

To update later, run `/loopai:loopai-update` in Claude Code (`$loopai-update` in Codex). It locates
the checkout (`$LOOPAI_SRC`, else the `loopai` marketplace's directory source), offers
`git pull --ff-only` only when upstream is ahead, runs `make install`, and then merges updated
defaults into your customized prompts and agents. It never pulls without asking.

Every skill begins by comparing `loopai --skill-contract` with the contract number it was written
for. When they differ, the skill tells you which side is older and to run `/loopai:loopai-update`,
then continues; a binary too old to know the flag reads as contract `0`.

`make build` alone refreshes `.bin/loopai` and `.bin/loopai-acp`, the launcher you register as the
loopai provider in T3 Code, without installing anything. On Windows the launcher is written only as
`.bin/loopai-acp.exe`, and loopai also gets a `.bin/loopai.exe` copy. The launcher prefers a `loopai`
in its own directory (`loopai.exe` on Windows), then `PATH`; `LOOPAI_ACP_LOOPAI` overrides both. See
[docs/t3-code.md](docs/t3-code.md).

### Shell completions

The source tree includes completions for Bash, Zsh, and Fish:

```bash
# Bash: add this to ~/.bashrc
source /path/to/loopai/completions/loopai.bash

# Zsh: add this to ~/.zshrc
source /path/to/loopai/completions/loopai.zsh

# Fish
install -d ~/.config/fish/completions
install -m 0644 completions/loopai.fish ~/.config/fish/completions/loopai.fish
```

### Claude Code plugin

Add this repository as a Claude Code marketplace and install its plugin:

```bash
claude plugin marketplace add echeg/loopai
claude plugin install loopai@loopai
```

To let `make install` and `/loopai:loopai-update` serve the plugin from your checkout, add the
marketplace from its local path instead (`claude plugin marketplace add /path/to/loopai`). With the
GitHub source the plugin follows the published repository: `make install` warns when its version
differs from the checkout, and `loopai-update` needs `LOOPAI_SRC` or asks where the checkout is.

The plugin provides eleven skills:

- `loopai:loopai` launches loopai, monitors progress, and resumes active runs
- `loopai:loopai-merge` reads and narrates a completion report, previews merge
  conflicts, and asks before merging the plan or opening a pull request
- `loopai:loopai-orca` launches a plan inside an Orca-managed worktree and
  terminal tab with `--orca`, so the run appears as an Orca card with live status;
  it forwards `--task-model`, `--review-model`, `--external-reviewers`, and `--finalize`
  when given
- `loopai:loopai-t3` starts a plan from a T3 Code thread as a detached run, shown either in a
  terminal tab of that thread with a status title prefix such as `[task 3/7]` or in a new loopai thread that shows
  Working until the run ends. It forwards the same four flags
- `loopai:loopai-plan` creates an executable implementation plan
- `loopai:loopai-brainstorm` designs a feature interactively, then hands the
  approved design to `loopai:loopai-plan`
- `loopai:loopai-brainstorm-v2` does the same with fewer questions: it asks only
  about direction, decides implementation forks from the code, and has
  `loopai:loopai-plan` run a grill round before offering to launch
- `loopai:loopai-adopt` converts an existing specification or issue into a plan
- `loopai:loopai-update` updates the installation through `make install`, then merges updated
  embedded defaults into local customizations
- `loopai:loopai-grill` critiques an existing plan with Claude and Codex, applying the
  findings the repository decides and asking only about forks, or
  runs a plan-off that compares and synthesizes competing plans;
  `loopai:loopai-plan` offers a grill round before you choose how to run a new plan
- `loopai:loopai-retro` reviews run artifacts and ranks evidence-backed improvements;
  it files only backlog entries you select

In Claude Code and Codex alike, `loopai-t3` asks how T3 Code should show the run. A terminal in
this thread follows the run while the conversation stays free, with a title prefix such as
`[task 3/7]` that keeps the thread's name; it needs a `full-access` thread outside an agent
sandbox. A new loopai thread shows Working for the whole run and ends with the report summary, after
which you switch its model to Claude or Codex to discuss the result. See
[Mode 1](docs/t3-code.md#mode-1-a-terminal-in-this-thread) and
[Mode 2](docs/t3-code.md#mode-2-a-loopai-thread-that-shows-working).

Use `/loopai:loopai-merge <plan>` after a successful run to have Claude narrate the report in the
conversation language, predict merge conflicts read-only with `git merge-tree` and describe each
conflicting file and what both sides changed, then ask whether to merge, open a pull request, or
cancel. With conflicts the merge option becomes "resolve and merge": the skill merges the base into
the plan branch inside that branch's checkout, resolves the conflicted files there, runs the plan's
validation commands, commits, and only then delegates close-out to `loopai --merge`, which finds a
clean merge and performs its usual cleanup. It never merges the plan branch into the base by hand.

Every plan-executing launch (full and tasks-only runs, a `--plan` session that continues into
execution, and every attempt of a detached run) records its effective `--task-model`, `--review-model`, and
`--external-reviewers` flags, a `--finalize` mode given as a flag, and its launcher (`orca`, `t3-terminal`, `t3-thread`, or `cli`) in
`~/.config/loopai/launch-history` (or under `LOOPAI_CONFIG_DIR`). The file keeps the ten newest
distinct flag combinations, holds flag strings only, and recording never fails or changes a run.
`loopai:loopai-plan`, `loopai:loopai-orca`, and `loopai:loopai-t3` offer the newest three
combinations as ready-made choices, so a model typed once becomes an option on the next launch.
`loopai:loopai-plan` opens its launch question with "Run as last time", which names the launcher,
the T3 Code mode, and the flags of your most recent Orca or T3 Code launch and starts it without
further questions; "Choose launcher and flags" leads to the full choice (Orca, T3 Code, implement
here), where the launcher of that last launch is recommended. Every Orca or T3 Code launch that is not
a replay also asks what to do with the plan branch after a successful run (open a pull request, open
and merge it, only sync with the base, or leave the branch) and passes the answer as `--finalize`,
so "Run as last time" repeats it; see [Finalize](#finalize). A plain terminal (`cli`) run does not
change either. The launcher comes from the run's effective `orca` setting, so `orca = true` in
config records a terminal run as `orca`, while a detached run records `t3-terminal` when started
from a terminal tab in an existing T3 Code thread, `t3-thread` when a loopai thread of its own
started it, and `cli` otherwise; a bare `t3` written by an older loopai build is still replayed,
with `loopai:loopai-t3` asking the mode. A review chain is recorded only when set explicitly, as typed, since an
automatic reviewer is selected again the same way; an explicitly empty chain and a chain with a
`custom` reviewer are not recorded, because the flag cannot replay them. `--config-dir` moves where
loopai writes the history, but the skills read only `LOOPAI_CONFIG_DIR` or `~/.config/loopai`.
Delete the file to clear the history.

Invoke `/loopai:loopai-retro [plan stem | progress log path | --last N]` manually for a
retrospective (default: the five newest progress logs). It reads bounded log excerpts,
completion reports, backlog entries, and repository steering and check definitions, then ranks
improvements with `path:line` evidence. Analysis is read-only; selected `docs/backlog/` entries
are its only writes. It never applies the proposed prompt, agent, config, or steering changes.

Use the namespaced plugin command to review the newest active plan, review a
specific plan, or generate a competing-plan comparison:

```text
/loopai:loopai-grill
/loopai:loopai-grill docs/plans/example.md
/loopai:loopai-grill compare "add a small feature"
/loopai:loopai-grill compare docs/plans/example.md
```

With no path, the skill proposes the newest active plan for confirmation. Grill
mode applies only the verified findings you select, and records the round in the
plan's [Decision Log](#decision-log) — what it accepted, what you rejected, and
what you simply did not select — so a later round does not re-raise a rejected
point without new evidence. A round where you select nothing leaves the plan
untouched. If Codex is unavailable or
fails, it reports that and continues with Claude critics. Compare mode requires
Codex, never edits a source plan, and creates one new plan without overwriting
an existing path. Both modes reject completed plans, symlinked plans or plan
directories, and anything under `.loopai/`; plan-consuming Claude calls run
with read-only tools against an equivalent sanitized snapshot to Codex.
Active-plan edits fail if the reviewed file identity or content
changes, and no-clobber publication preserves concurrent writers. Successful
edits report and retain the displaced plan under a Git-private, non-stageable
recovery path so a late write through a previously opened descriptor remains
recoverable. The skill requires a POSIX environment (Linux, macOS, or Windows
via WSL), Python 3, and Git for descriptor-anchored Claude and Codex snapshots
that exclude ignored files, hard-linked files, every symlink path, and case
aliases of private directories, reject individual files over 64 MiB and
snapshots over 512 MiB, and reject in-worktree alternate Git directories.
Active plans and generated drafts are limited to 8 MiB. Standalone
skill copies use `/loopai-grill` instead of the namespaced plugin command.

The CLI remains the execution engine. The plugin adds Claude Code workflows
for planning and operating it. Refresh the marketplace and plugin when a new
version is published, then restart Claude Code to apply the update:

```bash
claude plugin marketplace update loopai
claude plugin update loopai@loopai
```

To remove the workflows:

```bash
claude plugin uninstall loopai@loopai
claude plugin marketplace remove loopai
```

### Codex image generation plugin

The same marketplace carries a second, independent plugin. It lets Claude Code
generate and edit raster images through the local Codex CLI: Codex's built-in
`image_gen` tool runs on your ChatGPT plan, so no image API key is needed.

```bash
claude plugin install codex-imagegen@loopai
```

It provides one skill, `codex-imagegen:generating-images-with-codex`, with
`scripts/codex_image.py`. The script runs `codex exec` in a throwaway directory
outside the repository, makes exactly one `image_gen` call with the prompt file
verbatim, copies the result to `--out` without overwriting, and writes
`<out>.json` with the prompt, references, Codex session, and profile. It exits with code
3 on the plan usage limit (HTTP 429). When the default provider hides `image_gen`, it
can run a Codex profile instead (`--profile`, `CODEX_IMAGEGEN_PROFILE`, or `profile` in
`$CODEX_HOME/codex-imagegen.json`, which may also name a credential helper); the skill
describes the setup. The skill lets Claude spend up to 10
`image_gen` calls per batch without asking and tells it to follow a project's
own image pipeline or art guide when one exists. It needs a signed-in Codex CLI
(`codex login`) and Python 3.

To install standalone skill copies instead:

```bash
install -d ~/.claude/skills
cp -R assets/claude/skills/loopai* ~/.claude/skills/
```

This keeps each skill's bundled resources, including the safety helpers used by
`loopai-grill`. Standalone copies are not managed by Claude Code's plugin
updater, and `make install` and `/loopai:loopai-update` do not refresh them either: `make install`
warns about every copy and prints an `rm -rf` line for it, without deleting anything. After
pulling a newer repository version, rerun the copy command to refresh them; a copy older than the
binary reports a skill contract mismatch when it runs. If replacing older command-file copies, remove only the
`~/.claude/commands/loopai*.md` files that you previously installed.

### Codex CLI skills

Codex discovers skills from `${CODEX_HOME:-~/.codex}/skills` only, so there is no
marketplace to subscribe to and installation is a copy:

```bash
make install-codex-skills          # add --dry-run first to see what changes
```

`make install` runs this step too whenever the Codex home exists.

Ten skills are installed: `loopai`, `loopai-plan`, `loopai-adopt`,
`loopai-update`, `loopai-brainstorm`, `loopai-brainstorm-v2`, `loopai-orca`, `loopai-t3`, `loopai-merge`, and
`loopai-retro`. Invoke them as
`$loopai-plan` and so on. Re-run the command after pulling a newer repository
version; each skill directory is replaced wholesale, so a file dropped upstream
does not linger. Invoke `$loopai-retro [plan stem | progress log path | --last N]`
explicitly for the same read-only retrospective and selected-backlog filing workflow.
`$loopai-plan`, `$loopai-orca`, and `$loopai-t3` read the same `launch-history` file and offer the
newest flag combinations as a numbered list.

The installer also removes pre-rename `ralphex-plan`, `ralphex-run`,
`ralphex-adopt`, and `ralphex-update` skills, but only when they still have the
shape the old hand-install produced. One you edited or extended is reported and
left alone for you to remove yourself, and `--keep-legacy` skips the step
entirely.

`loopai-grill` is deliberately Claude-only. Its safety model is a read-only
Claude tool pin plus helper scripts addressed through `${CLAUDE_SKILL_DIR}`, and
Codex offers no equivalent way to confine a session to read-only repository
tools.

The Codex skills live in `assets/codex/skills/` and are written by hand rather
than generated from `assets/claude/skills/`. The two hosts expose different
tools: Claude Code has `AskUserQuestion`, `Task` subagents, and named file
tools, while Codex has none of them, and `spawn_agent` works inside loopai's own
Codex runs only because `pkg/executor/codex.go` registers that agent through
`-c` overrides. A mechanically converted skill would stall at its first
interactive step. `make check-codex-skills` keeps the two inventories aligned
and rejects a Claude-only construct that reaches the Codex tree by copy-paste.

When migrating from umputun's upstream plugin, remove its plugin and marketplace
after installing this one:

```bash
claude plugin uninstall ralphex
claude plugin marketplace remove ralphex
```

Superpowers can remain installed for debugging, TDD, code review, and its other
orthogonal workflows. `loopai-brainstorm` replaces only its brainstorming-to-
plan-writing path: it sends approved decisions directly to `loopai-plan` and
does not create a separate spec. For projects shared with teammates who keep
Superpowers, add a directive like this to the project's `CLAUDE.md`:

```text
Create implementation plans with loopai:loopai-brainstorm and
loopai:loopai-plan. Do not use superpowers:writing-plans to create plan files.
```

### Migrating from upstream ralphex

loopai intentionally performs no automatic migration and never reads
`~/.config/ralphex/` or project-local `.ralphex/` data. To migrate selected
settings, copy them explicitly and inspect the result:

```bash
install -d ~/.config/loopai .loopai
cp -R ~/.config/ralphex/. ~/.config/loopai/
cp .ralphex/config .loopai/config
# copy .ralphex/prompts/ and .ralphex/agents/ too, if customized
cmux clear-status ralphex
```

A copied config that still sets `executor`, `codex_model`, `codex_reasoning_effort`,
`external_review_tool`, `external_review_model`, or `finalize_enabled`, or a `plan_model`/`task_model`/`review_model`
without a provider prefix, stops loopai at startup; the error names the rewrite, and the
removed-spellings table under [Executors and reviews](#executors-and-reviews) lists them all.

The executable is now `loopai`. Replace `RALPHEX_CONFIG_DIR` with
`LOOPAI_CONFIG_DIR` and `RALPHEX_WEB_HOST` with `LOOPAI_WEB_HOST`. Remove an old
`ralphex` binary separately after verifying the new installation. Legacy
`.ralphex/progress/` logs remain on disk but are not discovered by loopai’s
project-root dashboard scan.

This fork also removes the upstream Docker/Bedrock path, built-in Mercurial
adapter, packaged releases (Homebrew, deb, rpm, and release binaries), and
hosted documentation site. Source builds and this repository's Claude Code
plugin marketplace are the supported distribution paths.

## Quick start

Create `docs/plans/my-feature.md`:

```markdown
# Plan: My feature

## Overview

Describe the intended outcome.

## Validation Commands

- `go test ./...`
- `golangci-lint run`

### Task 1: Implement the feature

- [ ] Add the implementation
- [ ] Add or update tests
- [ ] Run validation
```

Validation timing recognizes the exact, case-sensitive H2 heading `## Validation Commands`.
Commands must be plain, non-checkbox Markdown list items before the next heading. Checkbox items,
prose, and fenced examples are ignored. Optional surrounding backticks are stripped and whitespace
is normalized before matching.

Run it:

```bash
loopai docs/plans/my-feature.md
```

loopai creates or selects a feature branch, executes each incomplete task, commits successful iterations, runs the configured reviews, and writes progress under `.loopai/progress/`.

## Common commands

```bash
# choose a plan interactively
loopai

# execute a specific plan
loopai docs/plans/feature.md

# create a plan interactively, then optionally execute it
loopai --plan "add a health-check endpoint"

# execute tasks without review phases
loopai --tasks-only docs/plans/feature.md

# review existing branch changes without executing tasks; review-only modes use the current
# checkout and fail with "nothing to review" when base...HEAD has no committed changes
loopai --review

# begin at the external-review phase
loopai --external-only

# use Codex for planning, tasks, fixes, and internal reviews
loopai --task-model codex:gpt-6.2-astra:medium docs/plans/feature.md

# write code with Codex, review and fix with Claude
loopai --task-model codex:gpt-6.2-astra:medium --review-model claude:opus:high docs/plans/feature.md

# let Codex also discover project-level CLAUDE.md
loopai --task-model codex --pass-claude-md docs/plans/feature.md

# append extra arguments to every codex invocation
loopai --task-model codex '--codex-args=-c service_tier="default"' docs/plans/feature.md

# execute in an isolated worktree
loopai --worktree docs/plans/feature.md

# execute dependent plans sequentially on stacked branches
loopai --worktree docs/plans/schema.md,docs/plans/api.md,docs/plans/ui.md

# hand the run off to its own cmux workspace, so it gets its own sidebar card
loopai --cmux-workspace --worktree docs/plans/feature.md

# stay in a free cmux workspace; hand off only when another loopai run is active there
loopai --cmux-workspace=auto --worktree docs/plans/feature.md

# commit local changes, then execute from a new isolated worktree
loopai --worktree --commit docs/plans/feature.md

# after review, merge origin/<base> into the branch, open a PR, and merge it once its checks pass
loopai --worktree --finalize=merge docs/plans/feature.md

# continue an interrupted isolated worktree by rerunning the same command
loopai --worktree docs/plans/feature.md

# generate project-specific review agents into .loopai/agents/
loopai --gen-agents

# initialize project-local configuration
loopai --init

# restore global defaults interactively
loopai --reset

# inspect embedded defaults without changing active configuration
loopai --dump-defaults /tmp/loopai-defaults

# run with the live dashboard
loopai --serve docs/plans/feature.md

# run for a host process: write events.jsonl and outcome.json into a directory outside the checkout
loopai --journal-dir /tmp/loopai-run-42 docs/plans/feature.md
```

Use `loopai --help` for the complete flag list.

## Plan chains

Pass multiple plan paths as one comma-separated positional argument when later plans depend
on earlier work:

```bash
loopai --worktree docs/plans/schema.md,docs/plans/api.md,docs/plans/ui.md
```

loopai validates every file before starting, then runs each plan through the complete normal
pipeline in order. Each plan gets its own branch, archived plan, and progress log. The second
branch starts from the immutable completed tip of the first branch, the third starts from the
second, and so on, whether worktree isolation is enabled or not. Consequently, the last branch
contains the complete chain. A failure or user abort stops the chain before the next plan starts;
branches and artifacts from plans that already completed are retained. Full and `--tasks-only`
runs support chains; review-only modes do not because they intentionally create no feature branch.
Rerun the same comma-separated command after an interruption: a checkpoint under
`.loopai/progress/` skips the verified completed prefix and resumes from its saved immutable tip.

Entries are trimmed, so a quoted value may contain spaces around commas. Empty entries, aliases
to the same file, and plans that derive the same branch name are rejected. `--branch`, `--serve`,
interactive `--plan`, `--review`, and `--external-only` cannot be combined with a chain. Without `--commit`, uncommitted plan files may be the only source-checkout changes; they are
captured together on the first chain branch. With `--worktree --commit`, the source-checkout
auto-commit applies only to the first plan. After every worktree-chain member succeeds, unchanged
dirty tracked inputs are restored to the source `HEAD` and unchanged untracked inputs are removed,
so the primary checkout is clean for `--merge`; a source plan edited concurrently is left untouched
and reported instead of being overwritten.

Without worktree isolation, loopai switches the current checkout through each plan branch and
finishes on the last branch. Each completed plan must leave the checkout clean before the next
branch is created; otherwise the chain stops with the earlier completed branches retained.

To land the complete result, merge the last plan's branch. A successful worktree run removes its
temporary worktree, so run `loopai --merge ui` (naming the final branch or plan) from the primary
checkout or another registered worktree. A non-worktree chain finishes on the final branch and
can use bare `loopai --merge`. Earlier branches may be kept for review or merged separately, but
they do not need to be merged first because their commits are ancestors of the last branch.

## Execution pipeline

The full pipeline has four phases:

1. Task execution finds the first incomplete `### Task N:` or `### Iteration N:` section, runs the `task_model` provider, validates the result, marks the task complete, and commits it.
2. First review launches the review agents in parallel through the `review_model` provider: five built-in agents plus any project-specific agents the executor selects (see [Review agents](#review-agents)).
3. External review runs the configured reviewer or reviewer chain for findings. The `review_model` provider evaluates findings and owns all fixes.
4. Second review checks the final changes for critical or major regressions.

With `review_cadence = task`, step 3's reviewer chain also runs after every completed task, scoped
to that task's changes (see [Executors and reviews](#executors-and-reviews)).

An optional finalize step closes out the plan branch after review (see [Finalize](#finalize)). It is
off by default. When `report_enabled = true` (the default), a best-effort report phase runs
immediately afterwards in full and review-only pipelines. Tasks-only runs skip both.

### Finalize

`finalize` (or `--finalize=<mode>` for one run) chooses how a successful run closes out its plan
branch. Each mode includes the previous one:

| Mode | What it does |
|---|---|
| `none` (default) | nothing |
| `sync` | fetch `origin/<base>`, merge it into the plan branch, and run the plan's validation commands |
| `pr` | `sync`, then push the branch and open a GitHub pull request, as `--pr` does |
| `merge` | `pr`, then wait for the PR checks and merge the PR on GitHub |

`--skip-finalize` forces `none` for one run and wins over both `--finalize` and the config key.
An empty `finalize =` leaves the key unset, so an inherited global mode still applies; write
`finalize = none` to turn it off for a project. The former boolean `finalize_enabled` was removed and fails at startup; write
`finalize = sync|pr|merge` instead.

The base is the branch `--base-ref` names, as a local branch or an `origin/<branch>`
remote-tracking branch, otherwise `default_branch` or the detected `main`/`master`; a commit-hash
`--base-ref` is a diff base only. The sync always merges, never rebases and never force-pushes, so review
checkpoints stay valid and a rerun is safe:

1. loopai requires a clean tree with no merge, rebase, or other Git operation in progress,
   and a checkout that is not the base branch itself, fetches `origin/<base>`, and runs
   `git merge --no-commit`. An operation already in progress is left as found, and the plan is
   left in place (`plan archive incomplete`) so its archive is not staged into it.
2. Already up to date: the `review_model` provider runs the plan's `## Validation Commands`.
   A clean merge is committed by loopai first, then validated the same way. A plan without that
   section falls back to the project's test command when CLAUDE.md, AGENTS.md, or the plan names
   one, and is otherwise accepted unvalidated.
3. Conflicts are left in place for the `review_model` provider, which resolves only the
   conflicted files, and only when the resolution is clear-cut, runs the validation commands, and
   commits the merge. A conflict that needs a product or design decision is a stop, not a guess.
4. loopai accepts the result only when the session signals success, the tree is clean, the checkout
   is still on the branch the sync started on, HEAD is a single merge commit of the pre-merge HEAD
   and the fetched base, and no file outside the conflicted set differs from the merge's own result.
   Anything else, including validation failing after a clean merge, aborts the merge or restores the
   pre-merge HEAD and stops before the pull request. Restoring keeps any uncommitted edits the
   session made, and the stop reason says so; under `--worktree` they are discarded when the
   worktree is removed. When even the restore fails, for example because the session switched
   branches, the stop reason ends in `restore failed: ...` and the plan is left in place
   (`plan archive incomplete`) rather than committing its archive into that checkout. Finalize never
   tries to fix code that base changes broke.

A `finalize.txt` customized in `.loopai/prompts/` or `~/.config/loopai/prompts/` before finalize
modes existed still describes the old rebase step and never asks for
`<<<RALPHEX:FINALIZE_DONE>>>`, so every sync stops as `finalize incomplete`; loopai warns once per
run. Refresh it from `loopai --dump-defaults` or with `/loopai-update`.

Under `pr` and `merge`, the pull request is opened after the plan is archived, using the same push,
origin, and title/body rules as `--pr`. Without `--worktree`, including Orca-managed checkouts, for
plan chains, and for a detached run (`--detach`, which both T3 Code modes start), the archive commit
and report sidecar are on the plan branch and part of the PR. A single-plan `--worktree` run without
`--detach` archives in the source checkout instead, so the PR carries the plan under `docs/plans/`
with its ticked checkboxes and the archive commit stays local. Finalize
passes the completion report in memory to build the PR body even when its sidecar is absent
from the pushed branch; it uses the report-backed layout described under [Completion and close-out](#completion-and-close-out). Its diff statistics are
measured against `origin/<base>`, so base changes on the branch do not count as the run's work. After
any successful sync the completion summary and report do the same, unless `--base-ref` is a commit
hash, which stays their diff base. `merge` waits for the checks with `gh pr checks --watch` for at
most `finalize_checks_timeout` (default `30m`); a fresh PR that reports no checks is asked again for
a minute and then treated as having none, leaving branch protection to the merge itself. It then
runs `gh pr merge --<finalize_merge_method>` (`merge`, `squash`, or `rebase`; default `merge`)
pinned to the pushed commit, so GitHub refuses the merge when the PR head moved, and reads the PR
state back: a base protected by a merge queue only enqueues the PR, which is reported as
`finalize incomplete` rather than `PR merged`. It deletes no branch and never touches the local base
branch.

A finalize stop never fails the run, because the plan's work succeeded. The reason is printed as
the last summary line (`finalize incomplete: <reason>`) and appears in the notification and in the
cmux and Orca final status (`done · finalize incomplete`); a successful finalize prints
`finalize: merged origin/master (3 files resolved)`, `PR: <url>`, and `PR merged` instead, and the
status reads `done · synced`, `done · PR opened`, or `done · PR merged`. After `sync`, or a finalize
that stopped before a `PR: <url>` line, close out by hand with `/loopai-merge` or `--merge`/`--pr`.
When a `PR: <url>` line precedes `finalize incomplete` (checks failed or timed out, or the merge was
refused or only queued), the pull request stays open: fix or merge it on GitHub, since `--pr` cannot
open a second one. A `--worktree` checkout is removed as on
any successful run, after the pull request steps; a worktree loopai did not create, such as a T3
Code-managed one, is never removed.

`--review` and `--external-only` review a branch they did not create, so `pr` and `merge` degrade to
`sync` there with a startup warning; `--tasks-only` runs no finalize. In a plan chain only the last
plan syncs and opens the pull request, since every earlier branch is the next plan's start.

The report combines deterministic Go-collected facts with model assessments and uses these eleven
sections (the title and ten level-two headings): `# Report: <plan title>`, `Summary`, `Change scope`,
`Evidence`, `Risk`, `Merge danger`, `Migrations and operational steps`, `Plan deviation`, `Backlog`,
`External review`, and `Validation`. `Evidence` gives before/after proof from validation facts
and the diff, or `none` when unavailable. `Merge danger` states `Door: one-way | two-way` with
reasoning about whether a plain revert restores the previous state, and a one-word `Blast radius`. If the report model fails,
times out, returns a failed signal, or omits the report heading, loopai writes the same section
structure from deterministic facts and marks model-owned assessments as unavailable. The report
snapshots phase durations, measured validation totals, and its finish timestamp before model
assessment begins; report-generation and archival time are excluded.

During a full run that archives its plan, the report is written beside it as
`docs/plans/completed/<stem>.report.md`. The plan and report are committed together. For a
single-plan `--worktree` run, both are archived through the main-checkout Git service, so the
sidecar lands next to the plan in the main checkout rather than in the temporary execution
worktree. A detached run (`--detach`) archives both on its own branch instead and never commits into
the checkout it was launched from. Tasks-only runs generate no report, and review-only modes generate a report in their run
record but do not archive a plan or sidecar.

After each completed review stage, loopai writes a review checkpoint beside the progress log as
`.loopai/progress/<progress-log-stem>.review.json`. It records the internal review, each external
reviewer in chain order, and post-review. A stage is recorded only after its fixes are committed and
the working tree is clean; a dirty working tree also forces reviews to restart rather than trusting
the checkpoint. Finalize is intentionally not checkpointed: it runs once, and a rerun either merges
the base again or finds the branch already up to date. After an interruption, rerunning the same command skips recorded stages while each
stage's commit remains an ancestor of the current branch tip. Before task execution, the checkpoint
records the current HEAD so a task-phase commit invalidates it even if the process dies before the
task returns; changed code is therefore reviewed again. A successful run removes the checkpoint. `--review`
and `--external-only` reruns use the same checkpoint behavior.

Press Ctrl+\ during a task iteration to pause it, edit the plan, and retry the same task in a fresh session. During external review, Ctrl+\ terminates the entire reviewer chain and skips all remaining reviewers. This shortcut is not available on Windows.

## Review agents

A review agent is a plain-text file of review instructions. The first internal review always
launches the five built-in agents in parallel: quality, implementation, testing,
simplification, and documentation. These cover problems that apply to any codebase.

Projects can add their own agents for problem classes the built-in five miss — a migration
checker, a schema-compatibility reviewer, an accessibility pass. Drop a `.txt` file into
`.loopai/agents/` (project) or `~/.config/loopai/agents/` (all projects) and give it YAML
frontmatter with a one-line `description`:

```text
---
description: "check SQL migrations for irreversible or lock-heavy operations"
---

Review the changed migration files for:

1. Missing or incorrect down-migrations
2. Operations that take long-lived locks on large tables
...
```

The `description` is what makes the agent active. `review_first.txt` expands the
`{{agents:dynamic}}` variable into a catalog of every described agent, and the
`review_model` provider reads that catalog and launches the ones relevant to the current diff — typically
none to three — in the same parallel message as the built-in five. Selection is the model's
call based on your description, so write it as a precise statement of when the agent applies.
An agent with no description is never offered in the catalog; it runs only where a prompt
references it explicitly as `{{agent:name}}`.

The frontmatter is YAML, so quote the description. An unquoted value containing `: ` makes
the whole block unparsable, which looks exactly like having no frontmatter at all and leaves
the agent inactive; an unquoted ` #` is read as a YAML comment and silently truncates the
description at that point.

The catalog exists only where `review_first.txt` says `{{agents:dynamic}}`. If you have
customized that prompt, add the placeholder to your copy — a customized `review_first.txt`
without it disables every dynamic agent. The first review iteration logs a warning naming the
agents it dropped, but nothing else signals it. `loopai --dump-defaults <dir>` shows the
current default to compare against.

To get started, let loopai draft agents for the repository:

```bash
loopai --gen-agents
```

One executor session inspects the stack, layout, project instructions, and commit history and
writes 2-5 candidate agents into `.loopai/agents/`. It then lists every agent file in that
directory with its description, including ones that already existed. Nothing else changes:
review the files with `git diff`, edit or delete what does not fit, and commit the ones worth
keeping. Files that reuse a built-in agent name are reported with a warning, since they
replace that built-in agent. The listing reports each file as loopai will actually treat it:
a file with no description, unparsable frontmatter, or no prompt body is flagged instead of
being listed as an active agent. The session runs with `task_model` (`--task-model`); `plan_model`
does not apply. The flag is standalone and is rejected together with a plan file, another
standalone mode, or `--serve`/`--watch`.

Agent frontmatter also accepts `model` (`haiku`, `sonnet`, `opus`, or `fable` for that agent
alone) and `agent` (a named subagent type instead of the default `general-purpose`). Both are
optional. An unknown model value is reported as a warning and drops both execution overrides
for that agent; the `description` is kept, so the agent still runs from the catalog with
default settings. When `review_model` names codex, a single shared reviewer agent is used, so `model` and
`agent` are ignored there and logged as a warning — `description` still works.

## Plan format

Plans are Markdown files, normally stored in `docs/plans/`.

The `loopai-plan` and `loopai-adopt` skills commit each finished plan on the current
branch before offering execution, even when the run is postponed. `loopai-grill`
commits a newly synthesized plan or the selected revisions after publishing them.
Each commit includes only that output plan and preserves unrelated staged changes;
explicit requests to leave a plan uncommitted take precedence. Commit failures keep
the saved plan and are reported before any automatic launch. This lets several
prepared plans wait in the same checkout without blocking each other's runs.
Existing loose plans and edits made outside these skills still need to be committed
separately. The CLI's clean-checkout requirements remain unchanged.

- Task headings must be `### Task N:` or `### Iteration N:`.
- Work items use `- [ ]`; loopai changes completed items to `- [x]`.
- Put actionable checkboxes inside task sections.
- Include validation commands in the plan.
- Keep tasks small enough for one fresh agent context.

By default, a successfully completed plan moves to `docs/plans/completed/`. Set `move_plan_on_completion = false` when another workflow owns plan archival.

### Decision Log

A plan may carry an optional `## Decision Log` section recording how earlier critique
rounds were resolved:

```markdown
## Decision Log

- 2026-08-25 grill: **accepted** - split lock acquisition into prepare/commit (tasks 3-4 updated)
- 2026-08-25 grill: **accepted** - fixed the worktree lock path in task 2 - decided by grill: `pkg/git/lock.go:41` resolves it under the Git directory
- 2026-08-25 grill: **rejected** - "add retry around merge" - merge is already the backstop
- 2026-08-25 grill: **deferred** - "split the git package" - not selected this round
```

`accepted` records a fix you chose, or one the grill applied on its own because the
repository left only one reasonable fix, marked `decided by grill` with its evidence;
`rejected` records a fork you declined with a reason; `deferred` records a fork you declined
without one. Only a `rejected` entry stops a later round from raising the point again.

`loopai-grill` writes the section when it applies findings, and plan revision
after critique records accepted and rejected points there. Later critique rounds read it and
do not re-raise a rejected point without new evidence, so repeated rounds converge instead of
relitigating. The section never contains checkboxes: a checkbox outside a task section is not an
implementation step, but it makes the plan read as unfinished work and costs extra loop iterations.

## Backlog capture

Agents regularly notice real problems outside the current plan's scope. Instead of fixing them
as scope creep or dropping them, the running phase's provider files each one as a separate Markdown
file under `backlog_dir` (`docs/backlog/` by default):

```markdown
# Worktree lock left behind on SIGKILL

- found: 2026-08-25, plan: backlog-capture, phase: task
- severity: minor
- area: pkg/git/worktree.go

`prepareWorktree` (pkg/git/worktree.go:214) ... suggested fix direction ...
```

Backlog capture remains agent-owned through `{{BACKLOG_DIR}}` in prompts. Completion reporting
reads added entries under `backlog_dir` to collect their titles; startup does not create or validate
the directory. Where the entry gets committed depends on the path that files it, and the three
rules are not interchangeable:

- **Task and internal review** stage the entry and commit it in phase, with the fixes or on its
  own as `docs: add backlog entry`, so that when a worktree is in use it survives worktree removal
  and arrives on the default branch through `--merge`. An entry is always a new untracked file, so
  each of those prompts stages it explicitly before committing.
- **External-review evaluation** writes it inside the worktree, stages it, and leaves it
  uncommitted until the reviewer chain finishes: after the first round the external reviewer is
  shown only the uncommitted diff, so a mid-loop commit would hide the accumulated fixes. The
  final `fix: address ... review findings` commit picks the staged entry up.

  `--review` and `--external-only` create no branch and no worktree, so the review
  and evaluation prompts commit in your own checkout. An explicit `--worktree` is ignored in these
  modes with a warning. No capture path sweeps with `git add -A`:
  each stages only the files it created, modified, or deleted — or, for the evaluation prompts,
  which run as fresh sessions that authored none of the accumulated fixes, only the files this
  review loop produced across its iterations. Either way a dirty path that cannot be attributed is
  left unstaged, so unrelated work in progress stays out of loopai's commits. Only the entry-only `docs: add backlog entry` commit names the entry by
  pathspec and so leaves anything you already had staged alone; the `fix: address ... review
  findings` commits are ordinary commits of the index, so start these modes with a clean index if
  you have staged work you do not want committed. The task phase avoids the sweep for the same reason — without `--worktree`,
  loopai skips branch creation when you are already on a feature branch, and that path runs no
  clean-tree check.
- **Plan creation** runs in the source checkout before the branch and worktree exist, so it stages
  that one file and commits it there with `git commit -m "docs: add backlog entry" -- <entry>` — on
  whatever branch is checked out, normally `main` or `master`. An uncommitted entry would never
  reach the feature branch, and an untracked one blocks branch and worktree creation, which
  tolerate only the plan file itself. Because this is your own checkout rather than a loopai
  worktree, the commit names the entry explicitly, so anything you already had staged stays staged
  instead of being swept into it.

Filing is not a fix: an out-of-scope finding behaves like a dismissal in the completion-signal
logic, so an agent never keeps a review loop alive by claiming it fixed something. The write is
still a repository change, so a round that creates or updates an entry does reset external-review
stalemate detection (`review_patience`). Before creating an entry an agent lists the existing ones
and updates a matching entry rather than duplicating it.

Capture is instructed on four paths: task execution, internal review consolidation, evaluation
of external-review findings (external reviewers are read-only, so their out-of-scope findings are
filed by the `review_model` evaluator), and plan creation. Entries are plain Markdown, so
`/loopai:loopai-adopt docs/backlog/<entry>.md` turns one into a full plan. Nothing prunes the
directory, so delete or archive an entry once it has become a plan, or a later run may file it again.

Capture cannot be switched off with configuration: an empty `backlog_dir` falls back to
`docs/backlog`, the same way `plans_dir` does. To disable it, extract the prompts with
`loopai --dump-defaults`, remove the out-of-scope block from `task.txt`, `review_first.txt`,
`review_second.txt`, `codex.txt`, `external_claude_eval.txt`, `custom_eval.txt`, and
`make_plan.txt`, and install those copies in `.loopai/prompts/`.

## Completion and close-out

Inside cmux, an implementation or review run that reached execution leaves a persistent
status pill in the workspace: a green bolt with `done in <elapsed>` after success (followed by
the [finalize](#finalize) outcome, such as `· PR merged`, when finalize ran), or a
red warning icon with `failed` after an execution error. Startup/preflight failures and
plan-creation failures do not leave a pill. Canceling with `Ctrl+C` performs the usual
cleanup and leaves no completion pill. The next loopai run replaces an existing pill;
it can also be removed explicitly:

```bash
loopai --clear
```

Outside cmux, `--clear` is a successful no-op. With `finalize = pr` or `merge` a successful run
opens, and optionally merges, its own pull request (see [Finalize](#finalize)); the commands below
remain the manual path, and the one to use when finalize stopped before opening a pull request.
After a feature run completes,
loopai can inspect its report or perform either standalone close-out action from the repository root:

```bash
# Merge the current feature branch into main (or master when main does not exist).
loopai --merge

# Use an explicit base branch.
loopai --merge=release/13

# Push the current feature branch and open a GitHub pull request via gh.
loopai --pr
loopai --pr=release/13

# Print the completion report without changing the repository.
loopai --report

# Name the feature explicitly to close it out from the primary checkout.
loopai --merge dynamic-review-agents
loopai --merge 20260806-dynamic-review-agents
loopai --merge docs/plans/20260806-dynamic-review-agents.md
loopai --merge=release/13 dynamic-review-agents
loopai --pr dynamic-review-agents
loopai --report dynamic-review-agents
loopai --report docs/plans/completed/20260806-dynamic-review-agents.md
```

`--report [feature]` resolves the feature the same way as `--merge` and `--pr`, prints a `branch:`
line and the report body, and makes no repository changes. It prefers the sidecar on a live feature
branch and otherwise reads the working-tree copy; after the branch has been merged and removed, the
fallback prints `branch: (merged)`. A missing report means the run predates `report_enabled` or the
plan was archived without a sidecar.

`--merge` requires clean feature and base worktrees, including no untracked files. It
merges the current feature branch in the base worktree, safely removes a linked feature
worktree only when Git confirms its branch and cleanliness, then deletes the merged
branch. The worktree removal also deletes ignored files in that worktree, such as build
output or a local `.env`; preserve any local-only ignored files before running `--merge`.
`--pr` requires authenticated `gh` and a GitHub remote named `origin`; every effective
origin push URL must identify that same GitHub repository. It pushes committed branch
state, derives the title from the associated plan, builds a report-backed body when available,
and keeps the feature branch and worktree. Commit intended changes before
running `--pr`. Each command clears the completion pill only after it succeeds, so a
failed close-out remains visible.

For `--pr` and `finalize = pr|merge`, the report Summary replaces the plan overview. The body
then includes Evidence, Merge danger, Risk, Migrations and operational steps, and Plan deviation
in that order, omitting missing sections. External review and Validation appear in collapsed
`<details>` blocks; the existing `## Changes` diff statistics close the body. `--pr` looks for
the associated plan's `.report.md` sidecar on `refs/heads/<branch>` first, then in the working
tree. Finalize prefers its in-memory report before that lookup. A missing or unreadable report,
or one without Summary or with a facts-only Summary, keeps the legacy plan-overview and diff-statistics body; lookup errors
are warnings. If the body exceeds GitHub's 65,536-rune limit, loopai drops both `<details>`
blocks, then falls back to the legacy body if still oversized. Older reports and customized
`report.txt` prompts remain supported: absent sections are simply omitted.

Without an argument all three commands target the current branch; the mutating close-out commands
must run from the feature worktree or checkout. The optional positional argument names the feature
instead, so any of them can run from the primary checkout or from another registered worktree.
Like every close-out invocation it still has to start at the root of a checkout, not in a
subdirectory. It accepts a local branch name, a plan basename with or without `.md`, or a
plan path, and combines with an explicit base such as
`--merge=release/13 dynamic-review-agents`. loopai first looks for a branch of that exact
name, then for a plan file in the plans directory and its `completed/` subdirectory. For a
plan it uses the branch recorded for that plan under `.loopai/progress/`, so a run started
with `--branch` closes out the branch it actually created rather than the one the plan
filename implies; without such a record the branch is derived from the filename. Either
way that branch has to exist locally. The plan lookup uses
the `plans_dir` of the checkout you run from, so a plan that exists only inside the
unmerged feature worktree is not visible from the primary checkout; name the branch in that
case. When the named feature has no registered worktree, `--merge` merges and deletes the
branch without any worktree cleanup; with a worktree the usual cleanliness checks and safe
removal apply. Only the feature worktree and the worktree the merge runs in have to be
clean, so unrelated uncommitted work in an invoking checkout that is neither one does not
block the merge. The merge runs in the base worktree, or in the primary checkout when the
base branch is not checked out anywhere. One arrangement is still refused: when the feature
is checked out in the primary checkout while the base is checked out in a linked worktree,
the merge would have to run in the primary and cannot, so switch the primary off the feature
branch first. `--pr <feature>`
pushes and opens the pull request for a branch that is not checked out anywhere; its title
comes from the plan as seen from the invoking checkout, and its body uses the report lookup
and fallback above. When no plan is present there, the legacy fallback is a stats-only body. Naming the base branch as the feature
is an error, and so is a second positional argument: `--merge release/13 dynamic-review-agents`
is `--merge=release/13 dynamic-review-agents` with the `=` forgotten, which would otherwise
close out `release/13` itself. Apart from this argument, the close-out commands cannot be
combined with a plan file or execution options. On success `--merge` names the worktree it
removed, since with an explicit feature that directory is not the one you ran from.

## Executors and reviews

Every phase runs on the provider its model spec names. `plan_model`, `task_model`, and
`review_model` (and `--plan-model`, `--task-model`, `--review-model`) take
`provider[:model[:effort]]`, the same grammar as each `external_reviewers` entry:

| Spec | Governs | Unset means |
|---|---|---|
| `task_model` | task execution | `claude:opus:high` |
| `review_model` | internal review, external-findings evaluation, finalize, report | `task_model`, provider included |
| `plan_model` | interactive plan creation | `task_model`, provider included |

The provider is `claude` or `codex`. An empty model segment keeps the provider CLI's own
default, so `codex` alone uses `~/.codex/config.toml`, and `codex::medium` keeps that model
with an explicit effort. Efforts are `low`, `medium`, `high`, `xhigh`, and `max`; `max` is
Claude-only and Codex downgrades it with a warning.

Write with Codex and review with Claude:

```bash
loopai --task-model codex:gpt-6.2-astra:medium --review-model claude:opus:high docs/plans/feature.md
```

```ini
task_model = codex:gpt-6.2-astra:medium
review_model = claude:opus:high
```

The review provider reviews as a first-class writer, not as an external reviewer: it launches
the review agents in its own syntax (Task tool agents for Claude, `spawn_agent` for Codex),
evaluates external findings, and commits the fixes. The startup banner prints one line per
phase the mode runs, provider first, with Codex-only settings indented under the first Codex
phase:

```text
task:            codex gpt-6.2-astra:medium
  sandbox:       danger-full-access
review:          claude opus:high
external review: claude opus:xhigh (auto-selected)
```

The provider prefix is mandatory and nothing is inferred from a model name. A spec that starts
with a recognizable model name or with an effort fails at startup with the rewrite to use, and so
do an effort written where the model goes and a model that belongs to the other provider. Any
other unprefixed value fails as an unknown provider:

```text
error: --task-model / task_model "gpt-6.2-astra:medium" is missing a provider prefix; write "codex:gpt-6.2-astra:medium"
error: --task-model / task_model ":high" is missing a provider prefix; write "claude::high" or "codex::high"
error: --task-model / task_model value "codex:high" puts reasoning effort "high" in the model segment; write "codex::high" to keep the provider's default model
error: --task-model / task_model "codex:opus" names a claude model under the codex provider
```

With a wrapper `claude_command`, every unprefixed spec used to run through the wrapper whatever
its model, so the rewrite keeps it there: `gpt-5:high` becomes `claude:gpt-5:high`.

The mismatch check is skipped for a provider whose command is a custom wrapper
(`claude_command` or `codex_command`), so wrappers can define their own model names. Recognizable
models in external reviewer entries must still match their explicit provider: `codex:fable`
fails at startup. Unknown model names remain accepted. `custom` is valid only in
`external_reviewers`. Every distinct provider named by the phases the mode runs and by the
reviewer chain has its binary checked once at startup, each missing one with its own error.

The former provider switches fail at startup naming their replacement:

| Removed | Write instead |
|---|---|
| `--codex` | `--task-model codex:<model>[:effort]` |
| `executor = codex` | `task_model = codex:<model>[:effort]` |
| `--codex-only` | `--external-only` |
| `--external-review-tool X`, `external_review_tool = X` | `--external-reviewers X[:model[:effort]]`, `external_reviewers = ...`; for `none` an empty `external_reviewers =`, for `auto` leave it unset |
| `--external-review-model M`, `external_review_model = M` | the model segment of the matching `external_reviewers` entry |
| `codex_model`, `codex_reasoning_effort` | the model and effort segments of each codex spec |
| `task_model = gpt-6.2-astra:medium` | `task_model = codex:gpt-6.2-astra:medium` |
| `finalize_enabled = true` | `finalize = sync`, `pr`, or `merge` (see [Finalize](#finalize)) |

Removing `codex_model` and `codex_reasoning_effort` also removed their embedded defaults
(`gpt-5.5` at `xhigh`). A bare `codex` phase spec now uses the codex CLI's own defaults from
`~/.codex/config.toml`, while a Codex reviewer, the automatic one included, defaults to
`gpt-6.2-astra:high`; set `external_reviewers = codex:gpt-5.5:xhigh` to keep the former reviewer.

Codex invocations are composed by loopai and use additive `-c` overrides, so `~/.codex/config.toml`
settings remain available. `--codex-args`, or the `codex_args` config key, appends extra arguments
to every codex invocation loopai spawns — every phase whose spec names codex and every external
codex reviewer. Unlike `claude_args`, which *is* the claude command's argument list,
codex args are strictly additive and are appended after loopai's own options, so an explicit `-c`
value there overrides the matching override loopai sets. The motivating recipe keeps long autonomous runs off the
priority tier while interactive codex sessions keep `service_tier = "priority"`:

```bash
loopai --task-model codex '--codex-args=-c service_tier="default"' docs/plans/feature.md
```

```ini
codex_args = -c service_tier="default"
```

On Windows, external Codex reviewers default to the unelevated Windows sandbox:
loopai adds `-c windows.sandbox="unelevated"` while keeping `--sandbox read-only`.
This avoids requiring the elevated sandbox setup for the reviewer. To restore an existing
working elevated setup, add this to your loopai config:

```ini
codex_args = -c windows.sandbox="elevated"
```

User extras come last, so this overrides the Windows reviewer default. The default applies
only to external Codex reviewers on Windows; Codex phases and Linux/macOS invocations are
unchanged. As with all `codex_args`, your explicit override reaches every Codex invocation.
loopai does not modify `~/.codex/config.toml`.

On the command line the value must be attached with `=`, as above: a value that starts with `-`
is otherwise read as the next option, and loopai exits with `expected argument for flag
'--codex-args'`. Quote the whole `--codex-args=...` token so the shell keeps it together.

An explicit `--codex-args=` clears a value inherited from configuration. Without the flag or key,
codex invocations are unchanged. The wrapper path (`claude_command = .../codex-as-claude.sh`) is
not affected; it is configured through `claude_args` and the wrapper's own `CODEX_*` variables.

The value is tokenized like a shell word list, and quotes group whitespace but are then removed,
so `-c notify="say hi"` reaches codex as the single argument `notify=say hi`. Backslashes follow
the same shell rules: literal inside single quotes, an escape for `"` and `\` inside double quotes,
and an escape for the next character when unquoted, so `-c cwd="C:\work dir"` keeps its
backslash. Codex parses each
`-c` value as TOML and falls back to treating it as a literal string, which is why the
`service_tier` recipe above works — but a value whose *type* depends on its quotes needs the
quotes escaped, or codex fails to load its config and every codex phase dies at startup:

```ini
# wrong: reaches codex as [CLAUDE.md], which is not valid TOML
codex_args = -c project_doc_fallback_filenames=["CLAUDE.md"]
# right
codex_args = -c project_doc_fallback_filenames=[\"CLAUDE.md\"]
```

Three more sharp edges, since loopai appends the extras rather than merging them:

- Last-occurrence-wins applies to `-c key=value` only. Repeating any flag loopai already passes —
  one that takes a value or a bare switch — is a fatal codex parse error, not an override:
  `'--codex-args=--sandbox workspace-write'` aborts every codex session with `the argument
  '--sandbox <SANDBOX_MODE>' cannot be used multiple times`. Set `codex_sandbox` instead. Which
  flags loopai emits depends on the path: codex plan, task, and review phases also pass
  `--dangerously-bypass-approvals-and-sandbox` whenever the effective sandbox is
  `danger-full-access` (their default), so repeating that one aborts every phase too.
- Extras land after the `exec` subcommand, so they must be options `codex exec` itself accepts.
  Options that exist only on the top-level `codex` command — `--search`, for example — are a fatal
  `unexpected argument` error rather than a pass-through. Most global options (`-c`, `--model`,
  `--sandbox`, `--cd`, `--profile`) are accepted by `exec` too; set the rest through
  `~/.codex/config.toml` or an equivalent `-c` key.
- Extras must contain no bare positional token. `codex exec` takes an optional positional prompt,
  and loopai sends its own prompt on stdin. When both are present codex uses the positional as the
  prompt and appends the piped stdin as a trailing `<stdin>` block, so a stray word in `codex_args`
  demotes loopai's task instructions into an appendix of the stray word.

Extras are trusted input, like `codex_command`. They also reach the external codex reviewer, which
loopai otherwise pins to a read-only sandbox so it can only report findings. loopai never emits
`--dangerously-bypass-approvals-and-sandbox` on that path, so codex accepts it alongside the
`--sandbox read-only` pin — putting it in `codex_args` gives the reviewer write access to the
repository. A codex phase rejects the duplicate outright only when its effective sandbox is
`danger-full-access` (the codex phase default), since that is when loopai emits the flag itself;
setting `codex_sandbox` to anything else means codex phases accept the bypass silently too.

When `external_reviewers` is unset, loopai selects the provider other than `task_model`'s:

- Claude task phase → Codex external reviewer
- Codex task phase → Claude external reviewer

In a run with a task phase the choice ignores `review_model`, so with `task_model = codex:...` and
`review_model = claude:...` Claude both reviews and evaluates; name `external_reviewers` explicitly
when the review block's findings should get a cross-model check. `--review` and `--external-only`
run no task phase, so they select the provider other than `review_model`'s instead, keeping the
reviewer different from the model that evaluates its findings.

If that automatically selected reviewer is unavailable, loopai warns and skips only that phase;
`codex_enabled = false` disables it. A missing phase provider or explicitly listed reviewer is an
error.

For an ordered review chain, set `external_reviewers` to a comma-separated list of
`provider[:model[:effort]]` entries. Providers are `claude`, `codex`, and `custom`:

```ini
external_reviewers = codex:gpt-5.5:xhigh, claude:fable:max
```

Reviewers run in list order. Each reviewer loops until it reports no findings, reaches its own
`max_external_iterations` cap, or triggers its own `review_patience` threshold; then the next
reviewer starts. Reviewers remain read-only: the `review_model` provider (falling back to
`task_model`'s) evaluates their findings and applies fixes. A bare `claude` entry defaults to
`opus:xhigh` and a bare `codex` entry, like the automatic Codex reviewer, to `gpt-6.2-astra:high`;
a missing model or effort is filled separately, so `codex::medium` means `gpt-6.2-astra:medium`.
Codex ignores the Claude-only `max` effort with a warning and falls back to `high`. Use
`provider::effort` to override only effort.

Providers may be repeated—each entry creates a separate review loop. Use an empty local value
or `--external-reviewers=` to clear/disable an inherited chain. Every non-empty chain entry is
explicit, so a missing reviewer binary is an error.

The equivalent per-run flags are:

```bash
loopai \
  --task-model=claude:opus:high \
  --review-model=claude:sonnet:medium \
  --external-reviewers=codex:gpt-5.5:xhigh,claude:fable:max \
  docs/plans/feature.md
```

An effort outside `low`, `medium`, `high`, `xhigh`, `max` is rejected at startup, for the phase
specs and for each `--external-reviewers` entry alike, rather than when the provider rejects it
during review after the task phase has already finished.

By default the external reviewer chain runs once, after the task phase and the internal review.
`review_cadence = task` (or `--review-cadence=task` for one run) additionally runs the complete
chain after every completed plan task, so an early design mistake is reviewed before later tasks
are built on top of it:

```ini
review_cadence = task
external_reviewers = codex:gpt-5.5:xhigh
```

Each per-task block diffs against the commit that task started from and tells the reviewers that
later tasks are not implemented yet, so their absence is not a finding. The `review_model`
provider evaluates and commits the block's fixes before the next task starts. A block that ends
by stalemate, by `max_external_iterations`, or by Ctrl+\ leaves its fixes uncommitted; the
final block's first review commits them before reviewing, and the post-review loop runs even when
the final reviewers find nothing, as a backstop; the run record keeps that obligation until it is met, so it survives a stop and resume before
the final block. Ctrl+\ during a per-task block ends only that block; the next task and later
blocks run as usual. A task session that times out or is interrupted after ticking its task but
before committing it gets no per-task block, since the reviewers would not see its uncommitted
work; the final block commits that work the same way before any final reviewer reads the branch. Customized external review or evaluation prompts written before this
setting lack the `{{REVIEW_SCOPE}}` placeholder: they still diff against the task's start commit,
but their reviewers are not told later tasks are pending, and the run warns once. Add the
placeholder to such copies (the embedded prompts end the diff-instruction line with it) or
refresh them with `/loopai-update`. The internal
review agents and the post-review loop do not run per task, and the final whole-branch block
still runs unchanged, because cross-task integration defects are only visible there. The cadence
applies to full mode only: `--review`, `--external-only`, and `--tasks-only` ignore it with a
startup warning, as does a run whose chain resolves to no reviewers. The startup banner prints a
`review cadence:` line when it is `task`.

The cost grows with the plan: `max_external_iterations` and `review_patience` apply to every
block separately, so a chain of R reviewers over T tasks can spend up to T × R extra reviewer
loops. The completion report's External review facts show `(N review blocks)` after a reviewer
that ran more than once. Per-task blocks save no [review checkpoint](#execution-pipeline), so a
process death between tasks loses only that task's review, which the final block repeats.

## Worktree isolation

`--worktree` creates an isolated checkout under `.loopai/worktrees/<branch>`. A new plan
branch is cut from the current checkout's `HEAD`, whether it is a branch or a detached
commit. For a plan chain, each successor worktree branch is instead cut from the preceding
plan branch's tip, so it includes all earlier results without mutating the source checkout.
When an existing plan branch does not already contain the applicable start commit, loopai
reuses it and automatically merges that commit into the fresh worktree. Git 2.38+ predicts
conflicts before source mutation. Older Git falls back to the real merge and removes the
worktree if that merge conflicts. An actual conflict aborts with guidance to merge or rebase
the source changes manually. This is useful for parallel plans and for starting work from any
source branch.

```bash
git checkout release/13
loopai --worktree docs/plans/feature.md
```

A single plan starts even when the source checkout has unrelated uncommitted files: the
worktree checks out a commit, so they stay behind and loopai lists them in a warning. It
refuses to start while a merge, cherry-pick, revert, rebase, am, or bisect is unfinished in
the source checkout, because the completed plan is archived there at the end of the run. A
plan chain still requires a clean checkout apart from its own plan files. To carry your
uncommitted changes into the new branch instead, pass `-c` or `--commit`: it stages all
changes with `git add -A` and commits them in the source checkout before creating a fresh
worktree. This advances the checked-out branch when attached, or the detached `HEAD` otherwise:

```bash
loopai --worktree -c docs/plans/hotfix.md
```

Gitignored files remain uncommitted, and a clean checkout makes `--commit` a no-op. The
flag requires `--worktree`. If the command resumes an existing worktree, loopai warns that
`-c`/`--commit` is ignored and leaves the source checkout untouched.
Without `--commit`, an uncommitted plan file is copied and committed in the feature
worktree. With `--commit`, the plan is included in
the source-side all-files commit instead.

Breaking CLI change: the deprecated `-c` alias for the former `--codex-only` was removed. Use
`--external-only`. `-c` now means `--commit` and requires `--worktree`.

For the lifetime of each worktree run, loopai holds an OS advisory lock in the worktree's
private Git directory. A second invocation targeting the same worktree exits immediately
with a busy error that includes the recorded process ID and start time. Those values are
diagnostic only; the OS lock is the source of truth and is released automatically even if
the original process crashes or is killed. Do not delete `loopai-run.lock` manually: deleting
an advisory lock's pathname does not unlock its open file descriptor and can allow another
process to create and independently lock a replacement file.

If a process was interrupted before its worktree could be removed, rerun the same command:

```bash
loopai --worktree docs/plans/feature.md
```

When the expected worktree exists and its run lock is free, `--worktree` automatically validates
that the directory is a registered Git worktree on the plan's feature branch and that the plan
exists inside it, then continues from the first incomplete task. Dirty changes are preserved. On
another failure or interruption the worktree remains available for the next invocation; after
successful completion it is removed normally. The former `--resume-worktree` option has been
removed and is now an unknown option; use `--worktree` for both creation and continuation.
If the original run used `--branch`, pass the same option when continuing it.

Review progress survives worktree removal independently of task progress. The checkpoint lives in
the invoking checkout's `.loopai/progress/` directory beside the run log and records completed
internal,
external-reviewer, and post-review stages only when their changes are committed and the tree is
clean. On rerun, loopai accepts a recorded stage only when the current tree is clean and its commit
is still an ancestor of the branch
tip, so later commits do not force completed reviews to repeat; rewritten or reset history does. If
the resumed task phase or a separate `--tasks-only` run creates a commit, all saved review stages are
invalidated, including when the process dies before the task phase returns. The checkpoint is
removed after a successful run. The same rules apply when rerunning `--review` or
`--external-only`, even though those modes do not create a worktree.

Worktree creation does not use or record a base branch. `--base-ref` remains the base for
review diffs and templates, and a branch it names, local or `origin/<branch>`, is the base finalize merges from `origin`; without it, loopai uses `default_branch` configuration or its
normal `main`/`master` detection. Review-only modes fail with `nothing to review` when that
base-to-HEAD range contains no committed changes; use `--base-ref` to select a different comparison
base when the default range is empty. Consequently, when a worktree was cut from a non-default
branch, pass that branch explicitly to review against it or merge back into it:

```bash
loopai --review --base-ref release/13
loopai --merge=release/13
```

Non-worktree branch mode is unchanged: a branch-valued `--base-ref` is both its branch-creation
base and its diff base.

## Configuration

Global configuration:

```text
~/.config/loopai/
├── config
├── launch-history
├── prompts/
├── agents/
└── scripts/
```

`launch-history` is written by loopai itself; see [Claude Code plugin](#claude-code-plugin).

Project-local overrides:

```text
.loopai/
├── config
├── prompts/
└── agents/
```

Run `loopai --init` to create a commented project-local configuration. Local files override global files, which override embedded defaults. Old `~/.config/ralphex/` and `.ralphex/` directories are intentionally not read or migrated.

Useful environment variables include:

- `LOOPAI_CONFIG_DIR` — override the global configuration directory
- `LOOPAI_ORCA` — enable Orca terminal-title status
- `LOOPAI_T3_TOKEN` — the T3 Code token a `--detach --t3-thread` launch hands to its run;
  `LOOPAI_T3_URL` overrides the T3 Code server origin
- `LOOPAI_ACP_LOOPAI` — the `loopai` binary `loopai-acp` starts
- `LOOPAI_WEB_HOST` — dashboard listen address

The embedded configuration documents every option. Extract it with:

```bash
loopai --dump-defaults /tmp/loopai-defaults
```

Custom prompts and agents use the same filenames as the embedded defaults. At runtime the `{{agent:name}}` template syntax expands one named review agent, and `{{agents:dynamic}}` expands the catalog of project-specific agents described in [Review agents](#review-agents).

Two directory keys are exposed to prompts as placeholders: `plans_dir` as `{{PLANS_DIR}}` and
`backlog_dir` as `{{BACKLOG_DIR}}` (default `docs/backlog`, see [Backlog capture](#backlog-capture)).
Both are substituted into every prompt loopai builds; a custom prompt can use either.

## Alternative providers

`claude_command` and `claude_args` may point to a Claude stream-json compatible wrapper. Examples live under `scripts/`, including wrappers for Codex, Copilot, Gemini, OpenCode, pi, and agy. See [docs/custom-providers.md](docs/custom-providers.md).

The included Copilot adapter at `scripts/copilot-as-claude/copilot-as-claude.sh` wraps GitHub Copilot CLI and runs Copilot in native autopilot mode. Task and review phases use `--autopilot --no-ask-user --allow-all`; plan creation uses `--autopilot --allow-all` so clarification can flow through the stable plan signals. Set `COPILOT_MODEL` to choose a model.

The pi adapter at `scripts/pi-as-claude/pi-as-claude.sh` supports `PI_PROVIDER`, `PI_MODEL`, `PI_THINKING`, and `PI_VERBOSE`. The included Codex and Copilot wrappers require `jq` on `PATH` for JSON translation. The included pi wrappers also require `jq` on `PATH`; see each wrapper README for authentication and provider-specific options.

For a custom external reviewer, configure:

```ini
external_reviewers = codex, custom
custom_review_script = /absolute/path/to/reviewer.sh
```

`custom` entries cannot specify a model and require `custom_review_script`. The same script is used
for every custom entry. It receives a prompt-file path as its only argument and writes findings to
standard output. The former `external_review_tool = custom` form was removed and fails at
startup; write `external_reviewers = custom`.

## Progress and dashboard

Progress logs are written to `.loopai/progress/`. Watch the active run with:

```bash
tail -f .loopai/progress/progress-*.txt
```

Rerunning the same plan or mode reuses its log. A log that ended with a `Completed:` footer is
first archived under `.loopai/progress/history/<stem>/archive-<timestamp>-<token>.txt`, so a
second `--review` no longer destroys the first run's transcript; the current log plus its nine
newest archives are kept. A failed or interrupted run keeps appending to the same log after a
restart separator. Archives are plain files and do not appear in the dashboard.

Each section is followed by a wall-clock duration line such as `task iteration 1 took 3m38s`
when the next section starts or the run ends. The end-of-run summary groups those durations by
phase, for example `phase durations: tasks 32m26s (8), internal review 2h23m (10)`. The number in
parentheses is the number of section occurrences, so retried iterations count again. Durations
include rate-limit waits. Phase totals can be less than the footer's total elapsed time because
time before the first section is unattributed.

Shell commands that equal an entry in the plan's `## Validation Commands` section, or start with
that entry followed by whitespace, are timed separately. Each completed match is logged as it
finishes, followed by an aggregate after the phase summary:

```text
validation: make test took 1m12s
validation: make lint took 18s
phase durations: tasks 8m41s (2), internal review 2m3s (1)
validation: 1m30s (2 runs)
```

Validation time is already included in the phase durations; it is not additional elapsed time.
The aggregate is the sum of matched command durations, so concurrent commands can overlap and
make it larger than section or run wall-clock time. Plans without validation commands, unmatched
commands, incomplete commands, and provider streams without shell tool events produce no
`validation:` lines. Claude measures stream-event arrival time. Codex prefers native rollout
timestamps and falls back to approximate arrival time when timestamps are absent or invalid.
For current Codex custom-tool records that expose only command output, native timestamps can
prove completion when the call returns before its configured yield threshold. Calls at or beyond
that threshold are paired with a later session continuation only when the association is unique;
ambiguous or abandoned calls produce no timing line. Batched calls use native per-command wall
times when available and are omitted when only the enclosing call's duration is known.

Start the dashboard:

```bash
loopai --serve
loopai --serve --port=3000
loopai --serve --watch=/path/to/project-a --watch=/path/to/project-b
```

When loopai runs inside cmux, it reports the phase and effective model (prefixed with its provider once the phases use different providers), review iteration, task count, spinner, and completion notifications through the public cmux CLI. Started implementation and review runs retain the completion pill described above after success or non-abort execution failure; startup/preflight failures, plan-creation failures, and aborts do not. Outside cmux this integration is a no-op.

Pass `--orca`, set `orca = true` in the loopai configuration, or set `LOOPAI_ORCA=1` to report
interactive plan creation and plan execution/review through OSC terminal titles. Orca needs no
configuration: it reads the terminal title to derive the tab name and whether the agent is working,
waiting for permission, or idle. loopai emits titles only when standard output is a terminal, so
redirected and piped output contains no escape sequences. Watch-only dashboard mode,
`--gen-agents`, and standalone utility commands do not emit titles. The executor suffix names the
provider of the running phase: plan creation uses `plan_model`'s, tasks `task_model`'s, and the
review block `review_model`'s.

With `keep_awake = true` (the default), loopai keeps the machine from sleeping while a run is
active. It uses `caffeinate` on macOS, `systemd-inhibit` on Linux, and `SetThreadExecutionState`
on Windows; where none is available the setting is silently inactive. The hold is renewed by
executor output and phase changes and released after one hour without activity, so a hung run does
not keep a laptop awake indefinitely; a provider-limit wait and the `finalize = merge` wait for pull
request checks keep the hold for their duration, and
waiting for your answer at a prompt counts as inactivity. The inhibitor is bound to the loopai
process, so a crash releases it. Closing a MacBook lid still sleeps the machine on battery. One hold
covers a whole plan chain, and watch-only dashboard mode, the close-out commands, and the other
standalone utility commands never take one. A detached run takes its own hold in its own process,
and `--acp` takes none. Set `keep_awake = false` to opt out.

| loopai state | Terminal title | Orca status |
|---|---|---|
| Task phase | `◐ loopai · task 3/7 · claude` | Working |
| Task phase, total unknown | `◐ loopai · task 3 · claude` | Working |
| Internal review | `◐ loopai · review · iteration 2 · claude` | Working |
| External review | `◐ loopai · external review · iteration 1 · claude` | Working |
| External evaluation | `◐ loopai · external eval · claude` | Working |
| Plan creation | `◐ loopai · plan · iteration 2 · claude` | Working |
| Finalize | `◐ loopai · finalize · claude` | Working |
| Report | `◐ loopai · report · claude` | Working |
| Waiting for user input | `loopai · waiting for input · claude` | Permission |
| Provider limit wait | `loopai · waiting for limit · claude` | Permission |
| Success | `✳ loopai · done`, `✳ loopai · done · PR merged` | Idle |
| Failure | `✳ loopai · failed` | Idle |
| Stopped before completion | `✳ loopai` | Idle |

`loopai --detach <plan>` starts a plan as a detached run: an independent process in its own loopai
worktree that survives the terminal, agent turn, or T3 Code session it was started from, with its
state under `.loopai/progress/runs/<run-id>/`. The launcher prints the run id and
`follow: loopai --attach <run-id>`, then returns. `loopai --runs` lists the checkout's runs,
`loopai --attach [run]` replays (at most the last 1 MiB of its console log) and follows one until it
ends (exit code `0` succeeded, `1` failed or crashed, `2` stopped; Ctrl+C only detaches), and
`loopai --stop <run>` stops one gracefully. `--detach` runs one plan in full or `--tasks-only` mode
and refuses a plan chain, `--commit`, `--review`, `--external-only`, `--plan`, `--gen-agents`,
`--serve`, `--watch`, `--cmux-workspace`, and the standalone commands. Launching a plan whose latest
run failed, crashed, or was stopped resumes that run in its kept worktree. A detached run archives
the plan and report on its own branch, never committing into the checkout it was launched from, so a
`finalize = pr` run's pull request carries both; it removes its worktree only after a clean success,
and makes `--merge` and `--pr` of its branch refuse while it is live. Detached runs are not available
on Windows or inside an agent sandbox.

A host process that spawns loopai itself, inside a sandbox where `--detach` is refused, uses
`loopai --journal-dir <dir> <plan>` instead: an ordinary foreground run of one plan (full or
`--tasks-only`) in the current checkout, non-interactive, that writes the same `events.jsonl` journal
and `outcome.json` a detached run keeps into `<dir>`. The directory must not already hold either file
and must lie outside the checkout or be ignored by git. The run is not registered for `--runs`,
`--attach`, or `--stop`, and the process keeps its usual exit code. Every journal, detached or not,
also records one `usage` event per finished provider session with its token counts and, for Claude,
its cost. See [docs/host-integration.md](docs/host-integration.md).

[T3 Code](https://t3.codes) shows a detached run in one of two modes, both started by the `loopai-t3`
skill. In Mode 1, `loopai --detach --t3-thread <thread-id> <plan>` with a T3 Code token in
`LOOPAI_T3_TOKEN` opens a terminal tab in that thread which follows the run, writes a replaceable
`[task 3/7]` title prefix that keeps the thread's name, pins the thread while the run is live,
marks it unread when the run finishes so the sidebar shows a "Done" badge, and reopens its terminal
after a T3 Code restart. In Mode 2, a thread on the loopai provider, a T3 Code
ACP Registry instance whose executable is `loopai-acp` (which runs `loopai --acp`), shows Working for
the whole run with the plan's tasks and current phase, ends with a bounded report summary, and comes
back after a T3 Code restart. Typing `resume` there resumes a stopped or failed run. Register the
provider in T3 Code's settings, never by editing `settings.json`. See
[docs/t3-code.md](docs/t3-code.md) for setup, routing, Stop, restarts, and limitations.

The cmux status pill and progress bar belong to the workspace, not to an individual run, so
several runs started from one workspace overwrite each other's status. Bare `--cmux-workspace`
and `--cmux-workspace=always` avoid that by unconditionally handing the run off: loopai validates
every chain entry, creates one cmux workspace named after the first plan's branch, relaunches itself
there without the flag, prints `handed off to cmux workspace <name>`, and exits. Successor reporters
reuse that card and replace its pill as the chain advances; the isolated workspace owns the pill,
spinner, and progress bar, which makes parallel runs independent.

```bash
loopai --cmux-workspace --worktree docs/plans/feature.md
```

Use `--cmux-workspace=auto` to keep the first run in the current workspace and give only parallel
runs their own cards. Auto mode reads `cmux list-status`: a `loopai` pill whose text starts with
`done` or `failed` is final, and no `loopai` pill is also free; any other `loopai` pill means a run
is active, so loopai hands off. A run that stays local replaces the free state with a `starting`
pill; the normal reporter takes it over after preflight, so another invocation started during
dependency or worktree setup also sees the workspace as busy. This normally happens before config
loading. An invocation with `--serve` and no plan or description waits for config to distinguish a
watch-only dashboard from a normal run, then reserves if execution will follow; combined
`--reset --serve` reserves before its prompt and releases that reservation if config confirms
watch-only mode. The value is optional but must use the attached `=auto` form, not
`--cmux-workspace auto`.

```bash
loopai --cmux-workspace=auto --worktree docs/plans/feature.md
```

This detection is deliberately best-effort. A run killed before it can write a final pill can
leave a stale phase pill, causing one unnecessary hand-off. Two auto-mode runs started at the same
time can also both observe a free workspace and stay there.

Hand-off is best-effort like the rest of the cmux integration. Outside
cmux, auto mode executes normally in the current terminal without warning; any other auto-mode
status-query failure has the same quiet fallback (and is visible with `--debug`). Unconditional
mode prints a warning and runs locally when cmux refuses to create the workspace. After auto mode
has positively detected a busy workspace, however, any pre-spawn refusal or creation failure stops
with an error instead of starting a conflicting local run. A successful hand-off leaves the
previous run's pill in the workspace it was started from, since the new run reports into its own
card instead.

A creation timeout also stops instead of falling back: cmux may already have created the workspace
and started the run there. loopai exits with an error, and the sidebar shows whether the workspace
exists — close it and re-run, or let it finish.

In unconditional mode, an invocation that could not run anyway is also kept in the current
terminal, so its error appears where it was typed instead of in a new card that closes immediately:
a named plan file that does not exist, and a working directory that is not the repository root.
Both are reported by the local run as usual.

Close-out and configuration commands (`--clear`, `--merge`, `--pr`, `--report`, `--init`, `--dump-defaults`,
and `--reset` on its own) are never handed off; `--reset` in front of a plan belongs to that run
and is performed once, in the new workspace. With `--plan`, the interactive plan dialog happens in
the new workspace's terminal.

The new workspace starts a fresh shell, so it does not inherit the environment of the terminal the
run was started from. `LOOPAI_CONFIG_DIR`, `LOOPAI_ORCA`, and `LOOPAI_WEB_HOST` are carried over
with the command; anything else the run needs, such as provider credentials, has to come from the
shell profile.
The `ANTHROPIC_API_KEY` pass-through travels with the command but the key does not, so loopai warns
at hand-off when `ANTHROPIC_API_KEY` is set in the current terminal: unless the key also comes from
the shell profile, the handed-off run falls back to OAuth or the keychain. The warning covers both
ways of asking for the pass-through, `--preserve-anthropic-api-key` and the
`preserve_anthropic_api_key` config key.

Provider session and rate limits are retried every 10 minutes by default until the provider
recovers or the run is canceled with `Ctrl+C`. During the wait, progress output is red and cmux
shows `rate limited · retry in 10m`. Override the interval with `--wait <duration>` or disable
limit retries for one run with `--wait 0`; the equivalent config key is `wait_on_limit`.
Claude limit and error patterns match CLI diagnostics — structured error records, API-error
messages, and non-JSON CLI lines — not the model's own prose, so a report that merely quotes a
limit message cannot start a wait or an account switch. Recent surfaced output joins the check
only when the process exits non-zero or the stream fails, which is how wrapper scripts that
report failures as ordinary text are still classified.

When the native `claude` command is in use and `claude-swap` is available in `PATH`, loopai also
enables reactive account failover automatically. On a real Claude limit match it runs
`claude-swap switch --strategy next-available --model all --json`, waits for the credential change
to settle, and retries the same call. A global lock and generation file under `~/.config/loopai/`
ensure concurrent loopai processes perform only one switch for the same exhausted account; recently
limited slots are skipped even when claude-swap usage data is stale. If switching is unavailable,
the normal 10-minute retry remains active. Disable this integration with `--no-claude-swap` or
`claude_swap_enabled = false`. Custom Claude-compatible wrappers and Codex limits never trigger it,
and loopai stores only slot numbers and timestamps—not account emails or credentials.

## Notifications

Notifications are disabled by default. The configuration supports Telegram, email, Slack, generic webhooks, and custom scripts. See [docs/notifications.md](docs/notifications.md).

## Development

```bash
make build
make test
make lint
make fmt
make e2e
```

See [CONTRIBUTING.md](CONTRIBUTING.md) for contribution rules and [CLAUDE.md](CLAUDE.md) for codebase guidance.

## Fork compatibility policy

The user-facing application is loopai, but the Go module remains `github.com/umputun/ralphex`. Internal package names and the `<<<RALPHEX:...>>>` protocol signals also remain unchanged. This narrow compatibility boundary keeps upstream merges practical and preserves historical progress-log and prompt parsing. They are not unfinished parts of the rebrand.

## License

MIT. See [LICENSE](LICENSE).
