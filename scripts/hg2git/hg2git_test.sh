#!/usr/bin/env bash
# hg2git_test.sh — tests hg2git.sh with a stub hg, then against the parent hg repo.
#
# run from the ralphex directory:
#   bash scripts/hg2git/hg2git_test.sh
#
# the tests against a live repo are skipped when no parent directory is an hg repo

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="$SCRIPT_DIR/hg2git.sh"

passed=0
failed=0
total=0

pass() {
    passed=$((passed + 1))
    total=$((total + 1))
    echo "  PASS: $1"
}

fail() {
    failed=$((failed + 1))
    total=$((total + 1))
    echo "  FAIL: $1"
    if [[ -n "${2:-}" ]]; then
        echo "        $2"
    fi
}

echo "test: check-ignore fallback with a leading-dash pattern"
ignore_dir=$(mktemp -d)
printf -- '-draft$\n' > "$ignore_dir/.hgignore"
if (cd "$ignore_dir" && "$SCRIPT" check-ignore -q -- report-draft); then
    pass "path matching a leading-dash pattern is ignored"
else
    fail "path matching a leading-dash pattern is reported as not ignored"
fi
rm -r "$ignore_dir"

hg_stub_dir=$(mktemp -d)
cat > "$hg_stub_dir/hg" << 'EOF'
#!/usr/bin/env bash
if [[ "$1" == "log" ]]; then
    printf '%s\n' "$HG_STUB_PHASE"
    exit 0
fi
if [[ "$1" == "diff" ]]; then
    printf 'HGPLAIN=%s HGPLAINEXCEPT=%s %s\n' "${HGPLAIN:-}" "${HGPLAINEXCEPT:-}" "$*" > diff-call
    printf '%s\n' "${HG_STUB_DIFF:-}"
    exit "${HG_STUB_DIFF_EXIT:-0}"
fi
if [[ "$*" == "status --subrepos --unknown --no-status --print0" ]]; then
    printf 'HGPLAIN=%s new file.txt\0b.txt\0' "${HGPLAIN:-}"
    exit "${HG_STUB_STATUS_EXIT:-0}"
fi
if [[ "$*" == "status --subrepos --modified --added --removed --deleted" ]]; then
    printf 'HGPLAIN=%s ! gone.md\n' "${HGPLAIN:-}"
    exit "${HG_STUB_STATUS_EXIT:-0}"
fi
if [[ "$1" == "status" ]]; then
    printf 'M plan.md\n'
    printf '%s\n' "$HG_STUB_STATUS_STDERR" >&2
    exit "${HG_STUB_STATUS_EXIT:-0}"
fi
printf '%s\n' "$@"
EOF
chmod +x "$hg_stub_dir/hg"
touch "$hg_stub_dir/.gitignore"

echo "test: commit with files on a draft parent amends only those files"
if got=$(cd "$hg_stub_dir" && HG_STUB_PHASE=draft PATH="$hg_stub_dir:$PATH" "$SCRIPT" commit -m "test msg" -- .gitignore) \
    && [[ "$got" == $'amend\n.gitignore' ]]; then
    pass "draft parent runs hg amend .gitignore"
else
    fail "draft parent should run hg amend .gitignore" "got: $got"
fi

echo "test: commit with files on a public parent commits only those files"
if got=$(cd "$hg_stub_dir" && HG_STUB_PHASE=public PATH="$hg_stub_dir:$PATH" "$SCRIPT" commit -m "test msg" -- .gitignore) \
    && [[ "$got" == $'commit\n-m\ntest msg\n.gitignore' ]]; then
    pass "public parent runs hg commit -m 'test msg' .gitignore"
else
    fail "public parent should run hg commit -m 'test msg' .gitignore" "got: $got"
fi

echo "test: commit records the deletion of a named file that is gone from disk"
for phase in draft public; do
    want=$'rm\n--after\ngone.md\namend\n.gitignore\ngone.md'
    [[ "$phase" == public ]] && want=$'rm\n--after\ngone.md\ncommit\n-m\ntest msg\n.gitignore\ngone.md'
    if got=$(cd "$hg_stub_dir" && HG_STUB_PHASE=$phase PATH="$hg_stub_dir:$PATH" "$SCRIPT" commit -m "test msg" -- .gitignore gone.md) \
        && [[ "$got" == "$want" ]]; then
        pass "$phase parent records the deletion before the commit"
    else
        fail "$phase parent should run hg rm --after gone.md first" "got: $got"
    fi
done

echo "test: diff --numstat counts a ticked plan checkbox as one added and one removed line"
stub_diff='diff --git a/plan.md b/plan.md
--- a/plan.md
+++ b/plan.md
@@ -1,2 +1,2 @@
 ### Task 1
-- [ ] write the parser
+- [x] write the parser'
if got=$(cd "$hg_stub_dir" && HG_STUB_DIFF="$stub_diff" PATH="$hg_stub_dir:$PATH" "$SCRIPT" diff --numstat master...HEAD) \
    && [[ "$got" == $'1\t1\tplan.md' ]]; then
    pass "ticked checkbox counts 1 added, 1 removed"
else
    fail "ticked checkbox should count 1 added, 1 removed" "got: $got"
fi

echo "test: diff --numstat keeps changed text that looks like a file header in its own file"
stub_diff='diff --git a/first.txt b/first.txt
--- a/first.txt
+++ b/first.txt
@@ -1,2 +1,2 @@
--- a/old comment
+++ b/new comment
 same
diff --git a/second.txt b/second.txt
--- a/second.txt
+++ b/second.txt
@@ -1,1 +1,2 @@
 same
+more'
if got=$(cd "$hg_stub_dir" && HG_STUB_DIFF="$stub_diff" PATH="$hg_stub_dir:$PATH" "$SCRIPT" diff --numstat master...HEAD | sort -k3) \
    && [[ "$got" == $'1\t1\tfirst.txt\n1\t0\tsecond.txt' ]]; then
    pass "header-like text is counted in the file it belongs to"
else
    fail "header-like text should be counted in the file it belongs to" "got: $got"
fi

echo "test: diff --numstat lists a renamed file once, with or without edits"
stub_diff=$'diff --git a/a.txt b/b.txt
rename from a.txt
rename to b.txt
diff --git a/old name.txt b/new name.txt
rename from old name.txt
rename to new name.txt
--- a/old name.txt\t
+++ b/new name.txt\t
@@ -1,2 +1,2 @@
 same
-old
+new'
if got=$(cd "$hg_stub_dir" && HG_STUB_DIFF="$stub_diff" PATH="$hg_stub_dir:$PATH" "$SCRIPT" diff --numstat master...HEAD | sort -k3) \
    && [[ "$got" == $'0\t0\tb.txt\n1\t1\tnew name.txt' ]]; then
    pass "each renamed file is listed once under its new name"
else
    fail "each renamed file should be listed once under its new name" "got: $got"
fi

echo "test: diff --numstat asks hg for git-style output and keeps revset aliases"
(cd "$hg_stub_dir" && PATH="$hg_stub_dir:$PATH" "$SCRIPT" diff --numstat master...HEAD > /dev/null)
got=$(cat "$hg_stub_dir/diff-call")
if [[ "$got" == "HGPLAIN=1 HGPLAINEXCEPT=revsetalias diff --git --no-binary -r ancestor(., master) -r ." ]]; then
    pass "hg diff runs in plain mode with revset aliases"
else
    fail "hg diff should run in plain mode with revset aliases" "got: $got"
fi

echo "test: diff --numstat reports a failed hg diff"
if got=$(cd "$hg_stub_dir" && HG_STUB_DIFF_EXIT=255 PATH="$hg_stub_dir:$PATH" "$SCRIPT" diff --numstat master...HEAD 2>&1); then
    fail "a failed hg diff should fail the command" "got: $got"
elif [[ "$got" == "hg2git: diff: hg diff against master failed" ]]; then
    pass "a failed hg diff fails the command and names the base"
else
    fail "a failed hg diff should name the base" "got: $got"
fi

echo "test: diff HEAD asks hg for the uncommitted changes, not for a file named HEAD"
got=$(cd "$hg_stub_dir" && HG_STUB_DIFF="+edited" PATH="$hg_stub_dir:$PATH" "$SCRIPT" diff HEAD) || got="failed: $got"
call=$(cat "$hg_stub_dir/diff-call")
if [[ "$got" == $'+edited\nHGPLAIN=1 ! gone.md' && "$call" == "HGPLAIN=1 HGPLAINEXCEPT= diff --git --subrepos --config diff.ignorews=0 \
--config diff.ignorewsamount=0 --config diff.ignorewseol=0 --config diff.ignoreblanklines=0" ]]; then
    pass "prints the diff, then the changed files"
else
    fail "should print the diff, then the changed files" "got: $got, call: $call"
fi

echo "test: ls-files lists untracked files separated by NUL"
if got=$(cd "$hg_stub_dir" && PATH="$hg_stub_dir:$PATH" "$SCRIPT" ls-files -z --others --exclude-standard 2>&1 | tr '\0' '|') \
    && [[ "$got" == "HGPLAIN=1 new file.txt|b.txt|" ]]; then
    pass "untracked files come from hg status"
else
    fail "untracked files should come from hg status" "got: $got"
fi

echo "test: diff HEAD and ls-files report a failed hg"
for failing in "HG_STUB_DIFF_EXIT=255 diff HEAD" "HG_STUB_STATUS_EXIT=255 diff HEAD" \
    "HG_STUB_STATUS_EXIT=255 ls-files -z --others --exclude-standard"; do
    # shellcheck disable=SC2086 # the words are separate arguments
    if (cd "$hg_stub_dir" && PATH="$hg_stub_dir:$PATH" env ${failing%% *} "$SCRIPT" ${failing#* } > /dev/null); then
        fail "$failing should fail"
    else
        pass "$failing fails"
    fi
done

echo "test: hash-object changes with the content of the file"
printf 'one\n' > "$hg_stub_dir/-new file.txt"
first=$(cd "$hg_stub_dir" && "$SCRIPT" hash-object -- "-new file.txt") || first=""
again=$(cd "$hg_stub_dir" && "$SCRIPT" hash-object -- "-new file.txt") || again=""
printf 'two\n' > "$hg_stub_dir/-new file.txt"
second=$(cd "$hg_stub_dir" && "$SCRIPT" hash-object -- "-new file.txt") || second=""
if [[ -n "$first" && "$first" == "$again" && -n "$second" && "$first" != "$second" ]]; then
    pass "the hash is stable and follows the content"
else
    fail "the hash should be stable and follow the content" "got: $first, $again, $second"
fi

echo "test: hash-object fails for a file that is gone"
if (cd "$hg_stub_dir" && "$SCRIPT" hash-object -- gone.txt > /dev/null 2>&1); then
    fail "hash-object of a missing file should fail"
else
    pass "hash-object of a missing file fails"
fi

echo "test: ls-files and hash-object refuse other arguments"
for args in "ls-files --others" "hash-object -w a.txt" "hash-object -- a.txt b.txt"; do
    # shellcheck disable=SC2086 # the words are separate arguments
    if got=$(cd "$hg_stub_dir" && PATH="$hg_stub_dir:$PATH" "$SCRIPT" $args 2>&1); then
        fail "$args should fail" "got: $got"
    elif [[ "$got" == "hg2git: ${args%% *}: unsupported arguments: ${args#* }" ]]; then
        pass "$args is refused"
    else
        fail "$args should name the unsupported arguments" "got: $got"
    fi
done

echo "test: status --porcelain reports a failed hg status"
if got=$(cd "$hg_stub_dir" && HG_STUB_STATUS_STDERR="abort: invalid pattern" HG_STUB_STATUS_EXIT=255 \
    PATH="$hg_stub_dir:$PATH" "$SCRIPT" status --porcelain 2>&1); then
    fail "a failed hg status should fail the command" "got: $got"
elif [[ "$got" == "abort: invalid pattern" ]]; then
    pass "a failed hg status fails the command and keeps the reason"
else
    fail "a failed hg status should keep the reason" "got: $got"
fi

echo "test: status --porcelain keeps an hg warning out of the file list"
if got=$(cd "$hg_stub_dir" && HG_STUB_STATUS_STDERR="data: Permission denied" \
    PATH="$hg_stub_dir:$PATH" "$SCRIPT" status --porcelain 2> status-stderr) \
    && [[ "$got" == " M plan.md" && "$(cat "$hg_stub_dir/status-stderr")" == "data: Permission denied" ]]; then
    pass "a warning goes to stderr and the changed file to stdout"
else
    fail "a warning should go to stderr and the changed file to stdout" "got: $got"
fi
rm -r "$hg_stub_dir"

# find an hg repo in parent directories
HG_REPO=""
dir="$(pwd)"
while [[ "$dir" != "/" ]]; do
    if [[ -d "$dir/.hg" ]]; then
        HG_REPO="$dir"
        break
    fi
    dir="$(dirname "$dir")"
done

if [[ -z "$HG_REPO" ]]; then
    echo "SKIP: no hg repo found, skipping live tests"
    echo "results: $passed passed, $failed failed, $total total"
    if [[ $failed -gt 0 ]]; then
        exit 1
    fi
    exit 0
fi

echo "running hg2git.sh tests against $HG_REPO"
echo ""

# ---------------------------------------------------------------------------
# test rev-parse --show-toplevel
# ---------------------------------------------------------------------------
echo "test: rev-parse --show-toplevel"
toplevel=$(cd "$HG_REPO" && "$SCRIPT" rev-parse --show-toplevel 2>&1) || true
if [[ -n "$toplevel" && -d "$toplevel" ]]; then
    pass "returns non-empty path: $toplevel"
else
    fail "returned empty or invalid path" "got: $toplevel"
fi

# ---------------------------------------------------------------------------
# test rev-parse HEAD
# ---------------------------------------------------------------------------
echo "test: rev-parse HEAD"
head_hash=$(cd "$HG_REPO" && "$SCRIPT" rev-parse HEAD 2>&1) || true
if [[ "$head_hash" =~ ^[0-9a-f]{40}$ ]]; then
    pass "returns valid 40-char hex hash"
else
    fail "expected 40-char hex hash" "got: $head_hash"
fi

# ---------------------------------------------------------------------------
# test symbolic-ref --short HEAD
# ---------------------------------------------------------------------------
echo "test: symbolic-ref --short HEAD"
branch=$(cd "$HG_REPO" && "$SCRIPT" symbolic-ref --short HEAD 2>&1) || true
phase=$(cd "$HG_REPO" && hg log -r . --template '{phase}' 2>/dev/null) || true
if [[ "$phase" == "draft" ]]; then
    # on draft phase, should NOT return "master"
    if [[ "$branch" != "master" && -n "$branch" ]]; then
        pass "draft phase returns non-master value: $branch"
    else
        fail "draft phase should not return master" "got: $branch"
    fi
elif [[ "$phase" == "public" ]]; then
    if [[ "$branch" == "master" ]]; then
        pass "public phase returns master"
    else
        fail "public phase should return master" "got: $branch"
    fi
else
    fail "unexpected phase" "got: $phase"
fi

# ---------------------------------------------------------------------------
# test symbolic-ref refs/remotes/origin/HEAD (should fail)
# ---------------------------------------------------------------------------
echo "test: symbolic-ref refs/remotes/origin/HEAD"
if cd "$HG_REPO" && "$SCRIPT" symbolic-ref refs/remotes/origin/HEAD 2>/dev/null; then
    fail "should exit non-zero for remote refs"
else
    pass "exits non-zero (no remote refs in hg)"
fi

# ---------------------------------------------------------------------------
# test status --porcelain format
# ---------------------------------------------------------------------------
echo "test: status --porcelain"
status_output=$(cd "$HG_REPO" && "$SCRIPT" status --porcelain 2>&1) || true
if [[ -n "$status_output" ]]; then
    # check that each line matches 2-char XY format: "XY path"
    bad_lines=0
    while IFS= read -r line; do
        [[ -z "$line" ]] && continue
        if [[ ! "$line" =~ ^.{2}\ .+ ]]; then
            bad_lines=$((bad_lines + 1))
            echo "        bad line: $line"
        fi
    done <<< "$status_output"
    if [[ $bad_lines -eq 0 ]]; then
        pass "all lines match 2-char XY format"
    else
        fail "$bad_lines lines don't match expected format"
    fi
else
    pass "empty status output (clean worktree or no output)"
fi

# ---------------------------------------------------------------------------
# test commit phase detection
# ---------------------------------------------------------------------------
echo "test: commit phase detection"
current_phase=$(cd "$HG_REPO" && hg log -r . --template '{phase}' 2>/dev/null) || true
if [[ "$current_phase" == "draft" || "$current_phase" == "public" ]]; then
    pass "phase detection returns valid value: $current_phase"
else
    fail "unexpected phase value" "got: $current_phase"
fi

# ---------------------------------------------------------------------------
# test check-ignore on non-existent path
# ---------------------------------------------------------------------------
echo "test: check-ignore on non-existent path"
nonexistent_path=".ralphex/progress/progress-test-nonexistent-$(date +%s).txt"
if cd "$HG_REPO" && "$SCRIPT" check-ignore -q -- "$nonexistent_path" 2>/dev/null; then
    pass "check-ignore on non-existent path exits 0 (matched ignore pattern)"
else
    exit_code=$?
    if [[ $exit_code -eq 1 ]]; then
        pass "check-ignore on non-existent path exits 1 (not ignored, did not crash)"
    else
        fail "check-ignore crashed with unexpected exit code" "got: $exit_code"
    fi
fi

# ---------------------------------------------------------------------------
# test worktree exits 1 with error message
# ---------------------------------------------------------------------------
echo "test: worktree add exits with error"
worktree_stderr=$(cd "$HG_REPO" && "$SCRIPT" worktree add /tmp/test-wt 2>&1) || true
if grep -q "worktree not supported" <<< "$worktree_stderr"; then
    pass "worktree outputs error message to stderr"
else
    fail "worktree should output 'not supported' error" "got: $worktree_stderr"
fi

# verify exit code
if cd "$HG_REPO" && "$SCRIPT" worktree add /tmp/test-wt 2>/dev/null; then
    fail "worktree should exit non-zero"
else
    pass "worktree exits non-zero"
fi

# ---------------------------------------------------------------------------
# test unsupported command
# ---------------------------------------------------------------------------
echo "test: unsupported command"
if cd "$HG_REPO" && "$SCRIPT" nonsense 2>/dev/null; then
    fail "unsupported command should exit non-zero"
else
    pass "unsupported command exits non-zero"
fi

# ---------------------------------------------------------------------------
# summary
# ---------------------------------------------------------------------------
echo ""
echo "results: $passed passed, $failed failed, $total total"

if [[ $failed -gt 0 ]]; then
    exit 1
fi
