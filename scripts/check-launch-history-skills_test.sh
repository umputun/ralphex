#!/usr/bin/env bash

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# the contract checks run in python; each skill's history snippet is extracted into
# $tmp/snippets, and loopai-plan's cfgval helper into $tmp/cfgval, so the shell half
# can execute them against fixture history and config files.
mkdir -p "$tmp/snippets" "$tmp/cfgval"
python3 - "$repo_root" "$tmp/snippets" "$tmp/cfgval" <<'PY'
from pathlib import Path
import re
import sys
import textwrap

root = Path(sys.argv[1])
out = Path(sys.argv[2])
cfgval_out = Path(sys.argv[3])
charset = "`^[A-Za-z0-9._:,+-]+$`"
skills = [(variant, name) for variant in ("claude", "codex")
          for name in ("loopai-plan", "loopai-t3", "loopai-orca")]
# the two hosts phrase the flag question differently: Claude Code has AskUserQuestion with
# its four-option cap and "Other" entry, Codex offers a numbered list and typed flags.
variant_contract = {
    "claude": ("at most four options", "\"Other\" is the manual-entry path"),
    "codex": ("as a numbered list", "Typing flags instead of a number is the manual-entry path"),
}
launcher_options = {
    "claude": ("\"Run in Orca now\"", "\"Run in T3 Code now\"", "\"Start implementation here\"",
               "\"Grill the plan first\"", "\"Not now\""),
    "codex": ("run it in Orca now", "run it in T3 Code now", "start implementing here", "or stop"),
}
recommended_target = {"claude": "option", "codex": "choice"}
# the close-out question lists the four finalize modes in one order on both hosts.
closeout_options = ("\"Open a pull request\" (`pr`)", "\"Open a pull request and merge it\" (`merge`)",
                    "\"Only sync with the base branch\" (`sync`)", "\"Leave the branch as it is\" (`none`)")

history_parts = {}
for variant, name in skills:
    label = f"{variant}/{name}"
    text = (root / "assets" / variant / "skills" / name / "SKILL.md").read_text(encoding="utf-8")

    for expected in ("${LOOPAI_CONFIG_DIR:-$HOME/.config/loopai}/launch-history",
                     "loopai itself writes", "flag strings only, never tokens or paths",
                     "never write to it", "skipped, never offered", charset,
                     "newest first and the newest marked \"(Recommended)\"",
                     "\"Cancel\"", "distinct in their model and reviewer flags",
                     "a `--finalize` value other than `none`, `sync`, `pr`, or `merge`") + variant_contract[variant]:
        assert expected in text, f"{label}: missing history contract: {expected}"

    blocks = [b for b in re.findall(r"```bash\n(.*?)```", text, re.S) if "launch-history" in b]
    assert len(blocks) == 1, f"{label}: expected exactly one history snippet, found {len(blocks)}"
    snippet = textwrap.dedent(blocks[0])
    assert "HISTORY=$(awk" in snippet, f"{label}: snippet must assign HISTORY"
    assert snippet.count("/^(none|sync|pr|merge)$/") == snippet.count("function ok("), f"{label}: every validator must check the finalize mode"
    # Claude Code substitutes skill arguments into $0, $1, ... in a skill body, so awk fields are $(2)
    positional = re.search(r"\$\{?[0-9]", snippet)
    assert not positional, f"{label}: positional parameter in history snippet: {positional and positional[0]}"
    history_parts[label] = snippet[:snippet.index("' \"$HIST\" 2>/dev/null)") ]
    (out / f"{variant}-{name}.sh").write_text(snippet, encoding="utf-8", newline="\n")

    if name == "loopai-plan":
        step = re.search(r"^## Step 3: Offer to Start\n(.*?)(?=^## )", text, re.M | re.S)
        assert step, f"{label}: missing Step 3"
        step = step[1]
        for expected in ("LAST=$(awk", "LAST_LAUNCHER=$(", "LAST_FLAGS=$("):
            assert expected in snippet, f"{label}: snippet must assign {expected}"
        helpers = [b for b in re.findall(r"```bash\n(.*?)```", text, re.S) if "cfgval()" in b]
        assert len(helpers) == 1, f"{label}: expected exactly one cfgval helper, found {len(helpers)}"
        helper = textwrap.dedent(helpers[0])
        positional = re.search(r"\$\{?[0-9]", helper)
        assert not positional, f"{label}: positional parameter in cfgval: {positional and positional[0]}"
        assert "Set `key` before each call (`key=task_model; cfgval`)" in step, f"{label}: cfgval calling convention"
        (cfgval_out / f"{variant}.sh").write_text(helper, encoding="utf-8", newline="\n")
        assert f"\"(Recommended)\" goes to the {recommended_target[variant]} for `LAST_LAUNCHER`" in step, f"{label}: recommendation must follow the last launcher"
        assert "otherwise, including when `LAST_LAUNCHER` is empty, it goes to the first launcher offered" in step, f"{label}: recommendation fallback"
        # the first question replays the last launch, mode included, and defers everything else
        # to the launcher question; both hosts hand the recorded T3 mode to loopai-t3 as --mode.
        assert "**When the last launch is replayable**" in step and "**The launcher question**" in step, f"{label}: two-question layout"
        replay = step[step.index("**When the last launch is replayable**"):step.index("**The launcher question**")]
        launcher = step[step.index("**The launcher question**"):step.index("**Choosing the flags**")]
        for expected in ("\"Run as last time: <LAST>\"", "(Recommended)", "\"Choose launcher and flags\"",
                         "with `LAST_FLAGS` exactly, without asking the flags",
                         "`--mode terminal` for `t3-terminal`", "`--mode thread` for `t3-thread`",
                         "nothing for `t3`, so that skill asks its mode question"):
            assert expected in replay, f"{label}: replay question contract: {expected}"
        for expected in ("**The last launch is replayable** when `LAST_LAUNCHER` is `orca` with Orca available, or `t3-terminal`, `t3-thread`, or `t3` with T3 Code available",
                         "\"T3 Code, terminal in this thread\"", "\"T3 Code, new loopai thread\"", "\"Last launch: <LAST>\"",
                         "whose flags are empty or pass that same validation"):
            assert expected in step, f"{label}: last-launch contract: {expected}"
        order = [launcher.find(option) for option in launcher_options[variant]]
        assert -1 not in order and order == sorted(order), f"{label}: launcher options must stay Orca, T3 Code, here, (grill,) not now"
        assert "Run as last time" not in launcher, f"{label}: the launcher question must not repeat the replay option"
        if variant == "claude":
            # loopai-grill is a Claude-only skill; its offer must hand off, return, and fit the four-option cap
            for expected in ("invoke the `loopai-grill` skill with the plan path",
                             "then ask this question again without this option",
                             "leave \"Not now\" out", "It returns once the grill option is gone"):
                assert expected in step, f"{label}: grill offer contract: {expected}"
            order = [replay.find(o) for o in ("\"Run as last time: <LAST>\"", "\"Grill the plan first\"",
                                              "\"Choose launcher and flags\"", "\"Not now\"")]
            assert -1 not in order and order == sorted(order), f"{label}: replay question must stay last time, grill, choose, not now"
            assert "only when this is the first question" in launcher, f"{label}: the launcher question offers grill only as the first question"
        else:
            assert "loopai-grill" not in step, f"{label}: Codex has no loopai-grill to offer"
        assert "(Recommended)\", only with" not in step, f"{label}: Orca must not be recommended unconditionally"
        assert "\"From .loopai/config: <FLAGS>\"" in step, f"{label}: config flags option"
        assert "`HISTORY` empty and `FLAGS` non-empty: do not ask" in step, f"{label}: config-only launch must not ask"
        assert "`HISTORY` and `FLAGS` both empty" in step, f"{label}: no-history question"
        assert "those skills must not ask again" in step, f"{label}: launcher skills must not re-ask"
        # the close-out question follows the flags on every launch that is not a replay, and its
        # answer travels as --finalize so loopai records it for the next "Run as last time".
        assert "`key=finalize; cfgval`" in step and "`FINALIZE_CFG`" in step, f"{label}: finalize config value"
        assert "without asking the flags or the close-out" in replay, f"{label}: a replay must not ask the close-out"
        assert "**Choosing the close-out**" in step, f"{label}: missing close-out question"
        closeout = step[step.index("**Choosing the close-out**"):]
        for expected in ("except \"Run as last time\"",
                         "`DEFAULT_FINALIZE` is the `--finalize` value in the chosen flags; without one, `FINALIZE_CFG`; without that, `none`",
                         "\"(Recommended)\" on the one for `DEFAULT_FINALIZE`",
                         "Remove any `--finalize MODE` pair from the chosen flags and append `--finalize <mode>`",
                         "`none` included", "replays this answer"):
            assert expected in closeout, f"{label}: close-out contract: {expected}"
        order = [closeout.find(option) for option in closeout_options]
        assert -1 not in order and order == sorted(order), f"{label}: close-out options must stay pr, merge, sync, none"
        assert step.index("**Choosing the flags**") < step.index("**Choosing the close-out**"), f"{label}: the close-out follows the flags"
    else:
        assert "LAST_LAUNCHER" not in text, f"{label}: only loopai-plan recommends a launcher"
        assert "Skip this entirely when `FLAGS` is non-empty" in text, f"{label}: explicit flags skip history"
        assert "when the `loopai-plan` skill invoked this skill" in text, f"{label}: loopai-plan choice must not be re-asked"
        assert "then launch with the empty `FLAGS` as before, without asking" in text, f"{label}: missing history fallback"
        assert "| `--finalize` | `--finalize MODE` or `--finalize=MODE` |" in text, f"{label}: finalize must pass through"
        assert "Choosing the close-out" not in text, f"{label}: only loopai-plan asks the close-out"

first = next(iter(history_parts.values()))
for label, part in history_parts.items():
    assert part == first, f"{label}: history snippet differs from {next(iter(history_parts))}"
PY

# fixture: newest first, with every kind of line the snippet must skip.
mkdir -p "$tmp/cfg" "$tmp/cli-only" "$tmp/missing"
printf '%s\n' \
  $'2026-10-06T12:00:00Z\tcli\t--task-model codex:gpt-6:high' \
  '' \
  $'2026-10-06T11:50:00Z\tbogus\t--task-model claude:opus' \
  $'2026-10-06T11:40:00Z\tt3\t--task-model opus:high' \
  $'2026-10-06T11:35:00Z\tt3-terminal\t--task-model codex:gpt-6:high' \
  $'2026-10-06T11:30:00Z\torca\t--task-model claude:opus:high --external-reviewers codex:gpt-6:high,claude:fable' \
  $'2026-10-06T11:20:00Z\tt3\t' \
  'malformed' \
  $'2026-10-06T11:10:00Z\tcli\t--task-model codex:gpt-6:high' \
  $'2026-10-06T11:00:00Z\tt3\t--task-model claude:x;rm' \
  $'2026-10-06T10:50:00Z\tcli\t--review-model claude:sonnet --review-model claude:haiku' \
  $'2026-10-06T10:40:00Z\tcli\t--external-reviewers' \
  $'2026-10-06T10:30:00Z\tcli\t--worktree x' \
  $'2026-10-06T10:20:00Z\tcli\t--review-model claude:sonnet' \
  $'2026-10-06T10:10:00Z\tcli\t--review-model claude:haiku' \
  > "$tmp/cfg/launch-history"
printf '%s\n' $'2026-10-06T12:00:00Z\tcli\t--task-model codex:gpt-6:high' > "$tmp/cli-only/launch-history"
# a loopai thread launched without flags replays as t3-thread with empty flags; the legacy tag is
# replayed as t3, whose mode the skill cannot know.
mkdir -p "$tmp/thread-empty" "$tmp/legacy"
printf '%s\n' $'2026-10-06T12:00:00Z\tcli\t--task-model codex:gpt-6:high' $'2026-10-06T11:50:00Z\tt3-thread\t' \
  $'2026-10-06T11:40:00Z\torca\t--review-model claude:sonnet' > "$tmp/thread-empty/launch-history"
printf '%s\n' $'2026-10-06T12:00:00Z\tt3\t--task-model claude:opus' > "$tmp/legacy/launch-history"
# a finalize mode is part of the flags: an unknown or repeated mode is skipped, and of two
# launches that differ only in the mode the newer one is listed.
mkdir -p "$tmp/finalize"
printf '%s\n' \
  $'2026-10-06T12:00:00Z\torca\t--task-model claude:opus:high --finalize pr' \
  $'2026-10-06T11:50:00Z\tcli\t--task-model claude:opus:high --finalize none' \
  $'2026-10-06T11:40:00Z\tt3\t--task-model claude:opus:high --finalize rebase' \
  $'2026-10-06T11:30:00Z\tcli\t--finalize merge' \
  $'2026-10-06T11:20:00Z\tcli\t--finalize sync --finalize pr' \
  $'2026-10-06T11:10:00Z\tcli\t--task-model claude:opus:high' \
  $'2026-10-06T11:00:00Z\tcli\t--finalize' \
  $'2026-10-06T10:55:00Z\tcli\t--finalize sync' \
  $'2026-10-06T10:50:00Z\tt3-thread\t--finalize sync --review-model claude:sonnet' \
  > "$tmp/finalize/launch-history"
expected_finalize_history=$'--task-model claude:opus:high --finalize pr\n--finalize merge\n--finalize sync --review-model claude:sonnet'

expected_history=$'--task-model codex:gpt-6:high\n--task-model claude:opus:high --external-reviewers codex:gpt-6:high,claude:fable\n--review-model claude:sonnet'

# the trailing "." keeps command substitution from stripping an empty LAST_FLAGS's newline.
run_snippet() {
  LOOPAI_CONFIG_DIR="$2" bash -c '. "$1"; printf "%s\n--\n%s\n%s." "$HISTORY" "${LAST_LAUNCHER-unset}" "${LAST_FLAGS-unset}"' _ "$1"
}

# one expected HISTORY, LAST_LAUNCHER, and LAST_FLAGS per fixture for loopai-plan; the other
# skills never assign LAST_*. In the full fixture the invalid legacy t3 line is skipped and the
# mode-tagged line below it is the last launch, though its flags are already in HISTORY.
fixtures=(cfg cli-only missing thread-empty legacy finalize)
histories=("$expected_history" '--task-model codex:gpt-6:high' '' $'--task-model codex:gpt-6:high\n--review-model claude:sonnet' '--task-model claude:opus' "$expected_finalize_history")
launchers=(t3-terminal '' '' t3-thread t3 orca)
flags=('--task-model codex:gpt-6:high' '' '' '' '--task-model claude:opus' '--task-model claude:opus:high --finalize pr')
for snippet in "$tmp"/snippets/*.sh; do
  name="$(basename "$snippet" .sh)"
  for i in "${!fixtures[@]}"; do
    launcher="${launchers[$i]}" flag="${flags[$i]}"
    if [[ "$name" != *-loopai-plan ]]; then
      launcher="unset" flag="unset"
    fi
    got="$(run_snippet "$snippet" "$tmp/${fixtures[$i]}")"
    [[ "$got" == "${histories[$i]}"$'\n--\n'"$launcher"$'\n'"$flag." ]] || { printf '%s: unexpected result for %s fixture:\n%s\n' "$name" "${fixtures[$i]}" "$got" >&2; exit 1; }
  done
done

# cfgval reads its key from a variable: the local config wins over the global one, and a
# commented line or a longer key sharing the prefix never matches.
mkdir -p "$tmp/repo/.loopai" "$tmp/global"
git init -q "$tmp/repo"
printf '%s\n' '# task_model = claude:commented' 'task_model_extra = claude:longer' \
  '  task_model = codex:gpt-6:high  ' > "$tmp/repo/.loopai/config"
printf '%s\n' 'task_model = claude:global' 'review_model=claude:sonnet' \
  '# external_reviewers = codex:gpt-6' 'finalize_merge_method = squash' 'finalize = pr' > "$tmp/global/config"
expected_cfgval=$'task_model=[codex:gpt-6:high]\nreview_model=[claude:sonnet]\nexternal_reviewers=[]\nfinalize=[pr]'
for helper in "$tmp"/cfgval/*.sh; do
  got="$(cd "$tmp/repo" && LOOPAI_CONFIG_DIR="$tmp/global" bash -c '. "$1"
    key=task_model; printf "task_model=[%s]\n" "$(cfgval)"
    key=review_model; printf "review_model=[%s]\n" "$(cfgval)"
    key=external_reviewers; printf "external_reviewers=[%s]\n" "$(cfgval)"
    key=finalize; printf "finalize=[%s]\n" "$(cfgval)"' _ "$helper")"
  [[ "$got" == "$expected_cfgval" ]] || { printf '%s-loopai-plan: unexpected cfgval result:\n%s\n' "$(basename "$helper" .sh)" "$got" >&2; exit 1; }
done

echo "launch-history skill tests passed"
