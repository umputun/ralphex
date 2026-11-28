package executor

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/ralphex/pkg/executor/mocks"
	"github.com/umputun/ralphex/pkg/status"
)

func TestClaudeExecutor_Run_Success(t *testing.T) {
	jsonStream := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"Hello world <<<RALPHEX:ALL_TASKS_DONE>>>"}}`

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(jsonStream), func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{cmdRunner: mock}

	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)
	assert.Equal(t, "Hello world <<<RALPHEX:ALL_TASKS_DONE>>>", result.Output)
	assert.Equal(t, "<<<RALPHEX:ALL_TASKS_DONE>>>", result.Signal)
}

func TestClaudeExecutor_Run_FinalizeSignals(t *testing.T) {
	tests := []struct {
		name       string
		text       string
		wantSignal string
	}{
		{name: "done", text: `merge resolved, validation passed\n<<<RALPHEX:FINALIZE_DONE>>>`, wantSignal: status.FinalizeDone},
		{name: "blocked", text: `<<<RALPHEX:FINALIZE_BLOCKED>>>\nmake test failed`, wantSignal: status.FinalizeBlocked},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			jsonStream := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + tc.text + `"}}`
			mock := &mocks.CommandRunnerMock{
				RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
					return strings.NewReader(jsonStream), func() error { return nil }, nil
				},
			}
			e := &ClaudeExecutor{cmdRunner: mock}

			result := e.Run(context.Background(), "finalize prompt")

			require.NoError(t, result.Error)
			assert.Equal(t, tc.wantSignal, result.Signal)
		})
	}
}

func TestClaudeExecutor_Run_StartError(t *testing.T) {
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return nil, nil, errors.New("command not found")
		},
	}
	e := &ClaudeExecutor{cmdRunner: mock}

	result := e.Run(context.Background(), "test prompt")

	require.Error(t, result.Error)
	assert.Contains(t, result.Error.Error(), "command not found")
}

func TestClaudeExecutor_Run_WaitError_WithOutput(t *testing.T) {
	// non-zero exit with output but no signal should propagate error
	jsonStream := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"partial output"}}`

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(jsonStream), func() error { return errors.New("exit status 1") }, nil
		},
	}
	e := &ClaudeExecutor{cmdRunner: mock}

	result := e.Run(context.Background(), "test prompt")

	require.Error(t, result.Error)
	assert.Contains(t, result.Error.Error(), "claude exited with error")
	assert.Equal(t, "partial output", result.Output)
}

func TestClaudeExecutor_Run_WaitError_WithOutputAndSignal(t *testing.T) {
	// non-zero exit with output AND signal should ignore exit code (useful work was done)
	jsonStream := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"task done <<<RALPHEX:ALL_TASKS_DONE>>>"}}`

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(jsonStream), func() error { return errors.New("exit status 1") }, nil
		},
	}
	e := &ClaudeExecutor{cmdRunner: mock}

	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)
	assert.Equal(t, "task done <<<RALPHEX:ALL_TASKS_DONE>>>", result.Output)
	assert.Equal(t, "<<<RALPHEX:ALL_TASKS_DONE>>>", result.Signal)
}

func TestClaudeExecutor_Run_WaitError_NoOutput(t *testing.T) {
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(""), func() error { return errors.New("exit status 1") }, nil
		},
	}
	e := &ClaudeExecutor{cmdRunner: mock}

	result := e.Run(context.Background(), "test prompt")

	require.Error(t, result.Error)
	assert.Contains(t, result.Error.Error(), "claude exited with error")
}

func TestClaudeExecutor_Run_ContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(""), func() error { return context.Canceled }, nil
		},
	}
	e := &ClaudeExecutor{cmdRunner: mock}

	result := e.Run(ctx, "test prompt")

	require.ErrorIs(t, result.Error, context.Canceled)
}

func TestClaudeExecutor_Run_WithOutputHandler(t *testing.T) {
	jsonStream := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"chunk1"}}
{"type":"content_block_delta","delta":{"type":"text_delta","text":"chunk2"}}`

	var chunks []string
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(jsonStream), func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{
		cmdRunner:     mock,
		OutputHandler: func(text string) { chunks = append(chunks, text) },
	}

	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)
	assert.Equal(t, "chunk1chunk2", result.Output)
	assert.Equal(t, []string{"chunk1", "chunk2"}, chunks)
}

func TestClaudeExecutor_parseStream(t *testing.T) {
	tests := []struct {
		name       string
		input      string
		wantOutput string
		wantSignal string
	}{
		{
			name:       "content block delta",
			input:      `{"type":"content_block_delta","delta":{"type":"text_delta","text":"Hello world"}}`,
			wantOutput: "Hello world",
			wantSignal: "",
		},
		{
			name: "multiple deltas",
			input: `{"type":"content_block_delta","delta":{"type":"text_delta","text":"Hello "}}
{"type":"content_block_delta","delta":{"type":"text_delta","text":"world"}}`,
			wantOutput: "Hello world",
			wantSignal: "",
		},
		{
			name:       "completed signal",
			input:      `{"type":"content_block_delta","delta":{"type":"text_delta","text":"Task done. <<<RALPHEX:ALL_TASKS_DONE>>>"}}`,
			wantOutput: "Task done. <<<RALPHEX:ALL_TASKS_DONE>>>",
			wantSignal: "<<<RALPHEX:ALL_TASKS_DONE>>>",
		},
		{
			name:       "failed signal",
			input:      `{"type":"content_block_delta","delta":{"type":"text_delta","text":"Could not finish. <<<RALPHEX:TASK_FAILED>>>"}}`,
			wantOutput: "Could not finish. <<<RALPHEX:TASK_FAILED>>>",
			wantSignal: "<<<RALPHEX:TASK_FAILED>>>",
		},
		{
			name:       "review done signal",
			input:      `{"type":"content_block_delta","delta":{"type":"text_delta","text":"Review complete. <<<RALPHEX:REVIEW_DONE>>>"}}`,
			wantOutput: "Review complete. <<<RALPHEX:REVIEW_DONE>>>",
			wantSignal: "<<<RALPHEX:REVIEW_DONE>>>",
		},
		{
			name:       "codex done signal",
			input:      `{"type":"content_block_delta","delta":{"type":"text_delta","text":"Codex done. <<<RALPHEX:CODEX_REVIEW_DONE>>>"}}`,
			wantOutput: "Codex done. <<<RALPHEX:CODEX_REVIEW_DONE>>>",
			wantSignal: "<<<RALPHEX:CODEX_REVIEW_DONE>>>",
		},
		{
			name:       "plan ready signal",
			input:      `{"type":"content_block_delta","delta":{"type":"text_delta","text":"Plan complete. <<<RALPHEX:PLAN_READY>>>"}}`,
			wantOutput: "Plan complete. <<<RALPHEX:PLAN_READY>>>",
			wantSignal: "<<<RALPHEX:PLAN_READY>>>",
		},
		{
			name:       "result type",
			input:      `{"type":"result","result":{"output":"Final output"}}`,
			wantOutput: "Final output",
			wantSignal: "",
		},
		{
			name:       "empty lines ignored",
			input:      "\n\n" + `{"type":"content_block_delta","delta":{"type":"text_delta","text":"text"}}` + "\n\n",
			wantOutput: "text",
			wantSignal: "",
		},
		{
			name:       "non-json lines printed as-is",
			input:      "not json\n" + `{"type":"content_block_delta","delta":{"type":"text_delta","text":"valid"}}`,
			wantOutput: "not json\nvalid",
			wantSignal: "",
		},
		{
			name:       "unknown event type",
			input:      `{"type":"unknown_type","data":"something"}`,
			wantOutput: "",
			wantSignal: "",
		},
		{
			name:       "assistant event type",
			input:      `{"type":"assistant","message":{"content":[{"type":"text","text":"assistant output"}]}}`,
			wantOutput: "assistant output",
			wantSignal: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := &ClaudeExecutor{}
			result := e.parseStream(context.Background(), strings.NewReader(tc.input), func() {})

			assert.Equal(t, tc.wantOutput, result.Output)
			assert.Equal(t, tc.wantSignal, result.Signal)
		})
	}
}

func TestClaudeExecutor_parseStream_separatesCompleteMessages(t *testing.T) {
	assistant := func(text string) string {
		return fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":%q}]}}`, text)
	}
	delta := func(text string) string {
		return fmt.Sprintf(`{"type":"content_block_delta","delta":{"type":"text_delta","text":%q}}`, text)
	}
	const toolUse = `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-1","name":"Read","input":{}}]}}`

	tests := []struct {
		name       string
		events     []string
		wantOutput string
		wantChunks []string
	}{
		{
			// the shape of a real report session: two narration messages, each followed by
			// tool calls, then the report. none of the three texts ends with a newline.
			name: "narration before a report heading",
			events: []string{
				assistant("Reading the changes before I write the report."), toolUse,
				assistant("Pulling the last dispositions, then writing the report."), toolUse,
				assistant("# Report: worker remote update\n\n## Summary\ndone"),
			},
			wantOutput: "Reading the changes before I write the report.\n" +
				"Pulling the last dispositions, then writing the report.\n" +
				"# Report: worker remote update\n\n## Summary\ndone",
			wantChunks: []string{
				"Reading the changes before I write the report.",
				"Pulling the last dispositions, then writing the report.",
				"# Report: worker remote update\n\n## Summary\ndone",
			},
		},
		{
			name:       "message already ending with a newline gets no blank line",
			events:     []string{assistant("first\n"), assistant("second")},
			wantOutput: "first\nsecond",
			wantChunks: []string{"first\n", "second"},
		},
		{
			name:       "delta chunks of one message stay joined",
			events:     []string{delta("Hel"), delta("lo wor"), delta("ld")},
			wantOutput: "Hello world",
			wantChunks: []string{"Hel", "lo wor", "ld"},
		},
		{
			name:       "message after deltas starts on its own line",
			events:     []string{delta("stream"), delta("ed"), assistant("complete")},
			wantOutput: "streamed\ncomplete",
			wantChunks: []string{"stream", "ed", "complete"},
		},
		{
			name:       "deltas after a message start on their own line",
			events:     []string{assistant("complete"), delta("stream"), delta("ed")},
			wantOutput: "complete\nstreamed",
			wantChunks: []string{"complete", "stream", "ed"},
		},
		{
			name:       "object result after a message starts on its own line",
			events:     []string{assistant("complete"), `{"type":"result","result":{"output":"final"}}`},
			wantOutput: "complete\nfinal",
			wantChunks: []string{"complete", "final"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var chunks []string
			e := &ClaudeExecutor{OutputHandler: func(text string) { chunks = append(chunks, text) }}
			result := e.parseStream(context.Background(), strings.NewReader(strings.Join(tc.events, "\n")), func() {})

			require.NoError(t, result.Error)
			assert.Equal(t, tc.wantOutput, result.Output)
			// the separator belongs to the accumulated output only: the handler prints
			// every chunk on lines of its own already.
			assert.Equal(t, tc.wantChunks, chunks)
		})
	}
}

func TestClaudeExecutor_parseStream_usage(t *testing.T) {
	cost := 0.4213
	tests := []struct {
		name  string
		model string
		input string
		want  *Usage
	}{
		{
			name:  "result record with usage and cost",
			model: "opus",
			input: readClaudeFixture(t, "usage-result.jsonl"),
			want: &Usage{Model: "claude-opus-4-1", InputTokens: 1200, CachedInputTokens: 48000,
				CacheWriteInputTokens: 5300, OutputTokens: 2100, CostUSD: &cost},
		},
		{
			name:  "several modelUsage keys fall back to the configured model",
			model: "opus",
			input: `{"type":"result","result":"done","usage":{"input_tokens":10,"output_tokens":5},` +
				`"modelUsage":{"claude-opus-4-1":{},"claude-haiku-4-5":{}}}`,
			want: &Usage{Model: "opus", InputTokens: 10, OutputTokens: 5},
		},
		{
			name: "several modelUsage keys without a configured model leave it empty",
			input: `{"type":"result","result":"done","usage":{"input_tokens":10,"output_tokens":5},` +
				`"modelUsage":{"claude-opus-4-1":{},"claude-haiku-4-5":{}}}`,
			want: &Usage{InputTokens: 10, OutputTokens: 5},
		},
		{
			name:  "no modelUsage uses the configured model and no cost",
			model: "sonnet",
			input: `{"type":"result","result":"done","usage":{"input_tokens":1,"cache_read_input_tokens":2,"cache_creation_input_tokens":3,"output_tokens":4}}`,
			want:  &Usage{Model: "sonnet", InputTokens: 1, CachedInputTokens: 2, CacheWriteInputTokens: 3, OutputTokens: 4},
		},
		{
			name:  "result record without usage",
			model: "opus",
			input: `{"type":"result","subtype":"success","result":"done","total_cost_usd":0.1}`,
		},
		{
			name:  "stream ends without a result record",
			model: "opus",
			input: `{"type":"assistant","message":{"content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":3,"output_tokens":4}}}`,
		},
		{
			name:  "usage outside a result record is ignored",
			input: `{"type":"assistant","usage":{"input_tokens":3,"output_tokens":4},"message":{"content":[{"type":"text","text":"hi"}]}}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := &ClaudeExecutor{Model: tc.model}
			result := e.parseStream(context.Background(), strings.NewReader(tc.input), func() {})
			require.NoError(t, result.Error)
			assert.Equal(t, tc.want, result.Usage)
		})
	}
}

func TestClaudeExecutor_parseStream_usageSurvivesStreamReadError(t *testing.T) {
	stream := io.MultiReader(strings.NewReader(readClaudeFixture(t, "usage-result.jsonl")),
		&failingReader{err: errors.New("read failed")})

	result := (&ClaudeExecutor{}).parseStream(context.Background(), stream, func() {})

	require.ErrorContains(t, result.Error, "stream read")
	require.NotNil(t, result.Usage, "usage of a result record read before the failure must be kept")
	assert.Equal(t, "claude-opus-4-1", result.Usage.Model)
	assert.Equal(t, int64(1200), result.Usage.InputTokens)
	assert.Equal(t, int64(2100), result.Usage.OutputTokens)
	require.NotNil(t, result.Usage.CostUSD)
	assert.InDelta(t, 0.4213, *result.Usage.CostUSD, 1e-9)
}

func TestClaudeExecutor_Run_usageSurvivesResolveRunResult(t *testing.T) {
	errorResult := `{"type":"result","is_error":true,"result":"API Error: 500 internal","usage":{"input_tokens":7,"output_tokens":8},` +
		`"total_cost_usd":0.02,"modelUsage":{"claude-sonnet-4-5":{}}}`
	cleanResult := `{"type":"result","result":"partial","usage":{"input_tokens":7,"output_tokens":8},` +
		`"total_cost_usd":0.02,"modelUsage":{"claude-sonnet-4-5":{}}}`
	tests := []struct {
		name    string
		stream  string
		waitErr error
		check   func(t *testing.T, err error)
	}{
		{
			name:   "pattern error",
			stream: errorResult,
			check: func(t *testing.T, err error) {
				t.Helper()
				var patternErr *PatternMatchError
				require.ErrorAs(t, err, &patternErr)
			},
		},
		{
			name:    "non-zero exit",
			stream:  cleanResult,
			waitErr: errors.New("exit status 1"),
			check: func(t *testing.T, err error) {
				t.Helper()
				require.ErrorContains(t, err, "claude exited with error")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := &mocks.CommandRunnerMock{
				RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
					return strings.NewReader(tc.stream), func() error { return tc.waitErr }, nil
				},
			}
			e := &ClaudeExecutor{cmdRunner: mock, ErrorPatterns: []string{"API Error: 500"}}

			result := e.Run(context.Background(), "test prompt")

			tc.check(t, result.Error)
			require.NotNil(t, result.Usage)
			assert.Equal(t, "claude-sonnet-4-5", result.Usage.Model)
			assert.Equal(t, int64(7), result.Usage.InputTokens)
			assert.Equal(t, int64(8), result.Usage.OutputTokens)
			require.NotNil(t, result.Usage.CostUSD)
			assert.InDelta(t, 0.02, *result.Usage.CostUSD, 1e-9)
		})
	}
}

func TestClaudeExecutor_Run_startFailureHasNoUsage(t *testing.T) {
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return nil, nil, errors.New("start failed")
		},
	}
	result := (&ClaudeExecutor{cmdRunner: mock}).Run(context.Background(), "test prompt")
	require.Error(t, result.Error)
	assert.Nil(t, result.Usage)
}

func TestClaudeExecutor_parseStream_withHandler(t *testing.T) {
	input := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"chunk1"}}
{"type":"content_block_delta","delta":{"type":"text_delta","text":"chunk2"}}`

	var chunks []string
	e := &ClaudeExecutor{
		OutputHandler: func(text string) {
			chunks = append(chunks, text)
		},
	}

	result := e.parseStream(context.Background(), strings.NewReader(input), func() {})

	assert.Equal(t, "chunk1chunk2", result.Output)
	assert.Equal(t, []string{"chunk1", "chunk2"}, chunks)
}

func TestClaudeExecutor_parseStream_tracksDiagnosticProvenance(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		wantDiagnostic string
	}{
		{
			name:  "ordinary assistant narration",
			input: `{"type":"assistant","message":{"content":[{"type":"text","text":"API Error: 500 is documentation"}]}}`,
		},
		{
			name:  "ordinary assistant delta",
			input: `{"type":"content_block_delta","delta":{"type":"text_delta","text":"You've hit your limit is documentation"}}`,
		},
		{
			name:  "successful result summary",
			input: `{"type":"result","subtype":"success","is_error":false,"result":"API Error: 500 is documentation"}`,
		},
		{
			name:           "api error assistant",
			input:          `{"type":"assistant","error":"api_error","is_api_error_message":true,"message":{"content":[{"type":"text","text":"API Error: 500 internal server error"}]}}`,
			wantDiagnostic: "API Error: 500 internal server error",
		},
		{
			name:           "metadata-only api error assistant",
			input:          `{"type":"assistant","error":"rate_limit","api_error_status":429,"is_api_error_message":true}`,
			wantDiagnostic: "API Error: 429 rate_limit",
		},
		{
			name:           "api error assistant retains status with prose",
			input:          `{"type":"assistant","api_error_status":429,"is_api_error_message":true,"message":{"content":[{"type":"text","text":"rate limited"}]}}`,
			wantDiagnostic: "API Error: 429 rate limited",
		},
		{
			name:           "string result error",
			input:          `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"API Error: 529 overloaded"}`,
			wantDiagnostic: "API Error: 529 overloaded",
		},
		{
			name:           "object result error",
			input:          `{"type":"result","is_error":true,"result":{"output":"Not logged in"}}`,
			wantDiagnostic: "Not logged in",
		},
		{
			name:           "metadata-only result error",
			input:          `{"type":"result","is_error":true,"api_error_status":529,"error":"api_error"}`,
			wantDiagnostic: "API Error: 529 api_error",
		},
		{
			// api_retry reports an attempt, not an outcome. claude often recovers from
			// one, so treating it as diagnostic would let a recovered retry rerun work.
			name:  "system api retry is telemetry, not a diagnostic",
			input: `{"type":"system","subtype":"api_retry","error_status":401,"error":"authentication_failed"}`,
		},
		{
			name:           "system error subtype",
			input:          `{"type":"system","subtype":"error","error_status":401,"error":"authentication_failed"}`,
			wantDiagnostic: "API Error: 401 authentication_failed",
		},
		{
			// error prose can arrive only in a string result. terminal_reason api_error
			// authenticates it even when is_error is absent.
			name:           "string result authenticated by terminal_reason",
			input:          `{"type":"result","subtype":"success","terminal_reason":"api_error","result":"You have hit your session limit"}`,
			wantDiagnostic: "You have hit your session limit",
		},
		{
			name:           "string result authenticated by api_error_status",
			input:          `{"type":"result","subtype":"success","api_error_status":429,"result":"rate limited"}`,
			wantDiagnostic: "API Error: 429 rate limited",
		},
		{
			// a successful result can carry a terminal_reason of its own, so a bare one
			// must not authenticate the summary as a diagnostic.
			name:  "successful result summary stays out even with a terminal_reason",
			input: `{"type":"result","subtype":"success","is_error":false,"terminal_reason":"stop_sequence","result":"quoted You have hit your session limit"}`,
		},
		{
			name:           "explicit error event",
			input:          `{"type":"error","error":"Not logged in"}`,
			wantDiagnostic: "Not logged in",
		},
		{
			name:           "explicit error event result text",
			input:          `{"type":"error","result":"API Error: 401 authentication failed"}`,
			wantDiagnostic: "API Error: 401 authentication failed",
		},
		{
			name:           "non-json stderr",
			input:          "You've hit your session limit",
			wantDiagnostic: "You've hit your session limit",
		},
		{
			name:  "subagent progress",
			input: `{"type":"system","subtype":"task_progress","description":"API Error: 500 review"}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := &ClaudeExecutor{}
			result := e.parseStream(context.Background(), strings.NewReader(tc.input), func() {})

			if tc.wantDiagnostic == "" {
				assert.Empty(t, result.DiagnosticText)
				return
			}
			assert.Equal(t, tc.wantDiagnostic+"\n", result.DiagnosticText)
		})
	}
}

func TestClaudeExecutor_parseStream_boundsDiagnosticsChronologically(t *testing.T) {
	lines := make([]string, 0, recentBlockCount+2)
	for i := range recentBlockCount + 2 {
		lines = append(lines, fmt.Sprintf("<diagnostic-%02d>", i))
	}

	result := (&ClaudeExecutor{}).parseStream(
		context.Background(), strings.NewReader(strings.Join(lines, "\n")), func() {})

	assert.NotContains(t, result.DiagnosticText, "<diagnostic-00>")
	assert.NotContains(t, result.DiagnosticText, "<diagnostic-01>")
	for i := 2; i < recentBlockCount+2; i++ {
		assert.Contains(t, result.DiagnosticText, fmt.Sprintf("<diagnostic-%02d>", i))
	}
	assert.Less(t,
		strings.Index(result.DiagnosticText, "<diagnostic-02>"),
		strings.Index(result.DiagnosticText, "<diagnostic-11>"),
		"retained diagnostics must remain chronological")
}

// api_retry telemetry never becomes pattern input, so a retry claude recovered from
// internally cannot rerun completed work. the terminal diagnostic still counts.
func TestClaudeExecutor_parseStream_excludesAPIRetryTelemetry(t *testing.T) {
	stream := `{"type":"system","subtype":"api_retry","error_status":529,"error":"api_error"}
{"type":"assistant","error":"api_error","is_api_error_message":true,"message":{"content":[{"type":"text","text":"API Error: 500 terminal diagnostic"}]}}
{"type":"result","subtype":"success","is_error":false,"result":"done"}`

	result := (&ClaudeExecutor{}).parseStream(
		context.Background(), strings.NewReader(stream), func() {})

	assert.NotContains(t, result.DiagnosticText, "API Error: 529")
	assert.Contains(t, result.DiagnosticText, "API Error: 500 terminal diagnostic")
}

func TestClaudeExecutor_parseStream_commandTiming(t *testing.T) {
	type timing struct {
		command  string
		duration time.Duration
	}

	tests := []struct {
		name  string
		input string
		times []time.Time
		want  []timing
	}{
		{
			name: "paired bash tool use and result",
			input: `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-1","name":"Bash","input":{"command":"go test ./..."}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":"ok"}]}}`,
			times: []time.Time{time.Unix(10, 0), time.Unix(13, 0)},
			want:  []timing{{command: "go test ./...", duration: 3 * time.Second}},
		},
		{
			name: "overlapping commands resolve independently",
			input: `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-1","name":"Bash","input":{"command":"make test"}}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-2","name":"Bash","input":{"command":"make lint"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1"}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-2"}]}}`,
			times: []time.Time{time.Unix(10, 0), time.Unix(11, 0), time.Unix(14, 0), time.Unix(16, 0)},
			want: []timing{
				{command: "make test", duration: 4 * time.Second},
				{command: "make lint", duration: 5 * time.Second},
			},
		},
		{
			name:  "unmatched result ignored",
			input: `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"missing"}]}}`,
		},
		{
			name:  "unclosed tool use ignored",
			input: `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-1","name":"Bash","input":{"command":"make test"}}]}}`,
			times: []time.Time{time.Unix(10, 0)},
		},
		{
			name: "non bash tool ignored",
			input: `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-1","name":"Read","input":{"command":"make test"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1"}]}}`,
		},
		{
			name: "background bash result is not treated as completion",
			input: `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-1","name":"Bash","input":{"command":"make test","run_in_background":true}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":"background task id: task-1"}]}}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []timing
			timeIdx := 0
			e := &ClaudeExecutor{
				CommandTimingHandler: func(command string, d time.Duration) {
					got = append(got, timing{command: command, duration: d})
				},
				now: func() time.Time {
					require.Less(t, timeIdx, len(tc.times))
					result := tc.times[timeIdx]
					timeIdx++
					return result
				},
			}

			result := e.parseStream(context.Background(), strings.NewReader(tc.input), func() {})

			require.NoError(t, result.Error)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, len(tc.times), timeIdx)
		})
	}
}

func TestClaudeExecutor_parseStream_nilCommandTimingHandlerPreservesOutput(t *testing.T) {
	input := `{"type":"assistant","message":{"content":[{"type":"text","text":"before"},{"type":"tool_use","id":"tool-1","name":"Bash","input":{"command":"make test"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1"}]}}
{"type":"content_block_delta","delta":{"type":"text_delta","text":"after"}}`
	e := &ClaudeExecutor{
		now: func() time.Time {
			t.Fatal("clock must not be called without a command timing handler")
			return time.Time{}
		},
	}

	result := e.parseStream(context.Background(), strings.NewReader(input), func() {})

	require.NoError(t, result.Error)
	assert.Equal(t, "before\nafter", result.Output)
}

func TestClaudeExecutor_parseStream_nonBashInputShapePreservesTextAndSignal(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{
			name:  "array command",
			input: `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-1","name":"mcp__x__run","input":{"command":["sh","-c","make test"]}},{"type":"text","text":"<<<RALPHEX:ALL_TASKS_DONE>>>"}]}}`,
		},
		{
			name:  "scalar input",
			input: `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-1","name":"Other","input":"opaque"},{"type":"text","text":"<<<RALPHEX:ALL_TASKS_DONE>>>"}]}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &ClaudeExecutor{}

			result := e.parseStream(context.Background(), strings.NewReader(tt.input), func() {})

			require.NoError(t, result.Error)
			assert.Equal(t, status.Completed, result.Signal)
			assert.Equal(t, status.Completed, result.Output)
		})
	}
}

func TestClaudeExecutor_subagentLine(t *testing.T) {
	tests := []struct {
		name         string
		line         string
		want         string
		wantThrottle bool
	}{
		{
			name:         "task_progress is a throttled step (no agent name, no tool name)",
			line:         `{"type":"system","subtype":"task_progress","description":"Running Check file size","subagent_type":"general-purpose","last_tool_name":"Bash"}`,
			want:         "  Running Check file size\n",
			wantThrottle: true,
		},
		{
			name: "task_started title is unthrottled",
			line: `{"type":"system","subtype":"task_started","subagent_type":"qa-expert","description":"QA review of branch"}`,
			want: "  QA review of branch\n",
		},
		{name: "task_started without description skipped", line: `{"type":"system","subtype":"task_started","subagent_type":"general-purpose"}`, want: ""},
		{name: "task_progress empty description skipped", line: `{"type":"system","subtype":"task_progress"}`, want: ""},
		{name: "task_updated completion not surfaced", line: `{"type":"system","subtype":"task_updated","task_id":"t1","patch":{"status":"completed"}}`, want: ""},
		{name: "system init not surfaced", line: `{"type":"system","subtype":"init"}`, want: ""},
		{name: "assistant event not a task line", line: `{"type":"assistant","message":{"content":[{"type":"text","text":"hi"}]}}`, want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var event streamEvent
			require.NoError(t, json.Unmarshal([]byte(tc.line), &event))
			line, throttle := subagentLine(&event)
			assert.Equal(t, tc.want, line)
			assert.Equal(t, tc.wantThrottle, throttle)
		})
	}
}

func TestClaudeExecutor_parseStream_surfacesSubagentProgress(t *testing.T) {
	// subagent system events carry no text block: they must reach OutputHandler as
	// heartbeat lines (the description only — no agent name, no tool name) but must
	// NOT pollute the accumulated output or recent-text.
	input := `{"type":"assistant","message":{"content":[{"type":"text","text":"launching agents"}]}}
{"type":"system","subtype":"task_started","subagent_type":"general-purpose","description":"QA review of branch"}
{"type":"system","subtype":"task_progress","description":"Running tests","subagent_type":"general-purpose","last_tool_name":"Bash"}
{"type":"assistant","message":{"content":[{"type":"text","text":"finished reply"}]}}`

	var chunks []string
	base := time.Unix(1000, 0)
	e := &ClaudeExecutor{
		OutputHandler: func(text string) { chunks = append(chunks, text) },
		now:           func() time.Time { return base },
	}
	result := e.parseStream(context.Background(), strings.NewReader(input), func() {})

	// accumulated output holds only the model's own text, not the heartbeat lines
	assert.Equal(t, "launching agents\nfinished reply", result.Output)
	assert.NotContains(t, result.Output, "Running tests")
	assert.NotContains(t, result.RecentText, "Running tests")
	assert.Empty(t, result.DiagnosticText)
	// heartbeats forwarded live for visibility: title and step, description only
	assert.Contains(t, chunks, "  QA review of branch\n")
	assert.Contains(t, chunks, "  Running tests\n")
}

func TestClaudeExecutor_parseStream_throttlesSubagentProgress(t *testing.T) {
	// four subagent heartbeats: with the clock advancing 2s, 2s, then past the
	// interval, only the first and the last (after the window reopens) are forwarded.
	input := `{"type":"system","subtype":"task_progress","description":"step 1","subagent_type":"general-purpose"}
{"type":"system","subtype":"task_progress","description":"step 2","subagent_type":"general-purpose"}
{"type":"system","subtype":"task_progress","description":"step 3","subagent_type":"general-purpose"}
{"type":"system","subtype":"task_progress","description":"step 4","subagent_type":"general-purpose"}`

	base := time.Unix(2000, 0)
	times := []time.Time{base, base.Add(2 * time.Second), base.Add(4 * time.Second), base.Add(subagentProgressInterval + time.Second)}
	var i int
	var chunks []string
	e := &ClaudeExecutor{
		OutputHandler: func(text string) { chunks = append(chunks, text) },
		now:           func() time.Time { t := times[i%len(times)]; i++; return t },
	}
	e.parseStream(context.Background(), strings.NewReader(input), func() {})

	assert.Equal(t, []string{"  step 1\n", "  step 4\n"}, chunks,
		"only the first heartbeat and the one after the window reopens should pass")
}

func TestClaudeExecutor_parseStream_taskStartedNotThrottled(t *testing.T) {
	// task_started titles (the subagent's task, no tool step) are always shown, even
	// back-to-back within the throttle window; only per-tool-step task_progress is
	// throttled. clock never advances so every task_progress after the first is
	// throttled away, but both titles must still appear.
	input := `{"type":"system","subtype":"task_started","subagent_type":"qa-expert","description":"QA review of branch"}
{"type":"system","subtype":"task_progress","description":"step 1","subagent_type":"qa-expert","last_tool_name":"Bash"}
{"type":"system","subtype":"task_started","subagent_type":"go-test-expert","description":"test review of branch"}
{"type":"system","subtype":"task_progress","description":"step 2","subagent_type":"go-test-expert","last_tool_name":"Read"}`

	base := time.Unix(3000, 0)
	var chunks []string
	e := &ClaudeExecutor{
		OutputHandler: func(text string) { chunks = append(chunks, text) },
		now:           func() time.Time { return base },
	}
	e.parseStream(context.Background(), strings.NewReader(input), func() {})

	assert.Contains(t, chunks, "  QA review of branch\n", "task_started title always shown")
	assert.Contains(t, chunks, "  test review of branch\n", "second title shown despite the throttle window")
	assert.Contains(t, chunks, "  step 1\n", "first task_progress opens the window")
	assert.NotContains(t, chunks, "  step 2\n", "later task_progress in the same window is throttled")
}

func TestClaudeExecutor_parseStream_withDebug(t *testing.T) {
	// non-json lines should be printed as-is (with debug message)
	input := "not json\n" + `{"type":"content_block_delta","delta":{"type":"text_delta","text":"valid"}}`

	e := &ClaudeExecutor{Debug: true}
	result := e.parseStream(context.Background(), strings.NewReader(input), func() {})

	assert.Equal(t, "not json\nvalid", result.Output)
}

func TestClaudeExecutor_extractText(t *testing.T) {
	e := &ClaudeExecutor{}

	t.Run("assistant event with text", func(t *testing.T) {
		event := streamEvent{Type: "assistant"}
		event.Message.Content = []streamContentBlock{{Type: "text", Text: "assistant message"}}
		assert.Equal(t, "assistant message", e.extractText(&event))
	})

	t.Run("assistant event with multiple text blocks", func(t *testing.T) {
		event := streamEvent{Type: "assistant"}
		event.Message.Content = []streamContentBlock{{Type: "text", Text: "first"}, {Type: "text", Text: "second"}}
		assert.Equal(t, "firstsecond", e.extractText(&event))
	})

	t.Run("assistant event with empty content", func(t *testing.T) {
		event := streamEvent{Type: "assistant"}
		assert.Empty(t, e.extractText(&event))
	})

	t.Run("content block delta", func(t *testing.T) {
		event := streamEvent{Type: "content_block_delta"}
		event.Delta.Type = "text_delta"
		event.Delta.Text = "hello"
		assert.Equal(t, "hello", e.extractText(&event))
	})

	t.Run("non-text delta", func(t *testing.T) {
		event := streamEvent{Type: "content_block_delta"}
		event.Delta.Type = "tool_use"
		event.Delta.Text = "ignored"
		assert.Empty(t, e.extractText(&event))
	})

	t.Run("result with object", func(t *testing.T) {
		event := streamEvent{Type: "result"}
		event.Result = []byte(`{"output":"final"}`)
		assert.Equal(t, "final", e.extractText(&event))
	})

	t.Run("result with string skipped", func(t *testing.T) {
		// session summary format - content already streamed, should be skipped
		event := streamEvent{Type: "result"}
		event.Result = []byte(`"Task completed"`)
		assert.Empty(t, e.extractText(&event))
	})

	t.Run("message_stop with text content", func(t *testing.T) {
		event := streamEvent{Type: "message_stop"}
		event.Message.Content = []streamContentBlock{
			{Type: "text", Text: "final message"},
		}
		assert.Equal(t, "final message", e.extractText(&event))
	})

	t.Run("message_stop with non-text content", func(t *testing.T) {
		event := streamEvent{Type: "message_stop"}
		event.Message.Content = []streamContentBlock{
			{Type: "tool_use", Text: "ignored"},
		}
		assert.Empty(t, e.extractText(&event))
	})

	t.Run("message_stop with empty content", func(t *testing.T) {
		event := streamEvent{Type: "message_stop"}
		assert.Empty(t, e.extractText(&event))
	})

	t.Run("unknown type", func(t *testing.T) {
		event := streamEvent{Type: "ping"}
		assert.Empty(t, e.extractText(&event))
	})
}

func TestDetectSignal(t *testing.T) {
	tests := []struct {
		text string
		want string
	}{
		{"some text", ""},
		{"task done " + status.Completed, status.Completed},
		{status.Failed + " error", status.Failed},
		{"review complete " + status.ReviewDone, status.ReviewDone},
		{status.ExternalReviewDone + " external analysis done", status.ExternalReviewDone},
		{status.CodexDone + " analysis done", status.CodexDone},
		{"plan complete " + status.PlanReady, status.PlanReady},
		{`I have inspected the codebase and confirmed all tasks are done.
The plan file shows every checkbox marked, tests pass locally, and the linter is clean.

<<<RALPHEX:ALL_TASKS_DONE>>>`, status.Completed},
		{`Round 1 review summary follows.

The implementation looks complete. Tests cover the new behavior.

<<<RALPHEX:REVIEW_DONE>>>

Additional thoughts: future work could explore caching.`, status.ReviewDone},
		{`External review iteration finished.
<<<RALPHEX:EXTERNAL_REVIEW_DONE>>>
No actionable findings remain.`, status.ExternalReviewDone},
		{`Legacy external review iteration finished.
<<<RALPHEX:CODEX_REVIEW_DONE>>>
Note: a minor formatting preference was noted but not flagged.`, status.CodexDone},
		{`Attempted to run go test ./... but encountered a compilation error.

<<<RALPHEX:TASK_FAILED>>>`, status.Failed},
		{`Plan file written to docs/plans/20260514-feature.md.

<<<RALPHEX:PLAN_READY>>>`, status.PlanReady},
		{"merged and validated " + status.FinalizeDone, status.FinalizeDone},
		{status.FinalizeBlocked + "\ngo test failed", status.FinalizeBlocked},
		{"quoted " + status.FinalizeDone + " but " + status.FinalizeBlocked + "\nreason", status.FinalizeBlocked},
		{"no signal here", ""},
	}

	for _, tc := range tests {
		t.Run(tc.text, func(t *testing.T) {
			got := detectSignal(tc.text)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestClaudeExecutor_Run_WithCustomCommand(t *testing.T) {
	var capturedCmd string
	var capturedArgs []string
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, name string, args ...string) (io.Reader, func() error, error) {
			capturedCmd = name
			capturedArgs = args
			return strings.NewReader(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`), func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{
		cmdRunner: mock,
		Command:   "my-claude",
	}

	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)
	assert.Equal(t, "my-claude", capturedCmd)
	// should still use default args
	assert.Contains(t, capturedArgs, "--dangerously-skip-permissions")
}

func TestClaudeExecutor_Run_WithCustomArgs(t *testing.T) {
	var capturedArgs []string
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, args ...string) (io.Reader, func() error, error) {
			capturedArgs = args
			return strings.NewReader(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`), func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{
		cmdRunner: mock,
		Args:      "--custom-arg --another-arg value",
	}

	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)
	// should use custom args plus --print (non-interactive mode flag, always appended)
	assert.Equal(t, []string{"--custom-arg", "--another-arg", "value", "--print"}, capturedArgs)
}

func TestClaudeExecutor_Run_WithExplicitEmptyArgs(t *testing.T) {
	var capturedArgs []string
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, args ...string) (io.Reader, func() error, error) {
			capturedArgs = args
			return strings.NewReader(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`), func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{
		cmdRunner: mock,
		ArgsSet:   true,
	}

	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)
	assert.Equal(t, []string{"--print"}, capturedArgs)
}

func TestClaudeExecutor_Run_WithCustomCommandAndArgs(t *testing.T) {
	var capturedCmd string
	var capturedArgs []string
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, name string, args ...string) (io.Reader, func() error, error) {
			capturedCmd = name
			capturedArgs = args
			return strings.NewReader(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`), func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{
		cmdRunner: mock,
		Command:   "custom-claude",
		Args:      "--skip-perms --verbose",
	}

	result := e.Run(context.Background(), "the prompt")

	require.NoError(t, result.Error)
	assert.Equal(t, "custom-claude", capturedCmd)
	assert.Equal(t, []string{"--skip-perms", "--verbose", "--print"}, capturedArgs)
}

func TestClaudeExecutor_Run_ExternalReviewArgs(t *testing.T) {
	tests := []struct {
		name        string
		command     string
		args        string
		argsSet     bool
		model       string
		effort      string
		wantCommand string
		wantArgs    []string
	}{
		{
			name:        "default args with model and effort",
			command:     "claude-wrapper",
			model:       "opus",
			effort:      "xhigh",
			wantCommand: "claude-wrapper",
			wantArgs: []string{
				"--output-format", "stream-json", "--verbose",
				"--permission-mode=plan", "--disallowedTools=Edit,Write,NotebookEdit",
				"--model", "opus", "--effort", "xhigh", "--print",
			},
		},
		{
			name: "separate value conflicts preserve configured capabilities",
			args: "--dangerously-skip-permissions --allow-dangerously-skip-permissions " +
				"--permission-mode bypassPermissions --disallowedTools Bash Edit " +
				"--output-format stream-json --verbose --allowedTools Read,Bash " +
				"--mcp-config project.json --append-system-prompt 'keep hooks active'",
			wantCommand: "claude",
			wantArgs: []string{
				"--output-format", "stream-json", "--verbose", "--allowedTools", "Read,Bash",
				"--mcp-config", "project.json", "--append-system-prompt", "keep hooks active",
				"--permission-mode=plan", "--disallowedTools=Edit,Write,NotebookEdit", "--print",
			},
		},
		{
			name: "equals form conflicts and kebab case deny list",
			args: "--dangerously-skip-permissions=true --allow-dangerously-skip-permissions=true " +
				"--permission-mode=acceptEdits --disallowed-tools=Bash,Write " +
				"--output-format=stream-json --verbose",
			wantCommand: "claude",
			wantArgs: []string{
				"--output-format=stream-json", "--verbose",
				"--permission-mode=plan", "--disallowedTools=Edit,Write,NotebookEdit", "--print",
			},
		},
		{
			name: "repeated permission and deny flags",
			args: "--permission-mode manual --permission-mode=acceptEdits " +
				"--disallowedTools=Edit --disallowed-tools Bash Write --verbose",
			wantCommand: "claude",
			wantArgs: []string{
				"--verbose", "--permission-mode=plan",
				"--disallowedTools=Edit,Write,NotebookEdit", "--print",
			},
		},
		{
			name:        "explicit empty args",
			argsSet:     true,
			wantCommand: "claude",
			wantArgs: []string{
				"--permission-mode=plan", "--disallowedTools=Edit,Write,NotebookEdit", "--print",
			},
		},
		{
			name:        "boolean bypass does not consume following wrapper arg",
			args:        "--dangerously-skip-permissions wrapper-arg --verbose",
			wantCommand: "claude",
			wantArgs: []string{
				"wrapper-arg", "--verbose", "--permission-mode=plan",
				"--disallowedTools=Edit,Write,NotebookEdit", "--print",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotCommand string
			var gotArgs []string
			mock := &mocks.CommandRunnerMock{
				RunFunc: func(_ context.Context, command string, args ...string) (io.Reader, func() error, error) {
					gotCommand = command
					gotArgs = append([]string(nil), args...)
					return strings.NewReader(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`), func() error { return nil }, nil
				},
			}
			e := &ClaudeExecutor{
				Command:        tc.command,
				Args:           tc.args,
				ArgsSet:        tc.argsSet,
				ExternalReview: true,
				Model:          tc.model,
				Effort:         tc.effort,
				cmdRunner:      mock,
			}

			result := e.Run(context.Background(), "review prompt")

			require.NoError(t, result.Error)
			assert.Equal(t, tc.wantCommand, gotCommand)
			assert.Equal(t, tc.wantArgs, gotArgs)
		})
	}
}

func TestClaudeExecutor_Run_NormalArgsUnchangedByExternalReviewPolicy(t *testing.T) {
	tests := []struct {
		name string
		args string
		want []string
	}{
		{
			name: "defaults retain permission bypass",
			want: []string{"--dangerously-skip-permissions", "--output-format", "stream-json", "--verbose", "--print"},
		},
		{
			name: "custom permission args remain untouched",
			args: "--allow-dangerously-skip-permissions --permission-mode acceptEdits " +
				"--disallowed-tools Bash --verbose",
			want: []string{
				"--allow-dangerously-skip-permissions", "--permission-mode", "acceptEdits",
				"--disallowed-tools", "Bash", "--verbose", "--print",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			mock := &mocks.CommandRunnerMock{
				RunFunc: func(_ context.Context, _ string, args ...string) (io.Reader, func() error, error) {
					got = append([]string(nil), args...)
					return strings.NewReader(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`), func() error { return nil }, nil
				},
			}

			result := (&ClaudeExecutor{Args: tc.args, cmdRunner: mock}).Run(context.Background(), "prompt")

			require.NoError(t, result.Error)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestClaudeExecutor_Run_ExternalReviewFailureAndCancellation(t *testing.T) {
	t.Run("start failure retains review policy", func(t *testing.T) {
		var gotArgs []string
		mock := &mocks.CommandRunnerMock{
			RunFunc: func(_ context.Context, _ string, args ...string) (io.Reader, func() error, error) {
				gotArgs = append([]string(nil), args...)
				return nil, nil, errors.New("wrapper failed")
			},
		}
		e := &ClaudeExecutor{ExternalReview: true, cmdRunner: mock}

		result := e.Run(context.Background(), "review prompt")

		require.EqualError(t, result.Error, "wrapper failed")
		assert.Contains(t, gotArgs, "--permission-mode=plan")
		assert.Contains(t, gotArgs, "--disallowedTools=Edit,Write,NotebookEdit")
	})

	t.Run("parent cancellation propagates", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		mock := &mocks.CommandRunnerMock{
			RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
				return strings.NewReader(""), func() error { return context.Canceled }, nil
			},
		}
		e := &ClaudeExecutor{ExternalReview: true, cmdRunner: mock}

		result := e.Run(ctx, "review prompt")

		require.ErrorIs(t, result.Error, context.Canceled)
	})
}

func TestSplitArgs(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{name: "simple args", input: "--flag1 --flag2 value", want: []string{"--flag1", "--flag2", "value"}},
		{name: "double quoted", input: `--flag "value with spaces"`, want: []string{"--flag", "value with spaces"}},
		{name: "single quoted", input: `--flag 'value with spaces'`, want: []string{"--flag", "value with spaces"}},
		{name: "empty string", input: "", want: nil},
		{name: "only spaces", input: "   ", want: nil},
		{name: "multiple spaces between", input: "arg1   arg2", want: []string{"arg1", "arg2"}},
		{name: "tab separates like a space", input: "-c a=1\t-c b=2", want: []string{"-c", "a=1", "-c", "b=2"}},
		{name: "newline separates like a space", input: "-c a=1\n-c b=2", want: []string{"-c", "a=1", "-c", "b=2"}},
		{name: "only tabs and newlines", input: "\t\n ", want: nil},
		{name: "tab preserved inside quotes", input: "-c k=\"a\tb\"", want: []string{"-c", "k=a\tb"}},
		{name: "backslash escapes tab outside quotes", input: "--cd C:\\\tdir", want: []string{"--cd", "C:\tdir"}},
		{name: "non-breaking space does not separate", input: "-c k=a\u00a0b", want: []string{"-c", "k=a\u00a0b"}},
		{name: "unicode spaces stay inside unquoted token", input: "--cd C:\u2007work", want: []string{"--cd", "C:\u2007work"}},
		{name: "carriage return separates like a space", input: "-c a=1\r-c b=2", want: []string{"-c", "a=1", "-c", "b=2"}},
		{name: "mixed quotes", input: `--a "b" --c 'd'`, want: []string{"--a", "b", "--c", "d"}},
		{name: "escaped quote", input: `--flag \"quoted\"`, want: []string{"--flag", `"quoted"`}},
		{name: "backslash literal in single quotes", input: `--cd 'C:\work dir'`, want: []string{"--cd", `C:\work dir`}},
		{name: "backslash literal in double quotes", input: `--cd "C:\work dir"`, want: []string{"--cd", `C:\work dir`}},
		{name: "escaped quote inside double quotes", input: `-c k="a\"b"`, want: []string{"-c", `k=a"b`}},
		{name: "escaped backslash inside double quotes", input: `-c k="a\\b"`, want: []string{"-c", `k=a\b`}},
		{name: "backslash escapes space outside quotes", input: `--cd C:\ work`, want: []string{"--cd", "C: work"}},
		{name: "trailing backslash kept", input: `--cd C:\`, want: []string{"--cd", `C:\`}},
		{name: "toml list with escaped quotes", input: `-c project_doc_fallback_filenames=[\"CLAUDE.md\"]`, want: []string{"-c", `project_doc_fallback_filenames=["CLAUDE.md"]`}},
		{name: "real claude args", input: "--dangerously-skip-permissions --output-format stream-json --verbose", want: []string{"--dangerously-skip-permissions", "--output-format", "stream-json", "--verbose"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := splitArgs(tc.input)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestStripFlag(t *testing.T) {
	tests := []struct {
		name string
		args []string
		flag string
		want []string
	}{
		{name: "removes flag and value", args: []string{"--verbose", "--model", "opus", "--print"}, flag: "--model", want: []string{"--verbose", "--print"}},
		{name: "flag not present", args: []string{"--verbose", "--print"}, flag: "--model", want: []string{"--verbose", "--print"}},
		{name: "flag at end with value", args: []string{"--verbose", "--model", "opus"}, flag: "--model", want: []string{"--verbose"}},
		{name: "empty args", args: []string{}, flag: "--model", want: []string{}},
		{name: "removes equals form", args: []string{"--verbose", "--model=opus", "--print"}, flag: "--model", want: []string{"--verbose", "--print"}},
		{name: "removes equals form at end", args: []string{"--verbose", "--model=opus"}, flag: "--model", want: []string{"--verbose"}},
		{name: "removes bare flag at end", args: []string{"--verbose", "--model"}, flag: "--model", want: []string{"--verbose"}},
		{name: "removes repeated occurrences", args: []string{"--model", "opus", "--verbose", "--model=sonnet"}, flag: "--model", want: []string{"--verbose"}},
		{name: "does not match prefix-only", args: []string{"--model-foo", "bar", "--print"}, flag: "--model", want: []string{"--model-foo", "bar", "--print"}},
		{name: "bare flag in middle preserves next flag", args: []string{"--verbose", "--model", "--print"}, flag: "--model", want: []string{"--verbose", "--print"}},
		{name: "bare flag preserves next flag with dash value", args: []string{"--model", "-x", "--print"}, flag: "--model", want: []string{"-x", "--print"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := stripFlag(tc.args, tc.flag)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestFilterEnv(t *testing.T) {
	tests := []struct {
		name   string
		env    []string
		remove []string
		want   []string
	}{
		{
			name:   "removes single key",
			env:    []string{"FOO=bar", "BAZ=qux", "ANTHROPIC_API_KEY=secret"},
			remove: []string{"ANTHROPIC_API_KEY"},
			want:   []string{"FOO=bar", "BAZ=qux"},
		},
		{
			name:   "removes multiple keys",
			env:    []string{"A=1", "B=2", "C=3"},
			remove: []string{"A", "C"},
			want:   []string{"B=2"},
		},
		{
			name:   "no match returns original",
			env:    []string{"FOO=bar", "BAZ=qux"},
			remove: []string{"NONEXISTENT"},
			want:   []string{"FOO=bar", "BAZ=qux"},
		},
		{
			name:   "empty env returns empty",
			env:    []string{},
			remove: []string{"FOO"},
			want:   []string{},
		},
		{
			name:   "partial key match not removed",
			env:    []string{"ANTHROPIC_API_KEY_OLD=secret", "ANTHROPIC_API_KEY=new"},
			remove: []string{"ANTHROPIC_API_KEY"},
			want:   []string{"ANTHROPIC_API_KEY_OLD=secret"},
		},
		{
			name:   "removes CLAUDECODE and ANTHROPIC_API_KEY together",
			env:    []string{"PATH=/usr/bin", "CLAUDECODE=1", "ANTHROPIC_API_KEY=secret", "HOME=/home/user"},
			remove: []string{"ANTHROPIC_API_KEY", "CLAUDECODE"},
			want:   []string{"PATH=/usr/bin", "HOME=/home/user"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := filterEnv(tc.env, tc.remove...)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestClaudeChildEnv(t *testing.T) {
	tests := []struct {
		name           string
		env            []string
		preserveAPIKey bool
		want           []string
	}{
		{
			name:           "default strips both ANTHROPIC_API_KEY and CLAUDECODE",
			env:            []string{"PATH=/usr/bin", "CLAUDECODE=1", "ANTHROPIC_API_KEY=secret", "HOME=/home/user"},
			preserveAPIKey: false,
			want:           []string{"PATH=/usr/bin", "HOME=/home/user"},
		},
		{
			name:           "preserve keeps ANTHROPIC_API_KEY but still strips CLAUDECODE",
			env:            []string{"PATH=/usr/bin", "CLAUDECODE=1", "ANTHROPIC_API_KEY=secret", "HOME=/home/user"},
			preserveAPIKey: true,
			want:           []string{"PATH=/usr/bin", "ANTHROPIC_API_KEY=secret", "HOME=/home/user"},
		},
		{
			name:           "preserve with no api key in env keeps everything except CLAUDECODE",
			env:            []string{"PATH=/usr/bin", "CLAUDECODE=1", "HOME=/home/user"},
			preserveAPIKey: true,
			want:           []string{"PATH=/usr/bin", "HOME=/home/user"},
		},
		{
			name:           "default with no api key in env still strips CLAUDECODE",
			env:            []string{"PATH=/usr/bin", "CLAUDECODE=1", "HOME=/home/user"},
			preserveAPIKey: false,
			want:           []string{"PATH=/usr/bin", "HOME=/home/user"},
		},
		{
			name:           "preserve does not affect partial-match keys like ANTHROPIC_API_KEY_OLD",
			env:            []string{"ANTHROPIC_API_KEY_OLD=old", "ANTHROPIC_API_KEY=new", "CLAUDECODE=1"},
			preserveAPIKey: true,
			want:           []string{"ANTHROPIC_API_KEY_OLD=old", "ANTHROPIC_API_KEY=new"},
		},
		{
			// names spelled out rather than derived from sessionEnvVars: dropping one from the
			// production list must fail here, which a tautological loop over it would not catch
			name: "strips every Claude Code session marker",
			env: []string{
				"PATH=/usr/bin", "CLAUDECODE=1", "CLAUDE_CODE_ENTRYPOINT=cli",
				"CLAUDE_CODE_EXECPATH=/usr/bin/claude", "CLAUDE_CODE_SESSION_ID=abc",
				"CLAUDE_CODE_CHILD_SESSION=1", "CLAUDE_CODE_BRIDGE_SESSION_ID=def",
				"CLAUDE_CODE_MESSAGING_SOCKET=/tmp/sock", "CLAUDE_CODE_MESSAGING_TOKEN=tok",
				"CLAUDE_PID=123", "CLAUDE_EFFORT=high", "CLAUDE_CODE=1",
				"CLAUDE_CODE_PARENT_SESSION_ID=ghi", "CLAUDE_CODE_SSE_PORT=5000", "HOME=/home/user",
			},
			preserveAPIKey: false,
			want:           []string{"PATH=/usr/bin", "HOME=/home/user"},
		},
		{
			name: "preserve keeps api key but still strips every session marker",
			env: []string{
				"ANTHROPIC_API_KEY=secret", "CLAUDECODE=1", "CLAUDE_CODE_ENTRYPOINT=cli",
				"CLAUDE_CODE_EXECPATH=/usr/bin/claude", "CLAUDE_CODE_SESSION_ID=abc",
				"CLAUDE_CODE_CHILD_SESSION=1", "CLAUDE_CODE_BRIDGE_SESSION_ID=def",
				"CLAUDE_CODE_MESSAGING_SOCKET=/tmp/sock", "CLAUDE_CODE_MESSAGING_TOKEN=tok",
				"CLAUDE_PID=123", "CLAUDE_EFFORT=high", "PATH=/usr/bin",
			},
			preserveAPIKey: true,
			want:           []string{"ANTHROPIC_API_KEY=secret", "PATH=/usr/bin"},
		},
		{
			// a CLAUDE_CODE_* prefix strip would eat these; they configure the child and must survive
			name: "keeps user-set CLAUDE_CODE_ config vars while stripping session markers",
			env: []string{
				"CLAUDE_CODE_USE_BEDROCK=1", "CLAUDE_CODE_USE_VERTEX=1",
				"CLAUDE_CODE_MAX_OUTPUT_TOKENS=8192", "CLAUDE_CODE_SUBAGENT_MODEL=haiku",
				"CLAUDE_CONFIG_DIR=/custom/config", "CLAUDE_CODE_SESSION_ID=abc", "CLAUDECODE=1",
			},
			preserveAPIKey: false,
			want: []string{
				"CLAUDE_CODE_USE_BEDROCK=1", "CLAUDE_CODE_USE_VERTEX=1",
				"CLAUDE_CODE_MAX_OUTPUT_TOKENS=8192", "CLAUDE_CODE_SUBAGENT_MODEL=haiku",
				"CLAUDE_CONFIG_DIR=/custom/config",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := claudeChildEnv(tc.env, tc.preserveAPIKey)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestClaudeExecutor_parseStream_largeLines(t *testing.T) {
	// test that lines of arbitrary length are handled without limit

	tests := []struct {
		name string
		size int
	}{
		{"100KB line", 100 * 1024},
		{"500KB line", 500 * 1024},
		{"1MB line", 1024 * 1024},
		{"2MB line", 2 * 1024 * 1024},
		{"65MB line", 65 * 1024 * 1024},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.size >= 65*1024*1024 && testing.Short() {
				t.Skip("skipping 65MB allocation in short mode")
			}
			// create a large text payload
			largeText := strings.Repeat("x", tc.size)
			jsonLine := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + largeText + `"}}`

			e := &ClaudeExecutor{}
			result := e.parseStream(context.Background(), strings.NewReader(jsonLine), func() {})

			require.NoError(t, result.Error, "should handle %d byte line without error", tc.size)
			assert.Len(t, result.Output, tc.size, "output should contain full text")
		})
	}
}

func TestClaudeExecutor_parseStream_multipleLargeLines(t *testing.T) {
	// test multiple large lines in sequence (simulates parallel agent output)
	lineSize := 200 * 1024 // 200KB per line
	numLines := 5          // simulate 5 parallel agents

	lines := make([]string, 0, numLines)
	for i := range numLines {
		text := strings.Repeat(string(rune('a'+i)), lineSize)
		lines = append(lines, `{"type":"content_block_delta","delta":{"type":"text_delta","text":"`+text+`"}}`)
	}
	input := strings.Join(lines, "\n")

	e := &ClaudeExecutor{}
	result := e.parseStream(context.Background(), strings.NewReader(input), func() {})

	require.NoError(t, result.Error)
	assert.Len(t, result.Output, lineSize*numLines, "should contain all output from all lines")
}

func TestPatternMatchError_Error(t *testing.T) {
	err := &PatternMatchError{Pattern: "rate limit exceeded", HelpCmd: "claude /usage"}
	assert.Equal(t, `detected error pattern: "rate limit exceeded"`, err.Error())
}

// enumeratedAPIErrorCodes mirrors the API Error codes in the default claude_error_patterns (#419):
// specific hard-error codes, not a bare "API Error:" substring that would match narrated "API error:" prose.
var enumeratedAPIErrorCodes = []string{"API Error: 400", "API Error: 401", "API Error: 403", "API Error: 404", "API Error: 413", "API Error: 429", "API Error: 500"}

func TestMatchPattern(t *testing.T) {
	tests := []struct {
		name     string
		output   string
		patterns []string
		want     string
	}{
		{name: "no patterns", output: "some output", patterns: nil, want: ""},
		{name: "empty patterns slice", output: "some output", patterns: []string{}, want: ""},
		{name: "no match", output: "everything is fine", patterns: []string{"error", "failed"}, want: ""},
		{name: "exact match", output: "You've hit your limit", patterns: []string{"You've hit your limit"}, want: "You've hit your limit"},
		{name: "substring match", output: "Error: You've hit your limit today", patterns: []string{"hit your limit"}, want: "hit your limit"},
		{name: "case insensitive", output: "YOU'VE HIT YOUR LIMIT", patterns: []string{"you've hit your limit"}, want: "you've hit your limit"},
		{name: "mixed case match", output: "Rate Limit Exceeded", patterns: []string{"rate limit exceeded"}, want: "rate limit exceeded"},
		{name: "first pattern wins", output: "rate limit and quota exceeded", patterns: []string{"rate limit", "quota exceeded"}, want: "rate limit"},
		{name: "second pattern matches", output: "your quota exceeded the limit", patterns: []string{"rate limit", "quota exceeded"}, want: "quota exceeded"},
		{name: "empty pattern skipped", output: "some text", patterns: []string{"", "some"}, want: "some"},
		{name: "whitespace in pattern", output: "rate  limit", patterns: []string{"rate  limit"}, want: "rate  limit"},
		{name: "multiline output", output: "line1\nYou've hit your limit\nline3", patterns: []string{"hit your limit"}, want: "hit your limit"},
		{name: "api error 500", output: `API Error: 500 {"type":"error","error":{"type":"api_error","message":"Internal server error"}}`, patterns: []string{"API Error:"}, want: "API Error:"},
		{name: "not logged in", output: "Not logged in · Please run /login", patterns: []string{"Not logged in"}, want: "Not logged in"},
		// #419: enumerated API Error codes must not match narrated "API error:" prose (case-insensitive)
		{name: "narrated api error prose not matched by enumerated codes",
			output:   `isExpectedAuthMessage matching ("API error: Unauthorized Error", "Unauthorized Error")`,
			patterns: enumeratedAPIErrorCodes, want: ""},
		{name: "genuine api error 500 matched by enumerated code",
			output:   `API Error: 500 {"type":"error"}`,
			patterns: enumeratedAPIErrorCodes, want: "API Error: 500"},
		{name: "genuine api error 401 matched by enumerated code",
			output: "API Error: 401 Unauthorized", patterns: enumeratedAPIErrorCodes, want: "API Error: 401"},
		// #425: "individual spend" sits between "your" and "limit", so the older entries cannot cover this wording
		{name: "individual spend limit missed by older limit patterns",
			output:   "You've hit your individual spend limit · run /usage-credits to raise it, or visit claude.ai/admin-settings/usage",
			patterns: []string{"You've hit your limit", "You've hit your session limit"}, want: ""},
		{name: "individual spend limit matched by its own pattern",
			output:   "You've hit your individual spend limit · run /usage-credits to raise it, or visit claude.ai/admin-settings/usage",
			patterns: []string{"You've hit your individual spend limit"}, want: "You've hit your individual spend limit"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := matchPattern(tc.output, tc.patterns)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestClaudeExecutor_Run_ErrorPattern(t *testing.T) {
	tests := []struct {
		name        string
		output      string
		patterns    []string
		wantError   bool
		wantPattern string
		wantHelpCmd string
		wantOutput  string
	}{
		{
			name:       "no patterns configured",
			output:     `{"type":"content_block_delta","delta":{"type":"text_delta","text":"You've hit your limit"}}`,
			patterns:   nil,
			wantError:  false,
			wantOutput: "You've hit your limit",
		},
		{
			name:       "pattern not matched",
			output:     `{"type":"content_block_delta","delta":{"type":"text_delta","text":"Task completed successfully"}}`,
			patterns:   []string{"rate limit", "quota exceeded"},
			wantError:  false,
			wantOutput: "Task completed successfully",
		},
		{
			name:        "pattern matched",
			output:      `{"type":"assistant","error":"rate_limit","is_api_error_message":true,"message":{"content":[{"type":"text","text":"Error: You've hit your limit for today"}]}}`,
			patterns:    []string{"hit your limit"},
			wantError:   true,
			wantPattern: "hit your limit",
			wantHelpCmd: "claude /usage",
			wantOutput:  "Error: You've hit your limit for today",
		},
		{
			name:        "case insensitive match",
			output:      `{"type":"assistant","error":"rate_limit","is_api_error_message":true,"message":{"content":[{"type":"text","text":"RATE LIMIT EXCEEDED"}]}}`,
			patterns:    []string{"rate limit exceeded"},
			wantError:   true,
			wantPattern: "rate limit exceeded",
			wantHelpCmd: "claude /usage",
			wantOutput:  "RATE LIMIT EXCEEDED",
		},
		{
			name:        "first matching pattern returned",
			output:      `{"type":"assistant","error":"rate_limit","is_api_error_message":true,"message":{"content":[{"type":"text","text":"rate limit and quota exceeded"}]}}`,
			patterns:    []string{"rate limit", "quota exceeded"},
			wantError:   true,
			wantPattern: "rate limit",
			wantHelpCmd: "claude /usage",
			wantOutput:  "rate limit and quota exceeded",
		},
		{
			name:        "not logged in detected as error",
			output:      "Not logged in \u00b7 Please run /login\n",
			patterns:    []string{"Not logged in"},
			wantError:   true,
			wantPattern: "Not logged in",
			wantHelpCmd: "claude /usage",
			wantOutput:  "Not logged in \u00b7 Please run /login\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := &mocks.CommandRunnerMock{
				RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
					return strings.NewReader(tc.output), func() error { return nil }, nil
				},
			}
			e := &ClaudeExecutor{
				cmdRunner:     mock,
				ErrorPatterns: tc.patterns,
			}

			result := e.Run(context.Background(), "test prompt")

			assert.Equal(t, tc.wantOutput, result.Output)

			if tc.wantError {
				require.Error(t, result.Error)
				var patternErr *PatternMatchError
				require.ErrorAs(t, result.Error, &patternErr)
				assert.Equal(t, tc.wantPattern, patternErr.Pattern)
				assert.Equal(t, tc.wantHelpCmd, patternErr.HelpCmd)
			} else {
				require.NoError(t, result.Error)
			}
		})
	}
}

func TestClaudeExecutor_Run_WaitError_WithOutputAndErrorPattern(t *testing.T) {
	// non-zero exit + output matching error pattern → PatternMatchError takes precedence
	jsonStream := "Error: Claude Code cannot be launched inside another Claude Code session.\n"

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(jsonStream), func() error { return errors.New("exit status 1") }, nil
		},
	}
	e := &ClaudeExecutor{
		cmdRunner:     mock,
		ErrorPatterns: []string{"cannot be launched inside another Claude Code session"},
	}

	result := e.Run(context.Background(), "test prompt")

	require.Error(t, result.Error)
	var patternErr *PatternMatchError
	require.ErrorAs(t, result.Error, &patternErr)
	assert.Equal(t, "cannot be launched inside another Claude Code session", patternErr.Pattern)
	assert.Contains(t, result.Output, "cannot be launched inside another Claude Code session")
	assert.Empty(t, result.Signal)
}

func TestClaudeExecutor_Run_WaitErrorPromotesNarrationEvenWithSignal(t *testing.T) {
	// a non-zero exit promotes surfaced output regardless of any signal: a successful
	// run often emits no marker by design, so signal absence cannot stand in for
	// failure. the process failed here, so wrapper-style narration is authoritative.
	jsonStream := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"You've hit your limit <<<RALPHEX:ALL_TASKS_DONE>>>"}}`

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(jsonStream), func() error { return errors.New("exit status 1") }, nil
		},
	}
	e := &ClaudeExecutor{
		cmdRunner:     mock,
		ErrorPatterns: []string{"hit your limit"},
	}

	result := e.Run(context.Background(), "test prompt")

	var patternErr *PatternMatchError
	require.ErrorAs(t, result.Error, &patternErr)
	assert.Equal(t, "hit your limit", patternErr.Pattern)
	assert.Contains(t, result.Output, "You've hit your limit")
	assert.Equal(t, "<<<RALPHEX:ALL_TASKS_DONE>>>", result.Signal)
}

func TestClaudeExecutor_Run_ErrorPattern_WithSignal(t *testing.T) {
	// error pattern should still be detected even when output contains a signal
	jsonStream := `{"type":"assistant","error":"rate_limit","is_api_error_message":true,"message":{"content":[{"type":"text","text":"You've hit your limit <<<RALPHEX:ALL_TASKS_DONE>>>"}]}}`

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(jsonStream), func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{
		cmdRunner:     mock,
		ErrorPatterns: []string{"hit your limit"},
	}

	result := e.Run(context.Background(), "test prompt")

	// should have error due to pattern match
	require.Error(t, result.Error)
	var patternErr *PatternMatchError
	require.ErrorAs(t, result.Error, &patternErr)
	assert.Equal(t, "hit your limit", patternErr.Pattern)

	// should preserve output and signal
	assert.Contains(t, result.Output, "You've hit your limit")
	assert.Equal(t, "<<<RALPHEX:ALL_TASKS_DONE>>>", result.Signal)
}

func TestClaudeExecutor_Run_AssistantNarrationDoesNotTriggerPattern(t *testing.T) {
	tests := []struct {
		name       string
		fixture    string
		wantOutput string
		wantSignal string
	}{
		{
			name:       "limit phrase",
			fixture:    "narrated-limit.jsonl",
			wantOutput: "You've hit your session limit",
		},
		{
			name:       "error phrase after completion signal",
			fixture:    "narrated-error-signal.jsonl",
			wantOutput: "API Error: 500",
			wantSignal: status.Completed,
		},
		{
			name:       "retry phrase",
			fixture:    "narrated-retry.jsonl",
			wantOutput: "API Error: 529",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := &mocks.CommandRunnerMock{
				RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
					return strings.NewReader(readClaudeFixture(t, tc.fixture)), func() error { return nil }, nil
				},
			}
			e := &ClaudeExecutor{
				cmdRunner:     mock,
				LimitPatterns: []string{"You've hit your session limit"},
				ErrorPatterns: []string{"You've hit your session limit", "API Error: 500"},
				RetryPatterns: []string{"API Error: 529"},
			}

			result := e.Run(context.Background(), "test prompt")

			assert.Contains(t, result.Output, tc.wantOutput)
			assert.Equal(t, tc.wantSignal, result.Signal)
			assert.Empty(t, result.DiagnosticText)
			require.NoError(t, result.Error,
				"ordinary assistant narration in a clean successful stream must not be pattern authority")
		})
	}
}

func TestClaudeExecutor_Run_WeeklyLimitWithStockPatterns(t *testing.T) {
	stream := readClaudeFixture(t, "diagnostic-rate-limit.jsonl")
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(stream), func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{
		cmdRunner: mock,
		LimitPatterns: strings.Split("You've hit your limit,You've hit your session limit,You've hit your weekly limit,API Error: 429,"+
			"Your usage allocation has been disabled by your admin,You've hit your org's monthly usage limit,You've hit your individual spend limit", ","),
		ErrorPatterns: strings.Split("You've hit your limit,You've hit your session limit,You've hit your weekly limit,"+
			"API Error: 400,API Error: 401,API Error: 403,API Error: 404,API Error: 413,API Error: 429,API Error: 500,"+
			"cannot be launched inside another Claude Code session,Not logged in,Your usage allocation has been disabled by your admin,"+
			"You've hit your org's monthly usage limit,You've hit your individual spend limit", ","),
	}

	result := e.Run(t.Context(), "test prompt")

	var limitErr *LimitPatternError
	require.ErrorAs(t, result.Error, &limitErr)
	assert.Equal(t, "You've hit your weekly limit", limitErr.Pattern)
	assert.Contains(t, result.DiagnosticText, "API Error: 429")
}

func TestClaudeExecutor_Run_GenuineDiagnosticsMatchPatterns(t *testing.T) {
	tests := []struct {
		name           string
		fixture        string
		waitErr        error
		limitPat       []string
		errorPat       []string
		retryPat       []string
		wantPattern    string
		wantKind       string
		diagnosticOnly bool
	}{
		{
			name:        "clean structured rate limit",
			fixture:     "diagnostic-rate-limit.jsonl",
			limitPat:    []string{"You've hit your weekly limit"},
			wantPattern: "You've hit your weekly limit",
			wantKind:    "limit",
		},
		{
			name:        "clean structured api error",
			fixture:     "diagnostic-api-error.jsonl",
			errorPat:    []string{"API Error: 500"},
			wantPattern: "API Error: 500",
			wantKind:    "error",
		},
		{
			name:        "clean structured authentication error",
			fixture:     "diagnostic-authentication.jsonl",
			errorPat:    []string{"API Error: 401"},
			wantPattern: "API Error: 401",
			wantKind:    "error",
		},
		{
			name:        "clean structured retry error",
			fixture:     "diagnostic-retry.jsonl",
			retryPat:    []string{"API Error: 529"},
			wantPattern: "API Error: 529",
			wantKind:    "retry",
		},
		{
			name:           "clean metadata-only assistant limit",
			fixture:        `{"type":"assistant","error":"rate_limit","api_error_status":429,"is_api_error_message":true}`,
			limitPat:       []string{"API Error: 429"},
			wantPattern:    "API Error: 429",
			wantKind:       "limit",
			diagnosticOnly: true,
		},
		{
			name:           "clean metadata-only result retry",
			fixture:        `{"type":"result","is_error":true,"api_error_status":529,"error":"api_error"}`,
			retryPat:       []string{"API Error: 529"},
			wantPattern:    "API Error: 529",
			wantKind:       "retry",
			diagnosticOnly: true,
		},
		{
			name:           "clean explicit error result text",
			fixture:        `{"type":"error","result":"API Error: 401 authentication failed"}`,
			errorPat:       []string{"API Error: 401"},
			wantPattern:    "API Error: 401",
			wantKind:       "error",
			diagnosticOnly: true,
		},
		{
			name:        "non-zero non-json limit stderr",
			fixture:     "You've hit your session limit · resets 1pm\n",
			waitErr:     errors.New("exit status 1"),
			limitPat:    []string{"You've hit your session limit"},
			wantPattern: "You've hit your session limit",
			wantKind:    "limit",
		},
		{
			name:        "non-zero non-json authentication stderr",
			fixture:     "Not logged in · Please run /login\n",
			waitErr:     errors.New("exit status 1"),
			errorPat:    []string{"Not logged in"},
			wantPattern: "Not logged in",
			wantKind:    "error",
		},
		{
			name:        "non-zero non-json wrapper timeout",
			fixture:     "run turn: context deadline exceeded: FYA_TRANSIENT_TIMEOUT\n",
			waitErr:     errors.New("exit status 1"),
			retryPat:    []string{"FYA_TRANSIENT_TIMEOUT"},
			wantPattern: "FYA_TRANSIENT_TIMEOUT",
			wantKind:    "retry",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stream := tc.fixture
			if strings.HasSuffix(tc.fixture, ".jsonl") {
				stream = readClaudeFixture(t, tc.fixture)
			}
			mock := &mocks.CommandRunnerMock{
				RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
					return strings.NewReader(stream), func() error { return tc.waitErr }, nil
				},
			}
			e := &ClaudeExecutor{
				cmdRunner:     mock,
				LimitPatterns: tc.limitPat,
				ErrorPatterns: tc.errorPat,
				RetryPatterns: tc.retryPat,
			}

			result := e.Run(context.Background(), "test prompt")

			switch tc.wantKind {
			case "limit":
				var patternErr *LimitPatternError
				require.ErrorAs(t, result.Error, &patternErr)
				assert.Equal(t, tc.wantPattern, patternErr.Pattern)
			case "error":
				var patternErr *PatternMatchError
				require.ErrorAs(t, result.Error, &patternErr)
				assert.Equal(t, tc.wantPattern, patternErr.Pattern)
			case "retry":
				var patternErr *RetryPatternError
				require.ErrorAs(t, result.Error, &patternErr)
				assert.Equal(t, tc.wantPattern, patternErr.Pattern)
			default:
				t.Fatalf("unknown error kind %q", tc.wantKind)
			}
			assert.Contains(t, result.DiagnosticText, tc.wantPattern)
			if !tc.diagnosticOnly {
				assert.Contains(t, result.Output, tc.wantPattern)
			}
		})
	}
}

func TestClaudeExecutor_Run_RecoveredAPIRetryDoesNotTriggerPattern(t *testing.T) {
	tests := []struct {
		name       string
		retryEvent string
		finalText  string
		wantSignal string
		limitPat   []string
		errorPat   []string
		retryPat   []string
	}{
		{
			name:       "transient retry followed by success",
			retryEvent: `{"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"error_status":529,"error":"api_error"}`,
			finalText:  "completed after Claude recovered",
			retryPat:   []string{"API Error: 529"},
		},
		{
			name:       "rate-limit retry followed by completion signal",
			retryEvent: `{"type":"system","subtype":"api_retry","attempt":1,"max_retries":10,"error_status":429,"error":"rate_limit"}`,
			finalText:  "completed after Claude recovered " + status.Completed,
			wantSignal: status.Completed,
			limitPat:   []string{"API Error: 429"},
			errorPat:   []string{"API Error: 429"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lines := make([]string, 0, recentBlockCount+4)
			lines = append(lines, tc.retryEvent)
			for i := range recentBlockCount + 1 {
				lines = append(lines, fmt.Sprintf(
					`{"type":"content_block_delta","delta":{"type":"text_delta","text":"ordinary work %d"}}`, i))
			}
			lines = append(lines,
				fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":%q}]}}`, tc.finalText),
				fmt.Sprintf(`{"type":"result","subtype":"success","is_error":false,"result":%q}`, tc.finalText))

			mock := &mocks.CommandRunnerMock{
				RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
					return strings.NewReader(strings.Join(lines, "\n")), func() error { return nil }, nil
				},
			}
			exec := &ClaudeExecutor{
				cmdRunner:     mock,
				LimitPatterns: tc.limitPat,
				ErrorPatterns: tc.errorPat,
				RetryPatterns: tc.retryPat,
			}

			result := exec.Run(context.Background(), "test prompt")

			require.NoError(t, result.Error)
			assert.Equal(t, tc.wantSignal, result.Signal)
			assert.Empty(t, result.DiagnosticText)
			assert.Contains(t, result.Output, tc.finalText)
		})
	}
}

func TestClaudeExecutor_Run_OutcomeProvenanceMatrix(t *testing.T) {
	const (
		limitPhrase = "LIMIT_DIAGNOSTIC"
		errorPhrase = "ERROR_DIAGNOSTIC"
		retryPhrase = "TRANSIENT_RETRY"
	)

	delta := func(text string) string {
		return fmt.Sprintf(`{"type":"content_block_delta","delta":{"type":"text_delta","text":%q}}`, text)
	}
	diagnostic := func(text string) string {
		return fmt.Sprintf(`{"type":"assistant","error":"api_error","is_api_error_message":true,`+
			`"message":{"content":[{"type":"text","text":%q}]}}`, text)
	}
	withSignal := func(text string) string {
		return text + " " + status.Completed
	}

	exitErr := errors.New("exit status 1")
	tests := []struct {
		name       string
		stream     string
		waitErr    error
		idle       bool
		wantKind   string
		wantSignal string
		wantIdle   bool
	}{
		{
			name:   "clean ordinary matching narration ignored",
			stream: delta("documentation quotes " + limitPhrase),
		},
		{
			name:     "clean trusted diagnostic uses retry precedence",
			stream:   diagnostic(retryPhrase + " " + limitPhrase + " " + errorPhrase),
			wantKind: "retry",
		},
		{
			name:       "clean signal protects neighboring ordinary narration",
			stream:     delta(withSignal("done")) + "\n" + delta("documentation quotes "+errorPhrase),
			wantSignal: status.Completed,
		},
		{
			name:       "clean trusted diagnostic with signal skips retry then uses limit precedence",
			stream:     diagnostic(withSignal(retryPhrase + " " + limitPhrase + " " + errorPhrase)),
			wantKind:   "limit",
			wantSignal: status.Completed,
		},
		{
			name:     "failed ordinary output without match keeps process error",
			stream:   delta("partial ordinary output"),
			waitErr:  exitErr,
			wantKind: "process",
		},
		{
			name:     "failed matching output supports legacy wrappers",
			stream:   delta("wrapper reported " + limitPhrase),
			waitErr:  exitErr,
			wantKind: "limit",
		},
		{
			name:       "failed narration is authoritative even with a signal",
			stream:     delta(withSignal("done")) + "\n" + delta("documentation quotes "+errorPhrase),
			waitErr:    exitErr,
			wantKind:   "error",
			wantSignal: status.Completed,
		},
		{
			name:       "failed trusted diagnostic overrides signal and process error",
			stream:     delta(withSignal("done")) + "\n" + diagnostic(errorPhrase),
			waitErr:    exitErr,
			wantKind:   "error",
			wantSignal: status.Completed,
		},
		{
			name:     "failed structured diagnostic without surfaced output beats process error",
			stream:   `{"type":"system","subtype":"error","error_status":529,"error":"TRANSIENT_RETRY"}`,
			waitErr:  exitErr,
			wantKind: "retry",
		},
		{
			name:     "idle ordinary output without match is soft timeout",
			stream:   delta("still working"),
			idle:     true,
			wantIdle: true,
		},
		{
			name:     "idle matching output supports legacy wrappers",
			stream:   delta("wrapper reported " + limitPhrase),
			idle:     true,
			wantKind: "limit",
		},
		{
			name:       "idle narration is authoritative even with a signal",
			stream:     delta(withSignal("done")) + "\n" + delta("documentation quotes "+limitPhrase),
			idle:       true,
			wantKind:   "limit",
			wantSignal: status.Completed,
		},
		{
			name:       "idle trusted diagnostic overrides signal",
			stream:     delta(withSignal("done")) + "\n" + diagnostic(errorPhrase),
			idle:       true,
			wantKind:   "error",
			wantSignal: status.Completed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := &mocks.CommandRunnerMock{
				RunFunc: func(ctx context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
					if !tc.idle {
						return strings.NewReader(tc.stream), func() error { return tc.waitErr }, nil
					}
					pr, pw := io.Pipe()
					go func() {
						defer pw.Close()
						fmt.Fprintln(pw, tc.stream)
						<-ctx.Done()
					}()
					return pr, func() error {
						<-ctx.Done()
						return exitErr
					}, nil
				},
			}
			exec := &ClaudeExecutor{
				cmdRunner:     mock,
				LimitPatterns: []string{limitPhrase},
				ErrorPatterns: []string{errorPhrase},
				RetryPatterns: []string{retryPhrase},
			}
			if tc.idle {
				exec.IdleTimeout = 100 * time.Millisecond
			}

			result := exec.Run(context.Background(), "test prompt")

			assert.Equal(t, tc.wantSignal, result.Signal)
			assert.Equal(t, tc.wantIdle, result.IdleTimedOut)
			switch tc.wantKind {
			case "":
				require.NoError(t, result.Error)
			case "process":
				require.Error(t, result.Error)
				assert.Contains(t, result.Error.Error(), "claude exited with error")
			case "retry":
				var patternErr *RetryPatternError
				require.ErrorAs(t, result.Error, &patternErr)
				assert.Equal(t, retryPhrase, patternErr.Pattern)
			case "limit":
				var patternErr *LimitPatternError
				require.ErrorAs(t, result.Error, &patternErr)
				assert.Equal(t, limitPhrase, patternErr.Pattern)
				assert.Equal(t, "claude /usage", patternErr.HelpCmd)
			case "error":
				var patternErr *PatternMatchError
				require.ErrorAs(t, result.Error, &patternErr)
				assert.Equal(t, errorPhrase, patternErr.Pattern)
				assert.Equal(t, "claude /usage", patternErr.HelpCmd)
			default:
				t.Fatalf("unknown error kind %q", tc.wantKind)
			}
		})
	}
}

func TestClaudeExecutor_Run_ParentCancellationBeatsTrustedDiagnostic(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	stream := `{"type":"assistant","error":"rate_limit","is_api_error_message":true,` +
		`"message":{"content":[{"type":"text","text":"LIMIT_DIAGNOSTIC"}]}}`
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(stream), func() error {
				cancel()
				return context.Canceled
			}, nil
		},
	}
	exec := &ClaudeExecutor{cmdRunner: mock, LimitPatterns: []string{"LIMIT_DIAGNOSTIC"}}

	result := exec.Run(ctx, "test prompt")

	require.ErrorIs(t, result.Error, context.Canceled)
	var limitErr *LimitPatternError
	assert.NotErrorAs(t, result.Error, &limitErr)
	assert.Contains(t, result.DiagnosticText, "LIMIT_DIAGNOSTIC")
}

func TestClaudeExecutor_Run_EvictsStaleTrustedDiagnostic(t *testing.T) {
	const stalePattern = "STALE_LIMIT_DIAGNOSTIC"
	diagnostic := func(text string) string {
		return fmt.Sprintf(`{"type":"assistant","error":"api_error","is_api_error_message":true,`+
			`"message":{"content":[{"type":"text","text":%q}]}}`, text)
	}
	lines := make([]string, 0, recentBlockCount+1)
	lines = append(lines, diagnostic(stalePattern))
	for i := range recentBlockCount {
		lines = append(lines, diagnostic(fmt.Sprintf("newer diagnostic %d", i)))
	}
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(strings.Join(lines, "\n")), func() error { return nil }, nil
		},
	}
	exec := &ClaudeExecutor{cmdRunner: mock, LimitPatterns: []string{stalePattern}}

	result := exec.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)
	assert.Contains(t, result.Output, stalePattern, "full surfaced output remains available")
	assert.NotContains(t, result.DiagnosticText, stalePattern, "stale trusted input must leave the bounded window")
	assert.Contains(t, result.DiagnosticText, "newer diagnostic 9")
}

func readClaudeFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "claude", name)) //nolint:gosec // name comes from test cases
	require.NoError(t, err)
	return string(data)
}

func TestLimitPatternError_Error(t *testing.T) {
	err := &LimitPatternError{Pattern: "You've hit your limit", HelpCmd: "claude /usage"}
	assert.Equal(t, `detected limit pattern: "You've hit your limit"`, err.Error())
}

func TestRetryPatternError_Error(t *testing.T) {
	err := &RetryPatternError{Pattern: "FYA_TRANSIENT_TIMEOUT"}
	assert.Equal(t, `detected retry pattern: "FYA_TRANSIENT_TIMEOUT"`, err.Error())
}

func TestClaudeExecutor_Run_DetectsRetryPatternFromNonJSONLine(t *testing.T) {
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			out := "2026/06/02 13:18:04.138 [ERROR] run turn: turn canceled: " +
				"context deadline exceeded: FYA_TRANSIENT_TIMEOUT: claude turn did not complete before fya turn timeout\n"
			return strings.NewReader(out), func() error { return errors.New("exit status 1") }, nil
		},
	}
	e := &ClaudeExecutor{cmdRunner: mock, RetryPatterns: []string{"FYA_TRANSIENT_TIMEOUT"}}

	result := e.Run(context.Background(), "test prompt")

	var retryErr *RetryPatternError
	require.ErrorAs(t, result.Error, &retryErr)
	assert.Equal(t, "FYA_TRANSIENT_TIMEOUT", retryErr.Pattern)
	assert.Contains(t, result.Output, "FYA_TRANSIENT_TIMEOUT")
}

func TestClaudeExecutor_Run_RetryPatternTakesPriorityOverLimitAndError(t *testing.T) {
	// when a trusted diagnostic matches retry, limit, and error patterns at once,
	// retry wins (highest priority)
	jsonStream := `{"type":"assistant","error":"api_error","is_api_error_message":true,"message":{"content":[{"type":"text",` +
		`"text":"FYA_TRANSIENT_TIMEOUT and You've hit your limit and API Error: 500"}]}}`
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(jsonStream), func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{
		cmdRunner:     mock,
		RetryPatterns: []string{"FYA_TRANSIENT_TIMEOUT"},
		LimitPatterns: []string{"You've hit your limit"},
		ErrorPatterns: []string{"API Error:"},
	}

	result := e.Run(context.Background(), "test prompt")

	var retryErr *RetryPatternError
	require.ErrorAs(t, result.Error, &retryErr, "retry pattern must win over limit and error patterns")
	assert.Equal(t, "FYA_TRANSIENT_TIMEOUT", retryErr.Pattern)
}

func TestClaudeExecutor_Run_RetryPatternSkippedWhenSignalPresent(t *testing.T) {
	// a stray retry marker must not discard a completed run: when claude emits a completion
	// signal, retry detection is skipped so the signal survives instead of forcing a re-run.
	jsonStream := `{"type":"content_block_delta","delta":{"type":"text_delta",` +
		`"text":"done FYA_TRANSIENT_TIMEOUT <<<RALPHEX:ALL_TASKS_DONE>>>"}}`
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(jsonStream), func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{cmdRunner: mock, RetryPatterns: []string{"FYA_TRANSIENT_TIMEOUT"}}

	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error, "retry pattern must not fire when a completion signal is present")
	assert.Equal(t, status.Completed, result.Signal, "completion signal must survive")
}

func TestClaudeExecutor_Run_IdleTimeoutDetectsRetryPattern(t *testing.T) {
	// when idle timeout fires after a transient retry marker, the retry pattern should be detected
	// instead of silently returning an idle timeout, so the phase retries the session.
	pr, pw := io.Pipe()

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(ctx context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			go func() {
				defer pw.Close()
				fmt.Fprintln(pw, `{"type":"content_block_delta","delta":{"type":"text_delta","text":"FYA_TRANSIENT_TIMEOUT"}}`)
				<-ctx.Done()
			}()
			return pr, func() error {
				<-ctx.Done()
				return errors.New("signal: killed")
			}, nil
		},
	}

	e := &ClaudeExecutor{
		cmdRunner:     mock,
		IdleTimeout:   100 * time.Millisecond,
		RetryPatterns: []string{"FYA_TRANSIENT_TIMEOUT"},
	}
	result := e.Run(context.Background(), "test prompt")

	var retryErr *RetryPatternError
	require.ErrorAs(t, result.Error, &retryErr, "should return RetryPatternError")
	assert.Equal(t, "FYA_TRANSIENT_TIMEOUT", retryErr.Pattern)
	assert.False(t, result.IdleTimedOut, "IdleTimedOut should not be set when pattern matched")
}

func TestClaudeExecutor_Run_IdleTimeoutFires(t *testing.T) {
	// idle timeout fires when no output comes after the first line
	pr, pw := io.Pipe()

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(ctx context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			go func() {
				defer pw.Close()
				// send one line then go silent, simulating a hang
				fmt.Fprintln(pw, `{"type":"content_block_delta","delta":{"type":"text_delta","text":"hello"}}`)
				<-ctx.Done() // wait for idle timeout to cancel context and kill process
			}()
			return pr, func() error {
				<-ctx.Done()
				return errors.New("signal: killed")
			}, nil
		},
	}

	e := &ClaudeExecutor{cmdRunner: mock, IdleTimeout: 100 * time.Millisecond}
	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)
	assert.Equal(t, "hello", result.Output)
	assert.True(t, result.IdleTimedOut, "IdleTimedOut should be set when idle timeout fires")
}

func TestClaudeExecutor_Run_IdleTimeoutNotFiredOnContinuousOutput(t *testing.T) {
	// continuous output keeps resetting the timer, so idle timeout never fires
	pr, pw := io.Pipe()

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			go func() {
				defer pw.Close()
				for range 5 {
					fmt.Fprintln(pw, `{"type":"content_block_delta","delta":{"type":"text_delta","text":"x"}}`)
					time.Sleep(30 * time.Millisecond) // well within idle timeout
				}
			}()
			return pr, func() error { return nil }, nil
		},
	}

	e := &ClaudeExecutor{cmdRunner: mock, IdleTimeout: 200 * time.Millisecond}
	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)
	assert.Equal(t, "xxxxx", result.Output)
}

func TestClaudeExecutor_Run_IdleTimeoutDisabledWhenZero(t *testing.T) {
	// default behavior: IdleTimeout=0 means no idle timeout, runs normally
	jsonStream := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"output"}}`

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(jsonStream), func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{cmdRunner: mock} // IdleTimeout is zero (default)

	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)
	assert.Equal(t, "output", result.Output)
	assert.Zero(t, e.IdleTimeout)
	assert.False(t, result.IdleTimedOut, "IdleTimedOut should be false when idle timeout is disabled")
}

func TestClaudeExecutor_Run_IdleTimeoutWithSessionTimeout(t *testing.T) {
	// when both session timeout and idle timeout are set, idle timeout fires first
	// if the session goes silent, even though session timeout is still alive
	pr, pw := io.Pipe()

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(ctx context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			go func() {
				defer pw.Close()
				fmt.Fprintln(pw, `{"type":"content_block_delta","delta":{"type":"text_delta","text":"hello"}}`)
				<-ctx.Done()
			}()
			return pr, func() error {
				<-ctx.Done()
				return errors.New("signal: killed")
			}, nil
		},
	}

	// session timeout is 5s (long), idle timeout is 100ms (short) — idle fires first
	sessionCtx, sessionCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer sessionCancel()

	e := &ClaudeExecutor{cmdRunner: mock, IdleTimeout: 100 * time.Millisecond}
	result := e.Run(sessionCtx, "test prompt")

	require.NoError(t, result.Error, "idle timeout should not produce an error")
	assert.Equal(t, "hello", result.Output)
	require.NoError(t, sessionCtx.Err(), "session timeout context should still be alive")
	assert.True(t, result.IdleTimedOut, "IdleTimedOut should be set when idle timeout fires")
}

func TestClaudeExecutor_Run_IdleTimeoutDetectsLimitPattern(t *testing.T) {
	// when idle timeout fires after a rate-limit message, the limit pattern should be detected
	// instead of silently returning success. this ensures runWithLimitRetry can wait-and-retry.
	pr, pw := io.Pipe()

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(ctx context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			go func() {
				defer pw.Close()
				// print rate limit message then go silent
				fmt.Fprintln(pw, `{"type":"content_block_delta","delta":{"type":"text_delta","text":"You've hit your limit"}}`)
				<-ctx.Done()
			}()
			return pr, func() error {
				<-ctx.Done()
				return errors.New("signal: killed")
			}, nil
		},
	}

	e := &ClaudeExecutor{
		cmdRunner:     mock,
		IdleTimeout:   100 * time.Millisecond,
		LimitPatterns: []string{"You've hit your limit"},
	}
	result := e.Run(context.Background(), "test prompt")

	var limitErr *LimitPatternError
	require.ErrorAs(t, result.Error, &limitErr, "should return LimitPatternError")
	assert.Equal(t, "You've hit your limit", limitErr.Pattern)
	assert.False(t, result.IdleTimedOut, "IdleTimedOut should not be set when pattern matched")
}

func TestClaudeExecutor_Run_IdleTimeoutDetectsErrorPattern(t *testing.T) {
	// when idle timeout fires after an error pattern message, the error pattern should be detected
	pr, pw := io.Pipe()

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(ctx context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			go func() {
				defer pw.Close()
				fmt.Fprintln(pw, `{"type":"content_block_delta","delta":{"type":"text_delta","text":"API Error: something broke"}}`)
				<-ctx.Done()
			}()
			return pr, func() error {
				<-ctx.Done()
				return errors.New("signal: killed")
			}, nil
		},
	}

	e := &ClaudeExecutor{
		cmdRunner:     mock,
		IdleTimeout:   100 * time.Millisecond,
		ErrorPatterns: []string{"API Error:"},
	}
	result := e.Run(context.Background(), "test prompt")

	var patternErr *PatternMatchError
	require.ErrorAs(t, result.Error, &patternErr, "should return PatternMatchError")
	assert.Equal(t, "API Error:", patternErr.Pattern)
	assert.False(t, result.IdleTimedOut, "IdleTimedOut should not be set when pattern matched")
}

func TestClaudeExecutor_Run_IdleTimeoutNotFiredResult(t *testing.T) {
	// verify IdleTimedOut is false on normal (non-idle-timeout) completion with idle timeout configured
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"done"}}`),
				func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{cmdRunner: mock, IdleTimeout: 5 * time.Second}
	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error)
	assert.Equal(t, "done", result.Output)
	assert.False(t, result.IdleTimedOut, "IdleTimedOut should be false on normal completion")
}

// printFlag is registered so the test binary accepts --print without erroring.
// ClaudeExecutor.Run() always appends --print to the command args; when the test
// binary is used as the subprocess command, this flag must be registered.
var _ = flag.Bool("print", false, "consumed by subprocess tests")

// TestHelperProcess is not a real test — it is used as a subprocess by TestExecClaudeRunner_StdinSet.
// It reads all of stdin and writes it to stdout, then exits.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	data, _ := io.ReadAll(os.Stdin)
	fmt.Print(string(data))
	os.Exit(0)
}

// TestHelperProcessStreamJSON is not a real test — used as a subprocess by
// TestClaudeExecutor_Run_RealRunner_StdinWired. Reads stdin and emits it as a
// stream-json content_block_delta event so ClaudeExecutor.parseStream can parse it.
func TestHelperProcessStreamJSON(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS_JSON") != "1" {
		return
	}
	data, _ := io.ReadAll(os.Stdin)
	fmt.Printf(`{"type":"content_block_delta","delta":{"type":"text_delta","text":%q}}`, string(data))
	fmt.Println()
	fmt.Println(`{"type":"result","result":""}`)
	os.Exit(0)
}

func TestClaudeExecutor_Run_RealRunner_StdinWired(t *testing.T) {
	// verify the full wiring: ClaudeExecutor.Run() with cmdRunner == nil constructs
	// execClaudeRunner{stdin: stdinReader} and the subprocess receives the prompt via stdin.
	// if the wiring is broken (e.g. execClaudeRunner{} without stdin), the subprocess reads
	// empty stdin and result.Output would be empty.
	t.Setenv("GO_WANT_HELPER_PROCESS_JSON", "1")
	exe, err := os.Executable()
	require.NoError(t, err)

	e := &ClaudeExecutor{
		Command: exe,
		Args:    "-test.run=TestHelperProcessStreamJSON",
		// cmdRunner is nil — exercises the real execClaudeRunner construction path
	}

	result := e.Run(context.Background(), "hello stdin wiring")
	require.NoError(t, result.Error)
	assert.Contains(t, result.Output, "hello stdin wiring")
}

func TestExecClaudeRunner_StdinSet(t *testing.T) {
	// verify that when execClaudeRunner.stdin is set, it is piped to the child process's stdin.
	// uses the test binary re-invocation pattern: the subprocess runs TestHelperProcess which
	// echoes stdin to stdout, letting us confirm the pipe is connected.
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	exe, err := os.Executable()
	require.NoError(t, err)

	input := "hello from stdin"
	r := &execClaudeRunner{stdin: strings.NewReader(input)}

	output, wait, err := r.Run(context.Background(), exe, "-test.run=TestHelperProcess")
	require.NoError(t, err)

	data, err := io.ReadAll(output)
	require.NoError(t, err)
	require.NoError(t, wait())
	assert.Equal(t, input, string(data))
}

func TestClaudeExecutor_Run_NoPromptInArgs(t *testing.T) {
	// verify that args never include -p: prompt is always passed via stdin, not CLI arg.
	// also verify --print is present for non-interactive mode in both default and custom-args paths.
	jsonStream := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`

	tests := []struct {
		name string
		args string
	}{
		{name: "default args", args: ""},
		{name: "custom args", args: "--dangerously-skip-permissions --output-format stream-json"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var capturedArgs []string
			e := &ClaudeExecutor{
				Args: tc.args,
				cmdRunner: &mocks.CommandRunnerMock{
					RunFunc: func(_ context.Context, _ string, args ...string) (io.Reader, func() error, error) {
						capturedArgs = args
						return strings.NewReader(jsonStream), func() error { return nil }, nil
					},
				},
			}

			result := e.Run(context.Background(), "test prompt")

			require.NoError(t, result.Error)
			assert.NotContains(t, capturedArgs, "-p")
			assert.NotContains(t, capturedArgs, "test prompt")
			assert.Contains(t, capturedArgs, "--print", "non-interactive flag must be present")
		})
	}
}

func TestClaudeExecutor_Run_LimitPattern(t *testing.T) {
	tests := []struct {
		name        string
		output      string
		limitPat    []string
		errorPat    []string
		wantLimit   bool
		wantError   bool
		wantPattern string
	}{
		{
			name:      "no limit patterns",
			output:    `{"type":"assistant","error":"rate_limit","is_api_error_message":true,"message":{"content":[{"type":"text","text":"You've hit your limit"}]}}`,
			limitPat:  nil,
			errorPat:  []string{"hit your limit"},
			wantLimit: false, wantError: true, wantPattern: "hit your limit",
		},
		{
			name:      "limit pattern matched",
			output:    `{"type":"assistant","error":"rate_limit","is_api_error_message":true,"message":{"content":[{"type":"text","text":"You've hit your limit"}]}}`,
			limitPat:  []string{"hit your limit"},
			errorPat:  nil,
			wantLimit: true, wantError: false, wantPattern: "hit your limit",
		},
		{
			name:      "limit takes precedence over error when both match",
			output:    `{"type":"assistant","error":"rate_limit","is_api_error_message":true,"message":{"content":[{"type":"text","text":"You've hit your limit"}]}}`,
			limitPat:  []string{"hit your limit"},
			errorPat:  []string{"hit your limit"},
			wantLimit: true, wantError: false, wantPattern: "hit your limit",
		},
		{
			name:      "error pattern when limit does not match",
			output:    `{"type":"assistant","error":"api_error","is_api_error_message":true,"message":{"content":[{"type":"text","text":"API Error: 500 internal"}]}}`,
			limitPat:  []string{"hit your limit"},
			errorPat:  []string{"API Error:"},
			wantLimit: false, wantError: true, wantPattern: "API Error:",
		},
		{
			name:      "no match at all",
			output:    `{"type":"content_block_delta","delta":{"type":"text_delta","text":"Task completed"}}`,
			limitPat:  []string{"hit your limit"},
			errorPat:  []string{"API Error:"},
			wantLimit: false, wantError: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mock := &mocks.CommandRunnerMock{
				RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
					return strings.NewReader(tc.output), func() error { return nil }, nil
				},
			}
			e := &ClaudeExecutor{
				cmdRunner:     mock,
				LimitPatterns: tc.limitPat,
				ErrorPatterns: tc.errorPat,
			}

			result := e.Run(context.Background(), "test prompt")

			switch {
			case tc.wantLimit:
				require.Error(t, result.Error)
				var limitErr *LimitPatternError
				require.ErrorAs(t, result.Error, &limitErr)
				assert.Equal(t, tc.wantPattern, limitErr.Pattern)
				assert.Equal(t, "claude /usage", limitErr.HelpCmd)
			case tc.wantError:
				require.Error(t, result.Error)
				var patternErr *PatternMatchError
				require.ErrorAs(t, result.Error, &patternErr)
				assert.Equal(t, tc.wantPattern, patternErr.Pattern)
			default:
				require.NoError(t, result.Error)
			}
		})
	}
}

func TestClaudeExecutor_Run_LimitPattern_OutOfUsageCredits(t *testing.T) {
	// observed 2026-09-22: a claude account with exhausted usage credits prints this message and
	// exits 1. the default claude_limit_patterns list must name it, otherwise the non-zero exit
	// becomes a hard "claude exited with error" failure instead of a waitable limit, and neither
	// wait_on_limit nor claude-swap account failover gets a chance to run.
	output := "You're out of usage credits. Switch to another model, or manage usage credits at\n" +
		"claude.ai/settings/usage?from=cc_cli_limit_message, to continue.\n"
	exitErr := errors.New("exit status 1")

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(output), func() error { return exitErr }, nil
		},
	}
	e := &ClaudeExecutor{
		cmdRunner: mock,
		LimitPatterns: []string{"You've hit your limit", "You've hit your session limit",
			"Your usage allocation has been disabled by your admin", "You've hit your org's monthly usage limit",
			"You're out of usage credits"},
	}

	result := e.Run(context.Background(), "review the diff")

	var limitErr *LimitPatternError
	require.ErrorAs(t, result.Error, &limitErr, "exhausted usage credits must be a waitable limit, not a hard failure")
	assert.Equal(t, "You're out of usage credits", limitErr.Pattern)
	assert.Equal(t, "claude /usage", limitErr.HelpCmd)
}

func TestClaudeExecutor_Run_PatternFalsePositive_InAnalysisText(t *testing.T) {
	// pattern appears in early output (analysis text) but is followed by many blocks of real work.
	// should NOT trigger pattern match because the pattern falls outside the recent blocks window.
	lines := make([]string, 0, recentBlockCount+2)
	// block 1: analysis text containing the pattern
	lines = append(lines, `{"type":"content_block_delta","delta":{"type":"text_delta","text":"the error message says You've hit your limit when rate limited"}}`)
	// blocks 2-5: normal work output (pushes pattern out of the recentBlockCount window)
	for i := range recentBlockCount + 1 {
		lines = append(lines, fmt.Sprintf(`{"type":"content_block_delta","delta":{"type":"text_delta","text":"normal work output block %d"}}`, i))
	}
	jsonStream := strings.Join(lines, "\n")

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(jsonStream), func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{cmdRunner: mock, LimitPatterns: []string{"You've hit your limit"}, ErrorPatterns: []string{"hit your limit"}}

	result := e.Run(context.Background(), "test prompt")

	require.NoError(t, result.Error, "should not detect pattern in old analysis text")
	assert.Contains(t, result.Output, "You've hit your limit", "full output still has the text")
	assert.NotContains(t, result.RecentText, "You've hit your limit", "recent blocks should not contain old text")
}

func TestClaudeExecutor_Run_PatternInRecentBlock(t *testing.T) {
	// trusted pattern in the last block (real rate limit) should be detected
	jsonStream := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"some work done"}}
{"type":"assistant","error":"rate_limit","is_api_error_message":true,"message":{"content":[{"type":"text","text":"You've hit your limit · resets 5pm"}]}}`

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(jsonStream), func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{cmdRunner: mock, LimitPatterns: []string{"You've hit your limit"}}

	result := e.Run(context.Background(), "test prompt")

	require.Error(t, result.Error)
	var limitErr *LimitPatternError
	require.ErrorAs(t, result.Error, &limitErr)
	assert.Equal(t, "You've hit your limit", limitErr.Pattern)
}

func TestClaudeExecutor_Run_PatternInSecondToLastBlock(t *testing.T) {
	// trusted pattern in second-to-last block, one more short display block after
	// (e.g., reset info), remains in the diagnostic window
	jsonStream := `{"type":"assistant","error":"rate_limit","is_api_error_message":true,"message":{"content":[{"type":"text","text":"You've hit your limit"}]}}
{"type":"content_block_delta","delta":{"type":"text_delta","text":"resets at 5pm (Europe/Vilnius)"}}`

	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, _ ...string) (io.Reader, func() error, error) {
			return strings.NewReader(jsonStream), func() error { return nil }, nil
		},
	}
	e := &ClaudeExecutor{cmdRunner: mock, LimitPatterns: []string{"You've hit your limit"}}

	result := e.Run(context.Background(), "test prompt")

	require.Error(t, result.Error)
	var limitErr *LimitPatternError
	require.ErrorAs(t, result.Error, &limitErr)
	assert.Equal(t, "You've hit your limit", limitErr.Pattern)
}

func TestClaudeExecutor_Run_ModelFlag(t *testing.T) {
	jsonStream := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`

	var capturedArgs []string
	mock := &mocks.CommandRunnerMock{
		RunFunc: func(_ context.Context, _ string, args ...string) (io.Reader, func() error, error) {
			capturedArgs = args
			return strings.NewReader(jsonStream), func() error { return nil }, nil
		},
	}

	t.Run("model set injects --model flag", func(t *testing.T) {
		e := &ClaudeExecutor{Model: "sonnet", cmdRunner: mock}
		result := e.Run(context.Background(), "test")
		require.NoError(t, result.Error)
		assert.Contains(t, capturedArgs, "--model")
		assert.Contains(t, capturedArgs, "sonnet")
	})

	t.Run("model empty does not inject --model flag", func(t *testing.T) {
		e := &ClaudeExecutor{cmdRunner: mock}
		result := e.Run(context.Background(), "test")
		require.NoError(t, result.Error)
		assert.NotContains(t, capturedArgs, "--model")
	})

	t.Run("model overrides existing --model in args", func(t *testing.T) {
		e := &ClaudeExecutor{Args: "--verbose --model opus --output-format json", Model: "sonnet", cmdRunner: mock}
		result := e.Run(context.Background(), "test")
		require.NoError(t, result.Error)
		assert.Contains(t, capturedArgs, "sonnet")
		assert.NotContains(t, capturedArgs, "opus", "old --model value should be stripped")
		// count --model occurrences — should be exactly one
		count := 0
		for _, a := range capturedArgs {
			if a == "--model" {
				count++
			}
		}
		assert.Equal(t, 1, count, "should have exactly one --model flag")
	})
}

func TestClaudeExecutor_Run_EffortFlag(t *testing.T) {
	jsonStream := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}`

	// newMock returns a fresh mock whose RunFunc writes captured args into
	// the provided slot. using a per-subtest slot avoids cross-test leakage.
	newMock := func(slot *[]string) *mocks.CommandRunnerMock {
		return &mocks.CommandRunnerMock{
			RunFunc: func(_ context.Context, _ string, args ...string) (io.Reader, func() error, error) {
				*slot = args
				return strings.NewReader(jsonStream), func() error { return nil }, nil
			},
		}
	}

	countFlag := func(args []string, flag string) int {
		n := 0
		for _, a := range args {
			if a == flag {
				n++
			}
		}
		return n
	}

	t.Run("effort set injects --effort flag", func(t *testing.T) {
		var capturedArgs []string
		e := &ClaudeExecutor{Effort: "high", cmdRunner: newMock(&capturedArgs)}
		result := e.Run(context.Background(), "test")
		require.NoError(t, result.Error)
		assert.Contains(t, capturedArgs, "--effort")
		assert.Contains(t, capturedArgs, "high")
	})

	t.Run("effort empty does not inject --effort flag", func(t *testing.T) {
		var capturedArgs []string
		e := &ClaudeExecutor{cmdRunner: newMock(&capturedArgs)}
		result := e.Run(context.Background(), "test")
		require.NoError(t, result.Error)
		assert.NotContains(t, capturedArgs, "--effort")
	})

	t.Run("model and effort together inject both flags", func(t *testing.T) {
		var capturedArgs []string
		e := &ClaudeExecutor{Model: "opus", Effort: "medium", cmdRunner: newMock(&capturedArgs)}
		result := e.Run(context.Background(), "test")
		require.NoError(t, result.Error)
		assert.Contains(t, capturedArgs, "--model")
		assert.Contains(t, capturedArgs, "opus")
		assert.Contains(t, capturedArgs, "--effort")
		assert.Contains(t, capturedArgs, "medium")
	})

	t.Run("effort overrides existing --effort in args", func(t *testing.T) {
		var capturedArgs []string
		e := &ClaudeExecutor{Args: "--verbose --effort low --output-format json", Effort: "high", cmdRunner: newMock(&capturedArgs)}
		result := e.Run(context.Background(), "test")
		require.NoError(t, result.Error)
		assert.Contains(t, capturedArgs, "high")
		assert.NotContains(t, capturedArgs, "low", "old --effort value should be stripped")
		assert.Equal(t, 1, countFlag(capturedArgs, "--effort"), "should have exactly one --effort flag")
	})

	t.Run("effort overrides equals form in args", func(t *testing.T) {
		var capturedArgs []string
		e := &ClaudeExecutor{Args: "--verbose --effort=low --output-format json", Effort: "high", cmdRunner: newMock(&capturedArgs)}
		result := e.Run(context.Background(), "test")
		require.NoError(t, result.Error)
		assert.Contains(t, capturedArgs, "high")
		assert.NotContains(t, capturedArgs, "--effort=low", "equals form should be stripped")
		assert.Equal(t, 1, countFlag(capturedArgs, "--effort"), "should have exactly one --effort flag")
	})
}

// TestProcessTreeHelper supplies real processes that retain both output pipes.
func TestProcessTreeHelper(t *testing.T) {
	role := os.Getenv("LOOPAI_TREE_ROLE")
	if role == "" {
		return
	}
	if role == "parent" {
		startProcessTreeChild(t)
	}
	time.Sleep(time.Minute)
	os.Exit(0)
}

func startProcessTreeChild(t *testing.T) {
	t.Helper()

	waitForProcessTreeGate(os.Getenv("LOOPAI_TREE_GATE"))
	exe, err := os.Executable()
	require.NoError(t, err)
	child := osexec.Command(exe, "-test.run=^TestProcessTreeHelper$")
	child.Env = append(filterEnv(os.Environ(), "LOOPAI_TREE_ROLE"), "LOOPAI_TREE_ROLE=child")
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	require.NoError(t, child.Start())
	fmt.Printf("CHILD_PID:%d\n", child.Process.Pid)
	if os.Getenv("LOOPAI_TREE_EXIT") == "1" {
		waitForProcessTreeGate(os.Getenv("LOOPAI_TREE_EXIT_GATE"))
		os.Exit(0)
	}
	if ready := os.Getenv("LOOPAI_TREE_READY"); ready != "" {
		require.NoError(t, os.WriteFile(ready, nil, 0o600))
	}
}

func waitForProcessTreeGate(gate string) {
	if gate == "" {
		return
	}
	for {
		if _, err := os.Stat(gate); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestClaudeExecutor_Run_CancelProcessTree(t *testing.T) {
	t.Setenv("LOOPAI_TREE_ROLE", "parent")
	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan struct{}, 1)
	e := &ClaudeExecutor{Command: exe, Args: "-test.run=^TestProcessTreeHelper$", ArgsSet: true,
		OutputHandler: func(text string) {
			if strings.Contains(text, "CHILD_PID:") {
				ready <- struct{}{}
			}
		},
	}
	done := make(chan Result, 1)
	go func() { done <- e.Run(ctx, "") }()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("process tree did not start")
	}
	cancel()
	select {
	case result := <-done:
		require.ErrorIs(t, result.Error, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("Run blocked after process tree cancellation")
	}
}
