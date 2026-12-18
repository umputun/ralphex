#!/usr/bin/env bash
# pi-as-claude_test.sh — tests for pi-as-claude.sh wrapper.
#
# run from the ralphex directory:
#   bash scripts/pi-as-claude/pi-as-claude_test.sh
#
# requires: jq, bash

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WRAPPER="$SCRIPT_DIR/pi-as-claude.sh"
TMPDIR_TEST=$(mktemp -d)
# exported so the wrapper and the mock pi subprocess inherit it without a
# redundant inline env assignment at every call site (avoids SC2097/SC2098)
export TMPDIR_TEST
unset PI_PROVIDER PI_MODEL PI_THINKING PI_VERBOSE PI_EXTRA_ARGS
trap 'rm -rf "$TMPDIR_TEST"' EXIT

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

# create a mock pi script that records its arguments and emits predefined stdout.
# MOCK_STDOUT_FILE: file containing text to emit on stdout
# MOCK_STDERR_FILE: file containing text to emit on stderr
# MOCK_EXIT_CODE:   exit code to return (default 0)
# pi_args:          arguments written to $TMPDIR_TEST/pi_args
# pi_prompt:        stdin captured to $TMPDIR_TEST/pi_prompt (the prompt arrives
#                   via stdin now, not as a positional arg)
create_mock_pi() {
    local mock_script="$TMPDIR_TEST/pi"
    cat > "$mock_script" << 'MOCK_EOF'
#!/usr/bin/env bash
echo "$@" > "$TMPDIR_TEST/pi_args"
# capture stdin (the prompt) separately for assertions
cat > "$TMPDIR_TEST/pi_prompt"

if [[ -n "${MOCK_STDOUT_FILE:-}" && -f "$MOCK_STDOUT_FILE" ]]; then
    cat "$MOCK_STDOUT_FILE"
fi
if [[ -n "${MOCK_STDERR_FILE:-}" && -f "$MOCK_STDERR_FILE" ]]; then
    cat "$MOCK_STDERR_FILE" >&2
fi
exit "${MOCK_EXIT_CODE:-0}"
MOCK_EOF
    chmod +x "$mock_script"
    echo "$mock_script"
}

create_mock_pi > /dev/null

# minimal valid pi event stream: one assistant text delta produces output.
cat > "$TMPDIR_TEST/minimal_events.txt" << 'EOF'
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"hello"}}
{"type":"turn_end"}
EOF

run_wrapper() {
    # helper: run wrapper with mock pi on PATH; args forwarded to wrapper
    MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
        PATH="$TMPDIR_TEST:$PATH" \
        bash "$WRAPPER" "$@"
}

echo "running pi-as-claude.sh tests"
echo ""

# ---------------------------------------------------------------------------
# test: pi launched with --mode json --print and prompt delivered via stdin
# ---------------------------------------------------------------------------
echo "test: pi invocation flags"

rm -f "$TMPDIR_TEST/pi_args" "$TMPDIR_TEST/pi_prompt"
run_wrapper -p "test prompt" >/dev/null 2>&1

recorded=$(cat "$TMPDIR_TEST/pi_args")
if grep -q -- "--mode json" <<< "$recorded"; then
    pass "pi invoked with --mode json"
else
    fail "pi not invoked with --mode json" "args: $recorded"
fi

if grep -q -- "--print" <<< "$recorded"; then
    pass "pi invoked with --print"
else
    fail "pi not invoked with --print" "args: $recorded"
fi

if [[ "$(cat "$TMPDIR_TEST/pi_prompt")" == "test prompt" ]]; then
    pass "prompt delivered via stdin"
else
    fail "prompt not delivered via stdin" "got: $(cat "$TMPDIR_TEST/pi_prompt")"
fi

# the prompt must NOT appear on argv (avoids the per-arg length cap)
if grep -q -- "test prompt" <<< "$recorded"; then
    fail "prompt leaked onto argv" "args: $recorded"
else
    pass "prompt absent from argv"
fi

# ---------------------------------------------------------------------------
# test: --model flag forwarded to pi --model
# ---------------------------------------------------------------------------
echo "test: --model forwarding"

rm -f "$TMPDIR_TEST/pi_args"
run_wrapper --model "anthropic/claude-x" -p "test prompt" >/dev/null 2>&1

recorded=$(cat "$TMPDIR_TEST/pi_args")
if grep -q -- "--model anthropic/claude-x" <<< "$recorded"; then
    pass "--model forwarded to pi"
else
    fail "--model not forwarded" "args: $recorded"
fi

# ---------------------------------------------------------------------------
# test: PI_MODEL env used when --model flag absent
# ---------------------------------------------------------------------------
echo "test: PI_MODEL env"

rm -f "$TMPDIR_TEST/pi_args"
MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
    PI_MODEL="google/gemini-x" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" >/dev/null 2>&1

recorded=$(cat "$TMPDIR_TEST/pi_args")
if grep -q -- "--model google/gemini-x" <<< "$recorded"; then
    pass "PI_MODEL used as --model when flag absent"
else
    fail "PI_MODEL not used" "args: $recorded"
fi

# --model flag wins over PI_MODEL
rm -f "$TMPDIR_TEST/pi_args"
MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
    PI_MODEL="google/gemini-x" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" --model "anthropic/claude-x" -p "test prompt" >/dev/null 2>&1

recorded=$(cat "$TMPDIR_TEST/pi_args")
if grep -q -- "--model anthropic/claude-x" <<< "$recorded" && ! grep -q -- "google/gemini-x" <<< "$recorded"; then
    pass "--model flag overrides PI_MODEL"
else
    fail "--model did not override PI_MODEL" "args: $recorded"
fi

# no --model when neither flag nor env set
rm -f "$TMPDIR_TEST/pi_args"
run_wrapper -p "test prompt" >/dev/null 2>&1
recorded=$(cat "$TMPDIR_TEST/pi_args")
if grep -q -- "--model" <<< "$recorded"; then
    fail "--model present when no model configured" "args: $recorded"
else
    pass "--model omitted when no model configured"
fi

# ---------------------------------------------------------------------------
# test: PI_PROVIDER env forwarded as --provider
# ---------------------------------------------------------------------------
echo "test: PI_PROVIDER env"

rm -f "$TMPDIR_TEST/pi_args"
MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
    PI_PROVIDER="anthropic" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" >/dev/null 2>&1

recorded=$(cat "$TMPDIR_TEST/pi_args")
if grep -q -- "--provider anthropic" <<< "$recorded"; then
    pass "PI_PROVIDER forwarded as --provider"
else
    fail "PI_PROVIDER not forwarded" "args: $recorded"
fi

# no --provider when env unset
rm -f "$TMPDIR_TEST/pi_args"
run_wrapper -p "test prompt" >/dev/null 2>&1
recorded=$(cat "$TMPDIR_TEST/pi_args")
if grep -q -- "--provider" <<< "$recorded"; then
    fail "--provider present when PI_PROVIDER unset" "args: $recorded"
else
    pass "--provider omitted when PI_PROVIDER unset"
fi

# ---------------------------------------------------------------------------
# test: PI_EXTRA_ARGS appended verbatim (word-split); no positional prompt follows
# ---------------------------------------------------------------------------
echo "test: PI_EXTRA_ARGS passthrough"

rm -f "$TMPDIR_TEST/pi_args"
MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
    PI_EXTRA_ARGS="--nolo-mode full" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" >/dev/null 2>&1

recorded=$(cat "$TMPDIR_TEST/pi_args")
if grep -q -- "--nolo-mode full" <<< "$recorded"; then
    pass "PI_EXTRA_ARGS appended to pi invocation"
else
    fail "PI_EXTRA_ARGS not appended" "args: $recorded"
fi

# no positional prompt is appended after the extra args anymore (prompt is on stdin)
if grep -q -- "test prompt" <<< "$recorded"; then
    fail "prompt leaked onto argv after PI_EXTRA_ARGS" "args: $recorded"
else
    pass "no positional prompt appended after PI_EXTRA_ARGS"
fi

# no stray args when PI_EXTRA_ARGS unset
rm -f "$TMPDIR_TEST/pi_args"
run_wrapper -p "test prompt" >/dev/null 2>&1
recorded=$(cat "$TMPDIR_TEST/pi_args")
if grep -q -- "--nolo-mode" <<< "$recorded"; then
    fail "extra args present when PI_EXTRA_ARGS unset" "args: $recorded"
else
    pass "no extra args when PI_EXTRA_ARGS unset"
fi

# whitespace-only PI_EXTRA_ARGS must not crash under `set -u` on bash 3.2:
# it yields an empty array after `read`, and expanding it would be an unbound-var error.
rm -f "$TMPDIR_TEST/pi_args"
if MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
    PI_EXTRA_ARGS="   " \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" >/dev/null 2>&1; then
    pass "whitespace-only PI_EXTRA_ARGS does not crash"
else
    fail "whitespace-only PI_EXTRA_ARGS crashed the wrapper" "exit: $?"
fi

# ---------------------------------------------------------------------------
# test: --effort → --thinking mapping (passthrough levels)
# ---------------------------------------------------------------------------
echo "test: effort to thinking mapping"

for level in off minimal low medium high xhigh max; do
    rm -f "$TMPDIR_TEST/pi_args"
    run_wrapper --effort "$level" -p "test prompt" >/dev/null 2>&1
    recorded=$(cat "$TMPDIR_TEST/pi_args")
    if grep -q -- "--thinking $level" <<< "$recorded"; then
        pass "effort '$level' mapped to --thinking $level"
    else
        fail "effort '$level' not mapped" "args: $recorded"
    fi
done

# an unrecognized effort value passes through verbatim (pi validates it).
rm -f "$TMPDIR_TEST/pi_args"
run_wrapper --effort weird-level -p "test prompt" >/dev/null 2>&1
recorded=$(cat "$TMPDIR_TEST/pi_args")
if grep -q -- "--thinking weird-level" <<< "$recorded"; then
    pass "unrecognized effort value passed through to --thinking"
else
    fail "unrecognized effort value not passed through" "args: $recorded"
fi

# ---------------------------------------------------------------------------
# test: PI_THINKING env used when --effort flag absent
# ---------------------------------------------------------------------------
echo "test: PI_THINKING env"

rm -f "$TMPDIR_TEST/pi_args"
MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
    PI_THINKING="medium" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" >/dev/null 2>&1

recorded=$(cat "$TMPDIR_TEST/pi_args")
if grep -q -- "--thinking medium" <<< "$recorded"; then
    pass "PI_THINKING used as --thinking when flag absent"
else
    fail "PI_THINKING not used" "args: $recorded"
fi

# --effort flag wins over PI_THINKING
rm -f "$TMPDIR_TEST/pi_args"
MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
    PI_THINKING="medium" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" --effort high -p "test prompt" >/dev/null 2>&1

recorded=$(cat "$TMPDIR_TEST/pi_args")
if grep -q -- "--thinking high" <<< "$recorded" && ! grep -q -- "--thinking medium" <<< "$recorded"; then
    pass "--effort overrides PI_THINKING"
else
    fail "--effort did not override PI_THINKING" "args: $recorded"
fi

# no --thinking when neither set
rm -f "$TMPDIR_TEST/pi_args"
run_wrapper -p "test prompt" >/dev/null 2>&1
recorded=$(cat "$TMPDIR_TEST/pi_args")
if grep -q -- "--thinking" <<< "$recorded"; then
    fail "--thinking present when no effort configured" "args: $recorded"
else
    pass "--thinking omitted when no effort configured"
fi

# ---------------------------------------------------------------------------
# test: prompt via -p flag produces output
# ---------------------------------------------------------------------------
echo "test: prompt via -p flag"

output=$(run_wrapper -p "test prompt" 2>/dev/null)
if grep -q '"content_block_delta"' <<< "$output"; then
    pass "-p prompt produces output"
else
    fail "-p prompt produced no output" "got: $output"
fi

# ---------------------------------------------------------------------------
# test: prompt via stdin (primary path used by ralphex)
# ---------------------------------------------------------------------------
echo "test: prompt via stdin"

output=$(echo "prompt from stdin" | MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" --dangerously-skip-permissions --output-format stream-json 2>/dev/null)

if grep -q '"content_block_delta"' <<< "$output"; then
    pass "stdin prompt produces output"
else
    fail "stdin prompt produced no output" "got: $output"
fi

if [[ "$(cat "$TMPDIR_TEST/pi_prompt")" == "prompt from stdin" ]]; then
    pass "stdin prompt forwarded to pi via stdin"
else
    fail "stdin prompt not forwarded to pi" "got: $(cat "$TMPDIR_TEST/pi_prompt")"
fi

# ---------------------------------------------------------------------------
# test: missing prompt exits with error
# ---------------------------------------------------------------------------
echo "test: missing prompt error"

set +e
PATH="$TMPDIR_TEST:$PATH" bash "$WRAPPER" </dev/null 2>"$TMPDIR_TEST/no_prompt_err"
no_prompt_exit=$?
set -e

if [[ $no_prompt_exit -ne 0 ]]; then
    pass "exits non-zero without prompt"
else
    fail "should exit non-zero without prompt" "got exit code 0"
fi

if grep -q "no prompt provided" "$TMPDIR_TEST/no_prompt_err"; then
    pass "error message mentions missing prompt"
else
    fail "no error about missing prompt" "stderr: $(cat "$TMPDIR_TEST/no_prompt_err")"
fi

# ---------------------------------------------------------------------------
# test: unknown flags ignored gracefully
# ---------------------------------------------------------------------------
echo "test: unknown flags ignored"

output=$(run_wrapper --dangerously-skip-permissions --output-format stream-json --verbose -p "test prompt" 2>/dev/null)
if grep -q '"content_block_delta"' <<< "$output"; then
    pass "unknown flags ignored, output produced normally"
else
    fail "wrapper failed with unknown flags" "got: $output"
fi

# ---------------------------------------------------------------------------
# test: pi not found exits with error
# ---------------------------------------------------------------------------
echo "test: pi not found"

set +e
no_pi_bin="$TMPDIR_TEST/no_pi_bin"
mkdir -p "$no_pi_bin"
for tool in jq bash mktemp mkfifo cat rm kill env; do
    tool_path=$(command -v "$tool" 2>/dev/null) && ln -sf "$tool_path" "$no_pi_bin/$tool"
done
PATH="$no_pi_bin" bash "$WRAPPER" -p "test prompt" 2>"$TMPDIR_TEST/no_pi_err"
no_pi_exit=$?
rm -r "$no_pi_bin"
set -e

if [[ $no_pi_exit -ne 0 ]]; then
    pass "exits non-zero when pi not found"
else
    fail "should exit non-zero when pi not found" "got exit code 0"
fi

if grep -q "pi is required" "$TMPDIR_TEST/no_pi_err"; then
    pass "error message mentions pi requirement"
else
    fail "no error about missing pi" "stderr: $(cat "$TMPDIR_TEST/no_pi_err")"
fi

# ---------------------------------------------------------------------------
# test: jq not found exits with error (jq guard precedes the pi guard)
# ---------------------------------------------------------------------------
echo "test: jq not found"

set +e
no_jq_bin="$TMPDIR_TEST/no_jq_bin"
mkdir -p "$no_jq_bin"
for tool in bash mktemp mkfifo cat rm kill env; do
    tool_path=$(command -v "$tool" 2>/dev/null) && ln -sf "$tool_path" "$no_jq_bin/$tool"
done
# include a pi so the failure is attributable to jq, not a missing pi
ln -sf "$TMPDIR_TEST/pi" "$no_jq_bin/pi"
PATH="$no_jq_bin" bash "$WRAPPER" -p "test prompt" 2>"$TMPDIR_TEST/no_jq_err"
no_jq_exit=$?
rm -r "$no_jq_bin"
set -e

if [[ $no_jq_exit -ne 0 ]]; then
    pass "exits non-zero when jq not found"
else
    fail "should exit non-zero when jq not found" "got exit code 0"
fi

if grep -q "jq is required" "$TMPDIR_TEST/no_jq_err"; then
    pass "error message mentions jq requirement"
else
    fail "no error about missing jq" "stderr: $(cat "$TMPDIR_TEST/no_jq_err")"
fi

# ---------------------------------------------------------------------------
# test: message_update text_delta translated to content_block_delta
# ---------------------------------------------------------------------------
echo "test: text_delta translation"

cat > "$TMPDIR_TEST/text_events.jsonl" << 'EOF'
{"type":"session","sessionId":"abc"}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"hello world"}}
{"type":"turn_end"}
EOF

output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/text_events.jsonl" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)

# skipped events emit empty keepalive deltas, so select the first non-empty one
text_line=$(echo "$output" | grep '"content_block_delta"' | jq -c 'select(.delta.text != "")' | head -1)
if echo "$text_line" | jq -e '.delta.text == "hello world\n"' >/dev/null 2>&1; then
    pass "text_delta translated to content_block_delta with trailing newline"
else
    fail "text_delta not translated correctly" "got: $output"
fi

# session header is skipped (not emitted as a delta)
if grep -q "abc" <<< "$output"; then
    fail "session header leaked into output" "got: $output"
else
    pass "session header skipped"
fi

# ---------------------------------------------------------------------------
# test: turn_end / agent_end translated to result
# ---------------------------------------------------------------------------
echo "test: terminal result event"

# the wrapper always emits a fallback result, so a single result event would pass even
# if turn_end/agent_end translation were broken. assert the COUNT instead: a stream with
# a terminal event yields 2 results (translated + fallback), a stream without yields 1.
# re-run against a dedicated fixture so this section does not depend on the previous one.
cat > "$TMPDIR_TEST/turnend_events.jsonl" << 'EOF'
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"hello"}}
{"type":"turn_end"}
EOF
output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/turnend_events.jsonl" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)
turn_results=$(echo "$output" | grep -c '"result"')
if [[ "$turn_results" -eq 2 ]]; then
    pass "turn_end produces its own result event (2 total with fallback)"
else
    fail "turn_end did not produce a distinct result event" "expected 2 results, got $turn_results: $output"
fi

cat > "$TMPDIR_TEST/agentend_events.jsonl" << 'EOF'
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"done"}}
{"type":"agent_end"}
EOF
output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/agentend_events.jsonl" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)
agentend_results=$(echo "$output" | grep -c '"result"')
if [[ "$agentend_results" -eq 2 ]]; then
    pass "agent_end produces its own result event (2 total with fallback)"
else
    fail "agent_end did not produce a distinct result event" "expected 2 results, got $agentend_results: $output"
fi

# a stream with no terminal event yields exactly one (the fallback) result.
cat > "$TMPDIR_TEST/noterminal_results.jsonl" << 'EOF'
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"text only"}}
EOF
output_noterm=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/noterminal_results.jsonl" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)
noterm_results=$(echo "$output_noterm" | grep -c '"result"')
if [[ "$noterm_results" -eq 1 ]]; then
    pass "no terminal event yields exactly one (fallback) result"
else
    fail "unexpected result count without terminal event" "expected 1, got $noterm_results: $output_noterm"
fi

# agentic multi-turn sessions emit one turn_end per turn: text from every turn
# must survive, with one result per turn plus the fallback (N+1 total).
cat > "$TMPDIR_TEST/multiturn_events.jsonl" << 'EOF'
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"first turn"}}
{"type":"turn_end"}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"second turn"}}
{"type":"turn_end"}
EOF
output_multi=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/multiturn_events.jsonl" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)
multi_results=$(echo "$output_multi" | grep -c '"result"')
if grep -q "first turn" <<< "$output_multi" && grep -q "second turn" <<< "$output_multi" \
    && [[ "$multi_results" -eq 3 ]]; then
    pass "multi-turn stream preserves text from all turns (N+1 results)"
else
    fail "multi-turn stream mishandled" "results: $multi_results, got: $output_multi"
fi

# ---------------------------------------------------------------------------
# test: tool execution events skipped by default (PI_VERBOSE=0)
# ---------------------------------------------------------------------------
echo "test: tool events skipped by default"

cat > "$TMPDIR_TEST/tool_events.jsonl" << 'EOF'
{"type":"tool_execution_start","toolName":"bash"}
{"type":"tool_execution_update","toolName":"bash"}
{"type":"tool_execution_end","toolName":"bash"}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"agent text"}}
{"type":"turn_end"}
EOF

output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/tool_events.jsonl" \
    PI_VERBOSE=0 \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)

if grep -q "agent text" <<< "$output"; then
    pass "assistant text emitted with tool events present"
else
    fail "assistant text missing" "got: $output"
fi

if grep -q "\[tool\]" <<< "$output"; then
    fail "tool events leaked (PI_VERBOSE=0)" "got: $output"
else
    pass "tool events skipped (PI_VERBOSE=0)"
fi

# suppressed events must still emit empty keepalive deltas: ralphex's idle_timeout
# resets on every wrapper stdout line, so a silent long tool execution would
# otherwise kill a healthy session. the fixture has 3 tool events -> 3 keepalives.
keepalives=$(echo "$output" | grep '"content_block_delta"' | jq -c 'select(.delta.text == "")' | wc -l | tr -d ' ')
if [[ "$keepalives" -eq 3 ]]; then
    pass "suppressed tool events emit empty keepalive deltas"
else
    fail "expected 3 keepalive deltas for 3 suppressed tool events" "got $keepalives: $output"
fi

# ---------------------------------------------------------------------------
# test: tool execution events included when PI_VERBOSE=1
# ---------------------------------------------------------------------------
echo "test: tool events included (PI_VERBOSE=1)"

output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/tool_events.jsonl" \
    PI_VERBOSE=1 \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)

if grep -q "tool_execution_start" <<< "$output" && grep -q "bash" <<< "$output"; then
    pass "tool events included when PI_VERBOSE=1"
else
    fail "tool events not included (PI_VERBOSE=1)" "got: $output"
fi

# a verbose tool line must NOT flush a partially buffered assistant line: flushing
# mid-line would split a buffered <<<RALPHEX:...>>> signal across blocks, the
# exact failure the line buffering exists to prevent.
cat > "$TMPDIR_TEST/tool_split_events.jsonl" << 'EOF'
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"<<<RALPHEX:ALL"}}
{"type":"tool_execution_start","toolName":"bash"}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"_TASKS_DONE>>>"}}
{"type":"turn_end"}
EOF
output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/tool_split_events.jsonl" \
    PI_VERBOSE=1 \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)
if echo "$output" | grep '"content_block_delta"' \
    | jq -e 'select(.delta.text | contains("<<<RALPHEX:ALL_TASKS_DONE>>>"))' >/dev/null 2>&1; then
    pass "verbose tool event does not split a buffered signal"
else
    fail "verbose tool event split a buffered signal across blocks" "got: $output"
fi

# ---------------------------------------------------------------------------
# test: invalid PI_VERBOSE warns and falls back to 0 (tool events suppressed)
# ---------------------------------------------------------------------------
echo "test: invalid PI_VERBOSE falls back to 0"

MOCK_STDOUT_FILE="$TMPDIR_TEST/tool_events.jsonl" \
    PI_VERBOSE=banana \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>"$TMPDIR_TEST/verbose_err" >"$TMPDIR_TEST/verbose_out"
if grep -qi "PI_VERBOSE must be 0 or 1" "$TMPDIR_TEST/verbose_err"; then
    pass "invalid PI_VERBOSE prints warning"
else
    fail "no warning for invalid PI_VERBOSE" "stderr: $(cat "$TMPDIR_TEST/verbose_err")"
fi
if grep -q "\[tool\]" "$TMPDIR_TEST/verbose_out"; then
    fail "tool events leaked with invalid PI_VERBOSE (should default to 0)" "got: $(cat "$TMPDIR_TEST/verbose_out")"
else
    pass "invalid PI_VERBOSE defaults to 0 (tool events suppressed)"
fi

# ---------------------------------------------------------------------------
# test: invalid JSON lines do not abort translation
# ---------------------------------------------------------------------------
echo "test: invalid JSON tolerated"

# scalar/array JSON lines and non-object event fields must be tolerated too:
# indexing a scalar aborts jq, which would silently truncate the whole stream.
cat > "$TMPDIR_TEST/garbage_events.jsonl" << 'EOF'
not json at all
123
"a bare json string"
[1,2,3]
{"type":"message_update","assistantMessageEvent":"not an object"}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"after garbage"}}
{"type":"turn_end"}
EOF

output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/garbage_events.jsonl" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)

if grep -q "after garbage" <<< "$output"; then
    pass "translation continues past invalid JSON lines"
else
    fail "invalid JSON aborted translation" "got: $output"
fi

# ---------------------------------------------------------------------------
# test: always emits a terminal result even without turn_end/agent_end
# ---------------------------------------------------------------------------
echo "test: fallback result event"

cat > "$TMPDIR_TEST/noturn_events.jsonl" << 'EOF'
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"partial"}}
EOF

output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/noturn_events.jsonl" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)

last_line=$(echo "$output" | tail -1)
if echo "$last_line" | jq -e '.type == "result"' >/dev/null 2>&1; then
    pass "fallback result emitted when no turn_end/agent_end"
else
    fail "no fallback result event" "got: $output"
fi

# the unterminated final delta must be flushed by the __eof__ sentinel, not dropped:
# assert the buffered "partial" text actually surfaces as a content_block_delta.
if echo "$output" | jq -e 'select(.type == "content_block_delta") | .delta.text == "partial\n"' >/dev/null 2>&1; then
    pass "unterminated final line flushed on eof"
else
    fail "buffered partial line dropped on eof" "got: $output"
fi

# ---------------------------------------------------------------------------
# test: review prompt detection prepends pi adapter text
# ---------------------------------------------------------------------------
echo "test: review-prompt adapter injection"

rm -f "$TMPDIR_TEST/pi_prompt"
MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "please review <<<RALPHEX:REVIEW_DONE>>>" >/dev/null 2>&1

sent_prompt=$(cat "$TMPDIR_TEST/pi_prompt")
if grep -q "Ralphex review adapter for pi" <<< "$sent_prompt"; then
    pass "review adapter text prepended for review prompts"
else
    fail "review adapter text not prepended" "got: $sent_prompt"
fi

# original review signal preserved in the prompt passed to pi
if grep -q "<<<RALPHEX:REVIEW_DONE>>>" <<< "$sent_prompt"; then
    pass "REVIEW_DONE signal preserved in adapted prompt"
else
    fail "REVIEW_DONE signal lost" "got: $sent_prompt"
fi

# non-review prompts are NOT adapted
rm -f "$TMPDIR_TEST/pi_prompt"
run_wrapper -p "just a task prompt" >/dev/null 2>&1
sent_prompt=$(cat "$TMPDIR_TEST/pi_prompt")
if grep -q "Ralphex review adapter" <<< "$sent_prompt"; then
    fail "adapter wrongly injected for non-review prompt" "got: $sent_prompt"
else
    pass "non-review prompt left unmodified"
fi

# ---------------------------------------------------------------------------
# test: signal passthrough in assistant text
# ---------------------------------------------------------------------------
echo "test: signal passthrough"

cat > "$TMPDIR_TEST/signal_events.jsonl" << 'EOF'
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"<<<RALPHEX:ALL_TASKS_DONE>>>"}}
{"type":"turn_end"}
EOF

output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/signal_events.jsonl" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)

if grep -q "<<<RALPHEX:ALL_TASKS_DONE>>>" <<< "$output"; then
    pass "ralphex signal preserved in translated output"
else
    fail "ralphex signal lost in translation" "got: $output"
fi

# ---------------------------------------------------------------------------
# test: a signal split across token-level deltas reassembles into ONE block.
# pi streams assistant text token-by-token; ralphex's per-block detectSignal can
# only match a <<<RALPHEX:...>>> signal if the whole signal lands in a single
# content_block_delta. this is the core reason the wrapper buffers deltas into lines.
# ---------------------------------------------------------------------------
echo "test: signal split across token deltas reassembled into one block"

cat > "$TMPDIR_TEST/split_signal_events.jsonl" << 'EOF'
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"<<<"}}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"RALPHEX"}}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":":ALL"}}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"_TASKS_DONE"}}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":">>>"}}
{"type":"turn_end"}
EOF

output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/split_signal_events.jsonl" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)

# the complete signal must appear within a single emitted content_block_delta line,
# exactly as ralphex's detectSignal (strings.Contains on one block) would see it.
if echo "$output" | grep '"content_block_delta"' \
    | jq -e 'select(.delta.text | contains("<<<RALPHEX:ALL_TASKS_DONE>>>"))' >/dev/null 2>&1; then
    pass "split signal reassembled into a single content_block_delta"
else
    fail "split signal not reassembled into one block" "got: $output"
fi

# ---------------------------------------------------------------------------
# test: token-level deltas join without per-token newlines (no garbled output).
# ---------------------------------------------------------------------------
echo "test: token deltas joined without per-token newlines"

cat > "$TMPDIR_TEST/token_events.jsonl" << 'EOF'
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"The"}}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":" quick"}}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":" brown fox"}}
{"type":"turn_end"}
EOF

output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/token_events.jsonl" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)

if echo "$output" | grep '"content_block_delta"' \
    | jq -e 'select(.delta.text == "The quick brown fox\n")' >/dev/null 2>&1; then
    pass "token deltas joined into a single line without internal newlines"
else
    fail "token deltas garbled with per-token newlines" "got: $output"
fi

# multi-line assistant text flushes each complete line as its own block.
echo "test: embedded newlines split into separate line blocks"

cat > "$TMPDIR_TEST/multiline_events.jsonl" << 'EOF'
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"line one\nline"}}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":" two"}}
{"type":"turn_end"}
EOF

output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/multiline_events.jsonl" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)

line_one=$(echo "$output" | grep '"content_block_delta"' \
    | jq -rc 'select(.delta.text == "line one\n") | .delta.text' 2>/dev/null)
line_two=$(echo "$output" | grep '"content_block_delta"' \
    | jq -rc 'select(.delta.text == "line two\n") | .delta.text' 2>/dev/null)
if [[ -n "$line_one" && -n "$line_two" ]]; then
    pass "embedded newline split into separate line blocks"
else
    fail "embedded newline not split correctly" "got: $output"
fi

echo "test: thinking level mismatch warning"

run_with_events() {
    local events="$1"
    shift
    MOCK_STDOUT_FILE="$events" PATH="$TMPDIR_TEST:$PATH" bash "$WRAPPER" "$@" -p "test prompt" 2>/dev/null
}

warning_lines() {
    grep '"content_block_delta"' | jq -r 'select(.delta.text | startswith("warning: pi ran at thinking level")) | .delta.text'
}

cat > "$TMPDIR_TEST/clamped_events.jsonl" << 'EOF2'
{"type":"message_start","message":{"role":"user"}}
{"type":"message_end","message":{"role":"user","thinkingLevel":"low"}}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"first"}}
{"type":"message_end","message":{"role":"assistant","thinkingLevel":"xhigh"}}
{"type":"turn_end"}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"second"}}
{"type":"message_end","message":{"role":"assistant","thinkingLevel":"xhigh"}}
{"type":"agent_end"}
EOF2

warnings=$(run_with_events "$TMPDIR_TEST/clamped_events.jsonl" --effort max | warning_lines)
if [[ "$warnings" == "warning: pi ran at thinking level xhigh, not the requested max" ]]; then
    pass "clamped level reported once across two turns, user message ignored"
else
    fail "clamped level warning wrong" "got: $warnings"
fi

warnings=$(PI_THINKING=max run_with_events "$TMPDIR_TEST/clamped_events.jsonl" | warning_lines)
if [[ "$warnings" == "warning: pi ran at thinking level xhigh, not the requested max" ]]; then
    pass "level requested via PI_THINKING is compared too"
else
    fail "PI_THINKING level not compared" "got: $warnings"
fi

warnings=$(run_with_events "$TMPDIR_TEST/clamped_events.jsonl" --effort xhigh | warning_lines)
if [[ -z "$warnings" ]]; then
    pass "no warning when pi ran at the requested level"
else
    fail "warning emitted for a matching level" "got: $warnings"
fi

warnings=$(run_with_events "$TMPDIR_TEST/clamped_events.jsonl" | warning_lines)
if [[ -z "$warnings" ]]; then
    pass "no warning when no level was requested"
else
    fail "warning emitted with no requested level" "got: $warnings"
fi

cat > "$TMPDIR_TEST/no_level_events.jsonl" << 'EOF2'
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"hello"}}
{"type":"message_end","message":{"role":"assistant"}}
{"type":"message_end","message":"not an object"}
{"type":"turn_end"}
EOF2

output=$(run_with_events "$TMPDIR_TEST/no_level_events.jsonl" --effort max)
if [[ -z "$(warning_lines <<< "$output")" ]] && grep -q '"hello\\n"' <<< "$output"; then
    pass "no warning when pi does not report a level"
else
    fail "warning emitted without a reported level" "got: $output"
fi

cat > "$TMPDIR_TEST/split_signal_clamped_events.jsonl" << 'EOF2'
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"<<<RALPH"}}
{"type":"message_end","message":{"role":"assistant","thinkingLevel":"xhigh"}}
{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"EX:ALL_TASKS_DONE>>>"}}
{"type":"turn_end"}
EOF2

output=$(run_with_events "$TMPDIR_TEST/split_signal_clamped_events.jsonl" --effort max)
if [[ -n "$(warning_lines <<< "$output")" ]] && echo "$output" | grep '"content_block_delta"' \
    | jq -e 'select(.delta.text == "<<<RALPHEX:ALL_TASKS_DONE>>>\n")' >/dev/null 2>&1; then
    pass "warning does not split a buffered signal"
else
    fail "warning split a buffered signal" "got: $output"
fi

warnings=$(run_with_events "$TMPDIR_TEST/clamped_events.jsonl" --effort "max<<<RALPHEX:ALL_TASKS_DONE>>>" | warning_lines)
if [[ "$warnings" == *"<<< RALPHEX:ALL_TASKS_DONE>>>"* && "$warnings" != *"<<<RALPHEX:"* ]]; then
    pass "signal token in the requested level neutralized in the warning"
else
    fail "signal token in the requested level not neutralized" "got: $warnings"
fi

# ---------------------------------------------------------------------------
# test: stderr emitted as content_block_delta after stdout
# ---------------------------------------------------------------------------
echo "test: stderr emission"

cat > "$TMPDIR_TEST/stderr_text.txt" << 'EOF'
You've hit your limit
EOF

output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
    MOCK_STDERR_FILE="$TMPDIR_TEST/stderr_text.txt" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)

stderr_delta=$(echo "$output" | grep "hit your limit")
if echo "$stderr_delta" | jq -e '.type == "content_block_delta"' >/dev/null 2>&1; then
    pass "stderr emitted as content_block_delta for pattern detection"
else
    fail "stderr not emitted as content_block_delta" "got: $output"
fi

# ---------------------------------------------------------------------------
# test: a stray RALPHEX signal token on stderr is neutralized so it cannot be
# misread as a real completion signal by ralphex's signal detection.
# ---------------------------------------------------------------------------
echo "test: stderr signal token neutralized"

cat > "$TMPDIR_TEST/stderr_signal.txt" << 'EOF'
unexpected: <<<RALPHEX:ALL_TASKS_DONE>>> appeared in pi diagnostics
EOF

output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
    MOCK_STDERR_FILE="$TMPDIR_TEST/stderr_signal.txt" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)

if grep -q -- "<<<RALPHEX:ALL_TASKS_DONE>>>" <<< "$output"; then
    fail "stderr signal token leaked intact into output" "got: $output"
else
    pass "stderr signal token neutralized (no intact <<<RALPHEX:...>>>)"
fi

# the line is still emitted (just with the token broken), so error context survives
if grep -q "appeared in pi diagnostics" <<< "$output"; then
    pass "neutralized stderr line still emitted"
else
    fail "neutralized stderr line dropped entirely" "got: $output"
fi

# ---------------------------------------------------------------------------
# test: a rate-limit phrase on stderr is still emitted verbatim so error/limit
# pattern detection keeps working after signal neutralization.
# ---------------------------------------------------------------------------
echo "test: stderr rate-limit phrase preserved verbatim"

cat > "$TMPDIR_TEST/stderr_limit.txt" << 'EOF'
You've hit your usage limit
EOF

output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
    MOCK_STDERR_FILE="$TMPDIR_TEST/stderr_limit.txt" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)

limit_delta=$(echo "$output" | grep "hit your usage limit")
if echo "$limit_delta" | jq -e '.delta.text | contains("You'\''ve hit your usage limit")' >/dev/null 2>&1; then
    pass "rate-limit phrase emitted verbatim as content_block_delta"
else
    fail "rate-limit phrase not emitted verbatim" "got: $output"
fi

# ---------------------------------------------------------------------------
# test: exit code preservation (success and failure)
# ---------------------------------------------------------------------------
echo "test: exit code preservation"

set +e
MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" >/dev/null 2>&1
ok_exit=$?
set -e
if [[ $ok_exit -eq 0 ]]; then
    pass "exit code 0 preserved on success"
else
    fail "expected exit 0 on success" "got: $ok_exit"
fi

set +e
MOCK_STDOUT_FILE="$TMPDIR_TEST/minimal_events.txt" \
    MOCK_EXIT_CODE=7 \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" >/dev/null 2>&1
fail_exit=$?
set -e
if [[ $fail_exit -eq 7 ]]; then
    pass "non-zero pi exit code preserved"
else
    fail "pi exit code not preserved" "got: $fail_exit"
fi

# ---------------------------------------------------------------------------
# test: realistic failure — pi dies with empty stdout, a limit phrase on stderr,
# and a non-zero exit. this is the exact scenario the stderr re-emission exists
# for (plan-quota errors land on stderr while stdout stays empty).
# ---------------------------------------------------------------------------
echo "test: empty stdout with stderr limit and non-zero exit"

: > "$TMPDIR_TEST/empty_stdout.txt"
cat > "$TMPDIR_TEST/stderr_quota.txt" << 'EOF'
You've hit your usage limit
EOF

set +e
output=$(MOCK_STDOUT_FILE="$TMPDIR_TEST/empty_stdout.txt" \
    MOCK_STDERR_FILE="$TMPDIR_TEST/stderr_quota.txt" \
    MOCK_EXIT_CODE=1 \
    PATH="$TMPDIR_TEST:$PATH" \
    bash "$WRAPPER" -p "test prompt" 2>/dev/null)
quota_exit=$?
set -e

if echo "$output" | grep "hit your usage limit" | jq -e '.type == "content_block_delta"' >/dev/null 2>&1; then
    pass "stderr limit phrase emitted despite empty stdout"
else
    fail "stderr limit phrase missing with empty stdout" "got: $output"
fi
if echo "$output" | tail -1 | jq -e '.type == "result"' >/dev/null 2>&1; then
    pass "fallback result emitted after stderr on failure"
else
    fail "no fallback result on failure path" "got: $output"
fi
if [[ $quota_exit -eq 1 ]]; then
    pass "non-zero exit preserved on failure path"
else
    fail "exit code not preserved on failure path" "got: $quota_exit"
fi

# ---------------------------------------------------------------------------
# test: SIGTERM to the wrapper is forwarded to the pi child while pi is alive.
# the translation jq runs in the background with an interruptible `wait` so the
# TERM trap fires promptly; a regression to a foreground jq would defer the trap
# until pi exits on its own (ralphex masks this via process-group kills, but
# direct supervisors signal only the wrapper).
# ---------------------------------------------------------------------------
echo "test: SIGTERM forwarded to pi child"

hang_bin="$TMPDIR_TEST/hang_bin"
mkdir -p "$hang_bin"
cat > "$hang_bin/pi" << 'HANG_EOF'
#!/usr/bin/env bash
cat > /dev/null  # consume the prompt
echo $$ > "$TMPDIR_TEST/hang_pi_pid"
exec sleep 30
HANG_EOF
chmod +x "$hang_bin/pi"

rm -f "$TMPDIR_TEST/hang_pi_pid"
PATH="$hang_bin:$PATH" bash "$WRAPPER" -p "test prompt" >/dev/null 2>&1 &
wrapper_pid=$!

# wait for the mock pi to start (it records its PID once running)
for _ in $(seq 1 50); do
    [[ -f "$TMPDIR_TEST/hang_pi_pid" ]] && break
    sleep 0.1
done

kill -TERM "$wrapper_pid" 2>/dev/null || true

# the wrapper must exit promptly (well under the mock's 30s sleep)
for _ in $(seq 1 50); do
    kill -0 "$wrapper_pid" 2>/dev/null || break
    sleep 0.1
done

if kill -0 "$wrapper_pid" 2>/dev/null; then
    fail "wrapper did not exit promptly after SIGTERM"
    kill -9 "$wrapper_pid" 2>/dev/null || true
    term_exit=-1
else
    set +e
    wait "$wrapper_pid"
    term_exit=$?
    set -e
    pass "wrapper exits promptly on SIGTERM while pi is running"
fi

if [[ $term_exit -eq 143 ]]; then
    pass "wrapper exits 143 on SIGTERM"
else
    fail "unexpected exit code on SIGTERM" "expected 143, got: $term_exit"
fi

hang_pid=$(cat "$TMPDIR_TEST/hang_pi_pid" 2>/dev/null || echo "")
# pi may need a moment to die after the forwarded TERM
if [[ -n "$hang_pid" ]]; then
    for _ in $(seq 1 20); do
        kill -0 "$hang_pid" 2>/dev/null || break
        sleep 0.1
    done
fi
if [[ -n "$hang_pid" ]] && kill -0 "$hang_pid" 2>/dev/null; then
    fail "pi child still alive after wrapper received SIGTERM" "pid: $hang_pid"
    kill -9 "$hang_pid" 2>/dev/null || true
else
    pass "SIGTERM forwarded to pi child"
fi
rm -rf "$hang_bin"

# ---------------------------------------------------------------------------
# summary
# ---------------------------------------------------------------------------
echo ""
echo "results: $passed passed, $failed failed, $total total"

if [[ $failed -gt 0 ]]; then
    exit 1
fi
