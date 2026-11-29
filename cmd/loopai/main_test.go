package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fatih/color"
	flags "github.com/jessevdk/go-flags"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/ralphex/pkg/awake"
	"github.com/umputun/ralphex/pkg/cmux"
	"github.com/umputun/ralphex/pkg/config"
	"github.com/umputun/ralphex/pkg/git"
	gitmocks "github.com/umputun/ralphex/pkg/git/mocks"
	"github.com/umputun/ralphex/pkg/notify"
	"github.com/umputun/ralphex/pkg/orca"
	"github.com/umputun/ralphex/pkg/plan"
	"github.com/umputun/ralphex/pkg/processor"
	"github.com/umputun/ralphex/pkg/progress"
	"github.com/umputun/ralphex/pkg/status"
	"github.com/umputun/ralphex/pkg/t3"
	"github.com/umputun/ralphex/pkg/web"
)

var (
	_ processor.Logger = (*progress.SectionTimer)(nil)
	_ cmux.Logger      = (*progress.SectionTimer)(nil)
)

type failOnWrite struct {
	call   int
	failAt int
}

func (w *failOnWrite) Write(p []byte) (int, error) {
	w.call++
	if w.call == w.failAt {
		return 0, errors.New("injected write failure")
	}
	return len(p), nil
}

type runnerLoggerRecorder struct {
	calls []string
}

func (l *runnerLoggerRecorder) Print(format string, args ...any) {
	l.calls = append(l.calls, fmt.Sprintf("print: "+format, args...))
}
func (l *runnerLoggerRecorder) PrintRaw(format string, args ...any) {
	l.calls = append(l.calls, fmt.Sprintf("raw: "+format, args...))
}
func (l *runnerLoggerRecorder) PrintSection(section status.Section) {
	l.calls = append(l.calls, "section: "+section.Label)
}
func (l *runnerLoggerRecorder) PrintAligned(text string) {
	l.calls = append(l.calls, "aligned: "+text)
}
func (l *runnerLoggerRecorder) LogQuestion(question string, _ []string) {
	l.calls = append(l.calls, "question: "+question)
}
func (l *runnerLoggerRecorder) LogAnswer(answer string) {
	l.calls = append(l.calls, "answer: "+answer)
}
func (l *runnerLoggerRecorder) LogDraftReview(action, _ string) {
	l.calls = append(l.calls, "draft review: "+action)
}
func (l *runnerLoggerRecorder) Path() string { return "progress.log" }

// TestMain isolates the suite from a live cmux terminal. cmux.New reads CMUX_WORKSPACE_ID from the
// ambient environment, so running these tests inside cmux would drive the developer's real sidebar
// and fire real notification banners — the same class of leak as touching the user's config dir.
// tests that need a reporter set the variable themselves via t.Setenv, which restores this unset
// state afterwards, so the deliberate cases keep working. The same goes for the sandbox signals of
// an agent shell running the suite and for a T3 provider's MCP credentials: detached runs refuse to
// start inside a sandbox and must never pass those credentials on.
func TestMain(m *testing.M) {
	if err := unsetAmbientTestEnv(os.Environ()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	// t.TempDir lives under TMPDIR, which macOS places behind the /var -> /private/var symlink
	// while Git reports symlink-resolved roots; resolving it once makes fixture paths match the
	// paths Git returns, as they already do on Linux CI.
	if dir, err := filepath.EvalSymlinks(os.TempDir()); err == nil {
		if err := os.Setenv("TMPDIR", dir); err != nil {
			fmt.Fprintf(os.Stderr, "set TMPDIR: %v\n", err)
			os.Exit(1)
		}
	}
	// keep_awake defaults to on, and awake.New would otherwise start a real sleep inhibitor
	// for every run() under test. wiring tests inject their own holder or override this.
	newAwakeHolder = func(bool) *awake.Holder { return nil }
	// a Linux machine with a systemd user manager would otherwise start every detached child the
	// suite launches in a transient scope of the real user manager
	detachScopePrefix = func() []string { return nil }
	// the hop is the test binary like the child, so it needs its helper selector; without it the
	// re-executed binary would run the whole suite
	detachHopArgs = []string{"-test.run=^TestDetachHopHelper$", "--"}
	// a detached child started with a T3 token would otherwise bridge its run to whatever T3 server
	// its environment finds; the bridge tests start it themselves against the fake server
	newT3Bridge = func(t3BridgeConfig) func() { return func() {} }
	// an --acp session carrying T3 credentials would otherwise ask the real T3 MCP endpoint for its
	// thread; the provider tests choose the answer through acpLookupEnv instead
	lookupACPThreadID = stubACPThreadLookup
	// a Stop's guard would otherwise read the thread from the real T3 MCP endpoint; acpInterruptEnv
	// chooses its answer instead
	acpThreadInterrupted = stubACPThreadInterrupted
	// a loopai thread's plan message would otherwise start the test binary itself as the launcher,
	// which without a test selector runs the whole suite again; the routing tests stub the launch
	acpLaunchDetached = refuseACPLaunch
	// a developer shell may export a T3 Code token or server URL; no test may reach a real T3
	// server, so neither leaks into the suite. tests that need them set them through t.Setenv.
	for _, key := range []string{"LOOPAI_T3_TOKEN", "LOOPAI_T3_URL"} {
		if err := os.Unsetenv(key); err != nil {
			fmt.Fprintf(os.Stderr, "unset %s: %v\n", key, err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

const (
	// acpLookupEnv chooses what stubACPThreadLookup answers, in this process and in helper processes.
	acpLookupEnv = "LOOPAI_TEST_ACP_LOOKUP"
	// acpStrayLine is what the "stray=" lookup prints to stdout from inside a handler.
	acpStrayLine = "stray stdout line from a handler"
	// acpLookupStarted is what the "block" lookup prints to stderr once it waits.
	acpLookupStarted = "acp test: lookup started"
	// acpInterruptEnv chooses what stubACPThreadInterrupted answers.
	acpInterruptEnv = "LOOPAI_TEST_ACP_INTERRUPT"
)

// stubACPThreadLookup replaces lookupACPThreadID for the whole suite and its helper processes, so no
// test reaches a T3 server. acpLookupEnv chooses the answer: "thread=<id>" answers id, "stray=<id>"
// first prints acpStrayLine to stdout, "block" prints acpLookupStarted to stderr and waits until the
// lookup is canceled, and anything else, unset included, fails as an unreachable endpoint would.
func stubACPThreadLookup(ctx context.Context, _ t3.MCPCredential) (string, error) {
	mode := os.Getenv(acpLookupEnv)
	if id, ok := strings.CutPrefix(mode, "thread="); ok {
		return id, nil
	}
	if id, ok := strings.CutPrefix(mode, "stray="); ok {
		fmt.Println(acpStrayLine)
		return id, nil
	}
	if mode == "block" {
		fmt.Fprintln(os.Stderr, acpLookupStarted)
		<-ctx.Done()
		return "", fmt.Errorf("t3 mcp initialize: %w", ctx.Err())
	}
	return "", errors.New("t3 mcp initialize: HTTP 401")
}

// stubACPThreadInterrupted replaces acpThreadInterrupted for the whole suite, so no Stop guard reaches a
// T3 server. acpInterruptEnv chooses the answer: "stop" reports a user interrupt request, "steer"
// reports none, and anything else, unset included, fails as an unreachable endpoint would.
func stubACPThreadInterrupted(context.Context, t3.MCPCredential, string) (bool, error) {
	switch os.Getenv(acpInterruptEnv) {
	case "stop":
		return true, nil
	case "steer":
		return false, nil
	default:
		return false, errors.New("t3 mcp initialize: HTTP 401")
	}
}

// refuseACPLaunch replaces acpLaunchDetached for the whole suite and its helper processes, so a test
// starts a launcher only by replacing it.
func refuseACPLaunch(context.Context, acpLaunch) (string, error) {
	return "", errors.New("the test suite starts no detached run launcher")
}

var (
	// ambientTestEnvNames are the variables TestMain unsets by exact name: the sandbox signals of
	// Codex and Claude Code agent shells.
	ambientTestEnvNames = []string{"CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED", "SANDBOX_RUNTIME"}
	// ambientTestEnvPrefixes are the prefixes of the variables TestMain unsets: cmux's and a T3
	// provider's MCP endpoint and credential.
	ambientTestEnvPrefixes = []string{"CMUX_", "T3_ACP_MCP_"}
)

// unsetAmbientTestEnv unsets every variable of environ named in ambientTestEnvNames or starting with
// one of ambientTestEnvPrefixes.
func unsetAmbientTestEnv(environ []string) error {
	for _, kv := range environ {
		key, _, _ := strings.Cut(kv, "=")
		prefixed := slices.ContainsFunc(ambientTestEnvPrefixes, func(prefix string) bool {
			return strings.HasPrefix(key, prefix)
		})
		if !prefixed && !slices.Contains(ambientTestEnvNames, key) {
			continue
		}
		if err := os.Unsetenv(key); err != nil {
			return fmt.Errorf("unset %s: %w", key, err)
		}
	}
	return nil
}

func TestUnsetAmbientTestEnv(t *testing.T) {
	for _, key := range []string{
		"CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED", "SANDBOX_RUNTIME",
		"CMUX_WORKSPACE_ID", "CMUX_SOCKET_PATH", "T3_ACP_MCP_ENDPOINT", "T3_ACP_MCP_AUTHORIZATION",
	} {
		t.Setenv(key, "1")
	}
	t.Setenv("LOOPAI_TEST_KEEP", "1")
	t.Setenv("CODEX_SANDBOXED_LOOKALIKE", "1")

	require.NoError(t, unsetAmbientTestEnv(os.Environ()))

	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		assert.False(t, slices.Contains(ambientTestEnvNames, key), "%s is unset", key)
		for _, prefix := range ambientTestEnvPrefixes {
			assert.False(t, strings.HasPrefix(key, prefix), "%s is unset", key)
		}
	}
	assert.Equal(t, "1", os.Getenv("LOOPAI_TEST_KEEP"), "unrelated variables stay")
	assert.Equal(t, "1", os.Getenv("CODEX_SANDBOXED_LOOKALIKE"), "names match exactly, not by prefix")
}

func TestReportRunError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantCode int
		wantOut  string
	}{
		{name: "plain error exits 1", err: errors.New("boom"), wantCode: 1, wantOut: "error: boom\n"},
		{name: "carried code with an error", err: &exitCodeError{code: 2, err: errors.New("stopped")},
			wantCode: 2, wantOut: "error: stopped\n"},
		{name: "carried zero without an error is silent", err: &exitCodeError{code: 0}, wantCode: 0},
		{name: "carried one without an error is silent", err: &exitCodeError{code: 1}, wantCode: 1},
		{name: "wrapped carried code keeps the context", err: fmt.Errorf("run: %w", &exitCodeError{code: 2, err: errors.New("x")}),
			wantCode: 2, wantOut: "error: run: x\n"},
		{name: "wrapped carried code without an error is silent", err: fmt.Errorf("run: %w", &exitCodeError{code: 3}),
			wantCode: 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			assert.Equal(t, tc.wantCode, reportRunError(tc.err, &stderr))
			assert.Equal(t, tc.wantOut, stderr.String())
		})
	}
}

func TestExitCodeError(t *testing.T) {
	assert.Equal(t, "exit status 2", (&exitCodeError{code: 2}).Error())
	err := &exitCodeError{code: 1, err: fmt.Errorf("run: %w", context.Canceled)}
	assert.Equal(t, "run: context canceled", err.Error())
	require.ErrorIs(t, err, context.Canceled, "the wrapped error stays reachable")
	assert.NoError(t, (&exitCodeError{code: 0}).Unwrap())
}

// prepareWorktreeRun is a test helper for cases that inspect a prepared worktree without
// exercising run-lock ownership. Production callers use prepareWorktreeRunContext and retain the
// returned lock until execution and cleanup finish.
func prepareWorktreeRun(o opts, req executePlanRequest, branch string) (worktreeRun, error) {
	wt, err := prepareWorktreeRunContext(context.Background(), o, req, branch)
	if err != nil {
		return worktreeRun{}, err
	}
	wt.releaseRunLock()
	wt.releaseRunLock = nil
	req.WtCleanup.set(nil)
	return wt, nil
}

func TestBuildRunnerLoggerRecordsSectionsInOrder(t *testing.T) {
	inner := &runnerLoggerRecorder{}
	out, timer := buildRunnerLogger(nil, nil, nil, inner, nil)

	out.PrintSection(status.NewTaskIterationSection(1))
	out.PrintSection(status.NewInternalReviewSection(1, ""))
	timer.FinishRun()

	require.Len(t, inner.calls, 5)
	assert.Equal(t, "section: task iteration 1", inner.calls[0])
	assert.Regexp(t, `^print: task iteration 1 took .+$`, inner.calls[1])
	assert.Equal(t, "section: review 1", inner.calls[2])
	assert.Regexp(t, `^print: review 1 took .+$`, inner.calls[3])
	assert.Regexp(t, `^print: phase durations: tasks .+ \(1\), internal review .+ \(1\)$`, inner.calls[4])
}

func TestBuildRunnerLoggerKeepsCmuxOutermost(t *testing.T) {
	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "cmux"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	rep := cmux.New("plan.md", cmux.Models{})
	require.NotNil(t, rep)

	out, _ := buildRunnerLogger(rep, nil, nil, &runnerLoggerRecorder{}, nil)
	_, ok := out.(interface {
		LogLimitWait(pattern, tool, waitLabel string)
	})
	assert.True(t, ok)
}

func TestBuildRunnerLoggerWithoutReporterReturnsTimer(t *testing.T) {
	out, timer := buildRunnerLogger(nil, nil, nil, &runnerLoggerRecorder{}, nil)

	assert.Same(t, timer, out)
}

func TestOrcaReporter(t *testing.T) {
	original := newOrcaReporter
	t.Cleanup(func() { newOrcaReporter = original })

	type call struct {
		enabled  bool
		planFile string
		executor string
	}
	var calls []call
	newOrcaReporter = func(enabled bool, planFile, executor string) *orca.Reporter {
		calls = append(calls, call{enabled: enabled, planFile: planFile, executor: executor})
		return &orca.Reporter{}
	}

	assert.Nil(t, orcaReporter(&config.Config{}, "disabled.md"))
	assert.Empty(t, calls, "disabled reporting must not consult terminal state")

	claude := orcaReporter(&config.Config{Orca: true}, "claude.md")
	require.NotNil(t, claude)
	codex := orcaReporter(&config.Config{Orca: true, TaskProvider: config.ExecutorCodex, ReviewProvider: config.ExecutorCodex}, "codex.md")
	require.NotNil(t, codex)

	assert.Equal(t, []call{
		{enabled: true, planFile: "claude.md", executor: "claude"},
		{enabled: true, planFile: "codex.md", executor: "codex"},
	}, calls)
}

func TestInitialOrcaPhase(t *testing.T) {
	tests := []struct {
		mode processor.Mode
		want status.Phase
	}{
		{mode: processor.ModeFull, want: status.PhaseTask},
		{mode: processor.ModeTasksOnly, want: status.PhaseTask},
		{mode: processor.ModeReview, want: status.PhaseReview},
		{mode: processor.ModeCodexOnly, want: status.PhaseExternalReview},
		{mode: processor.ModePlan, want: status.PhasePlan},
		{mode: processor.ModeGenAgents},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.want, initialOrcaPhase(tt.mode), "mode %s", tt.mode)
	}
}

func TestStartOrcaReporterPublishesWorkingTitle(t *testing.T) {
	original := newOrcaReporter
	t.Cleanup(func() { newOrcaReporter = original })
	var out bytes.Buffer
	newOrcaReporter = func(enabled bool, planFile, executor string) *orca.Reporter {
		return orca.NewWithOutput(enabled, planFile, executor, &out, func() bool { return true })
	}

	titles := startOrcaReporter(&config.Config{Orca: true}, "plan.md", status.PhaseReview)
	require.NotNil(t, titles)
	assert.Equal(t, "\x1b]0;◐ loopai · review · claude\a", out.String())
}

func TestStartOrcaReporterNamesEachPhaseProvider(t *testing.T) {
	original := newOrcaReporter
	t.Cleanup(func() { newOrcaReporter = original })
	var out bytes.Buffer
	newOrcaReporter = func(enabled bool, planFile, executor string) *orca.Reporter {
		return orca.NewWithOutput(enabled, planFile, executor, &out, func() bool { return true })
	}
	cfg := &config.Config{Orca: true, PlanProvider: config.ExecutorClaude, TaskProvider: config.ExecutorCodex,
		ReviewProvider: config.ExecutorClaude}

	for _, tc := range []struct {
		phase status.Phase
		want  string
	}{
		{phase: status.PhaseTask, want: "\x1b]0;◐ loopai · task · codex\a"},
		{phase: status.PhaseReview, want: "\x1b]0;◐ loopai · review · claude\a"},
		{phase: status.PhasePlan, want: "\x1b]0;◐ loopai · plan · claude\a"},
	} {
		out.Reset()
		require.NotNil(t, startOrcaReporter(cfg, "plan.md", tc.phase))
		assert.Equal(t, tc.want, out.String(), "phase %s", tc.phase)
	}
}

func TestRunPlanChain(t *testing.T) { //nolint:gocyclo // table-style integration subtests intentionally share setup helpers
	t.Run("runs_in_order_stacks_branches_and_commits_source_once", func(t *testing.T) {
		dir := setupTestRepo(t)
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		plans := []string{
			filepath.Join(dir, "docs", "plans", "one.md"),
			filepath.Join(dir, "docs", "plans", "two.md"),
			filepath.Join(dir, "docs", "plans", "three.md"),
		}
		o := opts{PlanFile: plans[0], PlanFiles: plans, Commit: true}
		req := executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), OrcaStop: &cleanupHolder{},
		}

		var order, startRefs []string
		var commits []bool
		var successors, notLast []bool
		var out bytes.Buffer
		execute := func(_ context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
			order = append(order, gotOpts.PlanFile)
			startRefs = append(startRefs, gotReq.WorktreeStartRef)
			commits = append(commits, gotOpts.Commit)
			successors = append(successors, gotReq.ChainSuccessor)
			notLast = append(notLast, gotReq.ChainNotLast)
			require.NotNil(t, gotReq.Outcome)
			gotReq.Outcome.succeeded = true
			return nil
		}

		err = runPlanChain(t.Context(), o, req, nil, nil, &out, execute)
		require.NoError(t, err)
		head := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		assert.Equal(t, plans, order)
		assert.Equal(t, []bool{true, false, false}, commits)
		assert.Equal(t, []bool{false, true, true}, successors)
		assert.Equal(t, []bool{true, true, false}, notLast, "only the last chain member runs finalize")
		assert.Equal(t, []string{
			"",
			head,
			head,
		}, startRefs)
		assert.Contains(t, out.String(), "plan 1/3: "+plans[0])
		assert.Contains(t, out.String(), "plan 2/3: "+plans[1])
		assert.Contains(t, out.String(), "plan 3/3: "+plans[2])
		assert.Contains(t, out.String(), "plan chain complete: 3/3 plans succeeded")
	})

	t.Run("successful_chain_removes_checkpoint_and_same_paths_run_again", func(t *testing.T) {
		dir := setupTestRepo(t)
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		plans := []string{filepath.Join(dir, "one.md"), filepath.Join(dir, "two.md")}
		o := opts{PlanFile: plans[0], PlanFiles: plans}
		req := executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{}, OrcaStop: &cleanupHolder{},
		}
		calls := 0
		execute := func(_ context.Context, _ opts, gotReq executePlanRequest, _ *plan.Selector) error {
			calls++
			gotReq.Outcome.succeeded = true
			return nil
		}

		require.NoError(t, runPlanChain(t.Context(), o, req, nil, nil, io.Discard, execute))
		checkpointPath, _, err := planChainCheckpointPath(dir, plans, string(processor.ModeFull))
		require.NoError(t, err)
		assert.NoFileExists(t, checkpointPath)
		require.NoError(t, runPlanChain(t.Context(), o, req, nil, nil, io.Discard, execute))
		assert.Equal(t, 4, calls)
	})

	t.Run("non_worktree_successor_branches_from_previous_plan_tip", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{
			filepath.Join(plansDir, "one.md"),
			filepath.Join(plansDir, "two.md"),
		}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
		runGit(t, dir, "commit", "-m", "add chain plans")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		req := executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{WorktreeEnabled: false},
			Colors: testColors(), DefaultBranch: "master", OrcaStop: &cleanupHolder{},
		}
		calls := 0
		err = runPlanChain(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, req,
			nil, nil, io.Discard, func(ctx context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
				calls++
				if branchErr := prepareSelectedPlanBranch(ctx, gotReq, gotOpts.PlanFile); branchErr != nil {
					return branchErr
				}
				if calls == 1 {
					assert.False(t, gotReq.ChainSuccessor)
					require.NoError(t, os.WriteFile(filepath.Join(dir, "one-result.txt"), []byte("one\n"), 0o600))
					runGit(t, dir, "add", "one-result.txt")
					runGit(t, dir, "commit", "-m", "complete plan one")
				} else {
					assert.True(t, gotReq.ChainSuccessor)
					assert.Equal(t, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "one")),
						strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
				}
				gotReq.Outcome.succeeded = true
				return nil
			})
		require.NoError(t, err)
		assert.Equal(t, 2, calls)
		assert.Equal(t, "two", strings.TrimSpace(gitOutput(t, dir, "branch", "--show-current")))
		runGit(t, dir, "merge-base", "--is-ancestor", "one", "two")
	})

	t.Run("non_worktree_successor_rejects_dirty_tree_between_plans", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{
			filepath.Join(plansDir, "one.md"),
			filepath.Join(plansDir, "two.md"),
		}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
		runGit(t, dir, "commit", "-m", "add chain plans")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		req := executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{WorktreeEnabled: false},
			Colors: testColors(), DefaultBranch: "master", OrcaStop: &cleanupHolder{},
		}
		calls := 0
		err = runPlanChain(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, req,
			nil, nil, io.Discard, func(ctx context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
				calls++
				if branchErr := prepareSelectedPlanBranch(ctx, gotReq, gotOpts.PlanFile); branchErr != nil {
					return branchErr
				}
				if calls == 1 {
					require.NoError(t, os.WriteFile(filepath.Join(dir, "unfinished.txt"), []byte("dirty\n"), 0o600))
				}
				gotReq.Outcome.succeeded = true
				return nil
			})
		require.ErrorContains(t, err, "working tree has uncommitted changes")
		require.ErrorContains(t, err, "each plan must leave a clean tree")
		assert.Equal(t, 2, calls)
		assert.Equal(t, "one", strings.TrimSpace(gitOutput(t, dir, "branch", "--show-current")))
		assert.Empty(t, strings.TrimSpace(gitOutput(t, dir, "branch", "--list", "two")))
	})

	t.Run("stops_on_failure", func(t *testing.T) {
		dir := setupTestRepo(t)
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		plans := []string{"one.md", "two.md", "three.md"}
		wantErr := errors.New("plan two failed")
		var calls []string
		var out bytes.Buffer
		err = runPlanChain(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), OrcaStop: &cleanupHolder{},
		}, nil, nil, &out, func(_ context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
			calls = append(calls, gotOpts.PlanFile)
			if gotOpts.PlanFile == plans[1] {
				return wantErr
			}
			gotReq.Outcome.succeeded = true
			return nil
		})
		require.ErrorIs(t, err, wantErr)
		assert.Equal(t, plans[:2], calls)
		assert.Contains(t, out.String(), "plan chain stopped: 1/3 plans succeeded")
		assert.NotContains(t, out.String(), "plan 3/3")
	})

	t.Run("rerun_skips_completed_prefix_and_uses_saved_tip", func(t *testing.T) {
		dir := setupTestRepo(t)
		originalDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { require.NoError(t, os.Chdir(originalDir)) })
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
		runGit(t, dir, "commit", "-m", "add resumable chain")
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		req := executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{MovePlanOnCompletion: true},
			Colors: testColors(), DefaultBranch: "master", OrcaStop: &cleanupHolder{},
		}
		stopErr := errors.New("plan two setup failed")
		err = runPlanChain(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, req,
			nil, nil, io.Discard, func(ctx context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
				if gotOpts.PlanFile == plans[1] {
					return stopErr
				}
				require.NoError(t, prepareSelectedPlanBranch(ctx, gotReq, gotOpts.PlanFile))
				require.NoError(t, gotReq.GitSvc.MovePlanToCompleted(gotOpts.PlanFile))
				gotReq.Outcome.succeeded = true
				gotReq.Outcome.branchTip, err = gotReq.GitSvc.HeadHash()
				require.NoError(t, err)
				return nil
			})
		require.ErrorIs(t, err, stopErr)
		assert.NoFileExists(t, plans[0])

		calls := 0
		err = runPlanChain(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, req,
			nil, nil, io.Discard, func(ctx context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
				calls++
				assert.Equal(t, plans[1], gotOpts.PlanFile)
				assert.True(t, gotReq.ChainResume)
				require.NoError(t, prepareSelectedPlanBranch(ctx, gotReq, gotOpts.PlanFile))
				contains, containsErr := gotReq.GitSvc.ContainsRevisionContext(ctx, gotReq.WorktreeStartRef)
				require.NoError(t, containsErr)
				assert.True(t, contains)
				gotReq.Outcome.succeeded = true
				return nil
			})
		require.NoError(t, err)
		assert.Equal(t, 1, calls)
	})

	t.Run("rerun_resumes_interrupted_first_non_worktree_member", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
		runGit(t, dir, "commit", "-m", "add first-member resume plans")
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		req := executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", OrcaStop: &cleanupHolder{},
		}
		stopErr := errors.New("first member interrupted")
		err = runPlanChain(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, req,
			nil, nil, io.Discard, func(ctx context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
				require.NoError(t, prepareSelectedPlanBranch(ctx, gotReq, gotOpts.PlanFile))
				return stopErr
			})
		require.ErrorIs(t, err, stopErr)
		assert.Equal(t, "one", strings.TrimSpace(gitOutput(t, dir, "branch", "--show-current")))
		preparedTip, err := gitSvc.BranchHash("one")
		require.NoError(t, err)

		calls := 0
		err = runPlanChain(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, req,
			nil, nil, io.Discard, func(ctx context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
				calls++
				if calls == 1 {
					assert.Equal(t, plans[0], gotOpts.PlanFile)
					assert.True(t, gotReq.ChainResume)
					assert.True(t, gotReq.ChainResumePrepared)
					assert.Equal(t, preparedTip, gotReq.ChainResumePreparedTip)
				}
				require.NoError(t, prepareSelectedPlanBranch(ctx, gotReq, gotOpts.PlanFile))
				gotReq.Outcome.succeeded = true
				gotReq.Outcome.branchTip, err = gotReq.GitSvc.HeadHash()
				require.NoError(t, err)
				return nil
			})
		require.NoError(t, err)
		assert.Equal(t, 2, calls)
		assert.Equal(t, "two", strings.TrimSpace(gitOutput(t, dir, "branch", "--show-current")))
	})

	t.Run("rejects_checkpoint_from_different_worktree_topology", func(t *testing.T) {
		dir := setupTestRepo(t)
		plans := []string{"one.md", "two.md"}
		require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
			Mode: string(processor.ModeFull), Worktree: true,
		}))
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		calls := 0
		err = runPlanChain(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{}, OrcaStop: &cleanupHolder{},
		}, nil, nil, io.Discard, func(context.Context, opts, executePlanRequest, *plan.Selector) error {
			calls++
			return nil
		})
		require.ErrorContains(t, err, "different worktree setting")
		assert.Zero(t, calls)
	})

	t.Run("rejects checkpoint from different commit setting", func(t *testing.T) {
		dir := setupTestRepo(t)
		plans := []string{"one.md", "two.md"}
		require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
			Mode: string(processor.ModeFull), Worktree: true, Commit: true,
		}))
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		calls := 0
		err = runPlanChain(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc,
			Config: &config.Config{WorktreeEnabled: true}, OrcaStop: &cleanupHolder{},
		}, nil, nil, io.Discard, func(context.Context, opts, executePlanRequest, *plan.Selector) error {
			calls++
			return nil
		})
		require.ErrorContains(t, err, "different commit setting")
		assert.Zero(t, calls)
	})

	t.Run("rejects checkpoint from different archival setting", func(t *testing.T) {
		dir := setupTestRepo(t)
		plans := []string{"one.md", "two.md"}
		require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
			Mode: string(processor.ModeFull), MovePlanOnCompletion: true,
		}))
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		calls := 0
		err = runPlanChain(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{}, OrcaStop: &cleanupHolder{},
		}, nil, nil, io.Discard, func(context.Context, opts, executePlanRequest, *plan.Selector) error {
			calls++
			return nil
		})
		require.ErrorContains(t, err, "different move-plan-on-completion setting")
		assert.Zero(t, calls)
	})

	t.Run("rejects unprepared worktree checkpoint after source HEAD advances", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
		runGit(t, dir, "commit", "-m", "add unprepared checkpoint plans")
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		initialTip, err := gitSvc.HeadHash()
		require.NoError(t, err)
		initialPlans, err := gitSvc.CapturePlanChainSourceState(plans)
		require.NoError(t, err)
		require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
			Mode: string(processor.ModeFull), Worktree: true, InitialTip: initialTip,
			InitialPlanStates: initialPlans,
		}))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "advance.txt"), []byte("advance\n"), 0o600))
		runGit(t, dir, "add", "advance.txt")
		runGit(t, dir, "commit", "-m", "advance source after checkpoint")

		_, _, err = verifiedPlanChainCheckpoint(
			t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, gitSvc, true, false,
		)
		require.ErrorContains(t, err, "source HEAD changed from saved initial tip")
		require.ErrorContains(t, err, "remove the chain checkpoint")
	})

	t.Run("rejects unprepared worktree checkpoint after plan input changes", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
		runGit(t, dir, "commit", "-m", "add plan-input checkpoint plans")
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		initialTip, err := gitSvc.HeadHash()
		require.NoError(t, err)
		initialPlans, err := gitSvc.CapturePlanChainSourceState(plans)
		require.NoError(t, err)
		require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
			Mode: string(processor.ModeFull), Worktree: true, InitialTip: initialTip,
			InitialPlanStates: initialPlans,
		}))
		require.NoError(t, os.WriteFile(plans[1], []byte("# Changed Plan\n"), 0o600))

		_, _, err = verifiedPlanChainCheckpoint(
			t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, gitSvc, true, false,
		)
		require.ErrorContains(t, err, "source plan inputs changed since the checkpoint was created")
		require.ErrorContains(t, err, "remove the chain checkpoint")
	})

	t.Run("recovers_archive_committed_before_checkpoint_advance", func(t *testing.T) {
		dir := setupTestRepo(t)
		originalDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { require.NoError(t, os.Chdir(originalDir)) })
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
		runGit(t, dir, "commit", "-m", "add crash recovery plans")
		runGit(t, dir, "checkout", "-b", "one")
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		activeStartTip, err := gitSvc.HeadHash()
		require.NoError(t, err)
		require.NoError(t, gitSvc.MovePlanToCompleted(plans[0]))
		archivedTip, err := gitSvc.HeadHash()
		require.NoError(t, err)
		o := opts{PlanFile: plans[0], PlanFiles: plans}
		require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
			Mode: string(processor.ModeFull), Active: 1, ActiveStartTip: activeStartTip,
			ActivePrepared: true, ActiveFinalizing: true,
		}))
		assert.Equal(t, 1, checkpointCompletedPrefix(dir, o), "startup validation must defer the active member to Git recovery")

		calls := 0
		err = runPlanChain(t.Context(), o, executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{}, OrcaStop: &cleanupHolder{},
		}, nil, nil, io.Discard, func(_ context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
			calls++
			assert.Equal(t, plans[1], gotOpts.PlanFile)
			assert.Equal(t, archivedTip, gotReq.WorktreeStartRef)
			gotReq.Outcome.succeeded = true
			gotReq.Outcome.branchTip = archivedTip
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 1, calls)
	})

	t.Run("recovery removes finalized worktree after archive commit", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
		runGit(t, dir, "commit", "-m", "add finalized worktree plans")
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		initialTip, err := gitSvc.HeadHash()
		require.NoError(t, err)
		worktreePath, _, err := gitSvc.CreateWorktreeForPlanChainContext(
			t.Context(), plans[0], "", "", plans,
		)
		require.NoError(t, err)
		worktreeSvc, err := gitSvc.OpenWorktree(worktreePath)
		require.NoError(t, err)
		preparedTip, err := gitSvc.BranchHash("one")
		require.NoError(t, err)
		require.NoError(t, worktreeSvc.MovePlanToCompleted(filepath.Join(worktreePath, "docs", "plans", "one.md")))
		archivedTip, err := gitSvc.BranchHash("one")
		require.NoError(t, err)
		o := opts{PlanFile: plans[0], PlanFiles: plans}
		require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
			Mode: string(processor.ModeFull), Worktree: true, MovePlanOnCompletion: true,
			InitialTip: initialTip, Active: 1, ActiveStartTip: preparedTip,
			ActivePrepared: true, ActiveFinalizing: true,
		}))

		state, found, err := verifiedPlanChainCheckpoint(t.Context(), o, gitSvc, true, true)
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, 1, state.Completed)
		assert.Equal(t, archivedTip, state.PreviousTip)
		assert.NoDirExists(t, worktreePath)
		worktrees, listErr := gitSvc.Worktrees()
		require.NoError(t, listErr)
		for _, worktree := range worktrees {
			assert.NotEqual(t, "one", worktree.Branch)
		}
	})

	t.Run("recovery recreates finalized worktree after interrupted archive move", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
		runGit(t, dir, "commit", "-m", "add interrupted archive plans")
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		initialTip, err := gitSvc.HeadHash()
		require.NoError(t, err)
		worktreePath, _, err := gitSvc.CreateWorktreeForPlanChainContext(
			t.Context(), plans[0], "", "", plans,
		)
		require.NoError(t, err)
		preparedTip, err := gitSvc.BranchHash("one")
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Join(worktreePath, "docs", "plans", "completed"), 0o750))
		runGit(t, worktreePath, "mv", "docs/plans/one.md", "docs/plans/completed/one.md")
		o := opts{PlanFile: plans[0], PlanFiles: plans}
		require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
			Mode: string(processor.ModeFull), Worktree: true, MovePlanOnCompletion: true,
			InitialTip: initialTip, Active: 1, ActiveStartTip: preparedTip,
			ActivePrepared: true, ActiveFinalizing: true,
		}))

		state, found, err := verifiedPlanChainCheckpoint(t.Context(), o, gitSvc, true, true)
		require.NoError(t, err)
		assert.True(t, found)
		assert.Zero(t, state.Completed)
		assert.Equal(t, preparedTip, state.ResumePreparedTip)
		assert.NoDirExists(t, worktreePath)

		recreated, _, err := gitSvc.CreateWorktreeForResumedPlanChainContext(
			t.Context(), plans[0], "", "", preparedTip, plans,
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, gitSvc.RemoveWorktree(recreated)) })
		assert.FileExists(t, filepath.Join(recreated, "docs", "plans", "one.md"))
	})

	t.Run("rejects_advanced_completed_branch_before_resuming_successor", testPlanChainRejectsAdvancedCompletedBranch)
	t.Run("rejects_rewritten_active_branch_during_finalization_recovery", testPlanChainRejectsRewrittenActiveBranch)

	t.Run("recovers_finalized_member_when_archival_is_disabled", testPlanChainRecoveryWithoutArchival)
	t.Run("clears_prepared_resume_tip_after_branch_deletion", testPlanChainClearsDeletedPreparedBranch)
	t.Run("clears_prepared_resume_tip_after_revision_pruned", testPlanChainClearsMissingPreparedRevision)
	t.Run("rejects_rewound_prepared_resume_branch", testPlanChainRejectsRewoundPreparedBranch)

	t.Run("does_not_recover_unchanged_preexisting_archive_branch", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
		runGit(t, dir, "commit", "-m", "add reused branch plans")
		runGit(t, dir, "checkout", "-b", "one")
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		require.NoError(t, gitSvc.MovePlanToCompleted(plans[0]))
		oldArchiveTip, err := gitSvc.HeadHash()
		require.NoError(t, err)
		runGit(t, dir, "checkout", "master")
		o := opts{PlanFile: plans[0], PlanFiles: plans}
		require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
			Mode: string(processor.ModeFull), Active: 1, ActiveStartTip: oldArchiveTip,
		}))

		calls := 0
		err = runPlanChain(t.Context(), o, executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{}, OrcaStop: &cleanupHolder{},
		}, nil, nil, io.Discard, func(_ context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
			calls++
			assert.Equal(t, plans[calls-1], gotOpts.PlanFile)
			gotReq.Outcome.succeeded = true
			gotReq.Outcome.branchTip = oldArchiveTip
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 2, calls)
	})

	t.Run("does_not_recover_failed_member_from_stale_archive", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
		runGit(t, dir, "commit", "-m", "add stale archive plans")
		runGit(t, dir, "checkout", "-b", "one")
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		require.NoError(t, gitSvc.MovePlanToCompleted(plans[0]))
		require.NoError(t, os.WriteFile(plans[0], []byte("# Rerun plan\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/one.md")
		runGit(t, dir, "commit", "-m", "prepare rerun with stale archive")
		preparedTip, err := gitSvc.HeadHash()
		require.NoError(t, err)
		require.NoError(t, os.Remove(plans[0]))
		runGit(t, dir, "add", "docs/plans/one.md")
		runGit(t, dir, "commit", "-m", "failed task removed active plan")
		o := opts{PlanFile: plans[0], PlanFiles: plans}
		require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
			Mode: string(processor.ModeFull), Active: 1, ActiveStartTip: preparedTip,
			ActivePrepared: true,
		}))

		stopErr := errors.New("stop after observing recovered member")
		calls := 0
		err = runPlanChain(t.Context(), o, executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{}, OrcaStop: &cleanupHolder{},
		}, nil, nil, io.Discard, func(_ context.Context, gotOpts opts, _ executePlanRequest, _ *plan.Selector) error {
			calls++
			assert.Equal(t, plans[0], gotOpts.PlanFile)
			return stopErr
		})
		require.ErrorIs(t, err, stopErr)
		assert.Equal(t, 1, calls)
	})

	t.Run("chain_archive_failure_is_fatal", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "one.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(plansDir, "completed"), []byte("not a directory\n"), 0o600))
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		finalizing := false

		moved, _, err := moveCompletedPlan(executePlanRequest{
			PlanFile: planFile, GitSvc: gitSvc, Mode: processor.ModeFull,
			Config: &config.Config{MovePlanOnCompletion: true}, ChainPlanFiles: []string{planFile, "two.md"},
			ChainFinalizing: func() error { finalizing = true; return nil },
		}, "", &recordingWarner{})
		assert.False(t, moved)
		assert.True(t, finalizing)
		require.ErrorContains(t, err, "archive completed chain plan")
	})

	t.Run("chain_finalization_is_checkpointed_when_archival_is_disabled", func(t *testing.T) {
		finalizing := false
		moved, _, err := moveCompletedPlan(executePlanRequest{
			PlanFile: "docs/plans/one.md", Mode: processor.ModeFull,
			Config:          &config.Config{MovePlanOnCompletion: false},
			ChainPlanFiles:  []string{"docs/plans/one.md", "docs/plans/two.md"},
			ChainFinalizing: func() error { finalizing = true; return nil },
		}, "", &recordingWarner{})
		require.NoError(t, err)
		assert.False(t, moved)
		assert.True(t, finalizing)
	})

	t.Run("chain_archival_includes_its_report", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "one.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/one.md")
		runGit(t, dir, "commit", "-m", "add chain plan")
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		moved, _, err := moveCompletedPlan(executePlanRequest{
			PlanFile: planFile, GitSvc: gitSvc, Mode: processor.ModeFull,
			Config: &config.Config{MovePlanOnCompletion: true}, ChainPlanFiles: []string{planFile, "two.md"},
		}, "# Report: One\n", &recordingWarner{})

		require.NoError(t, err)
		assert.True(t, moved)
		assert.FileExists(t, filepath.Join(plansDir, "completed", "one.report.md"))
		assert.Equal(t, "move completed plan: one.md (+ report)",
			strings.TrimSpace(gitOutput(t, dir, "log", "-1", "--format=%s")))
	})

	t.Run("worktree_mode_archives_report_through_main_service", func(t *testing.T) {
		mainDir := setupTestRepo(t)
		plansDir := filepath.Join(mainDir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "main.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		runGit(t, mainDir, "add", "docs/plans/main.md")
		runGit(t, mainDir, "commit", "-m", "add main plan")
		mainSvc, err := git.NewService(mainDir, noopLogger())
		require.NoError(t, err)

		executionDir := setupTestRepo(t)
		executionSvc, err := git.NewService(executionDir, noopLogger())
		require.NoError(t, err)
		moved, _, err := moveCompletedPlan(executePlanRequest{
			PlanFile: filepath.Join(executionDir, "docs", "plans", "main.md"), MainPlanFile: planFile,
			GitSvc: executionSvc, MainGitSvc: mainSvc, Mode: processor.ModeFull,
			Config: &config.Config{MovePlanOnCompletion: true},
		}, "# Report: Main\n", &recordingWarner{})

		require.NoError(t, err)
		assert.True(t, moved)
		assert.FileExists(t, filepath.Join(plansDir, "completed", "main.md"))
		assert.FileExists(t, filepath.Join(plansDir, "completed", "main.report.md"))
		assert.NoFileExists(t, filepath.Join(executionDir, "docs", "plans", "completed", "main.report.md"))
	})

	t.Run("archive_on_run_branch_commits_through_the_run_service", func(t *testing.T) {
		mainDir := setupTestRepo(t)
		mainPlan := filepath.Join(mainDir, "docs", "plans", "main.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(mainPlan), 0o750))
		require.NoError(t, os.WriteFile(mainPlan, []byte("# Plan\n"), 0o600))
		mainHead := strings.TrimSpace(gitOutput(t, mainDir, "rev-parse", "HEAD"))
		mainSvc, err := git.NewService(mainDir, noopLogger())
		require.NoError(t, err)

		executionDir := setupTestRepo(t)
		executionPlan := filepath.Join(executionDir, "docs", "plans", "main.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(executionPlan), 0o750))
		require.NoError(t, os.WriteFile(executionPlan, []byte("# Plan\n"), 0o600))
		runGit(t, executionDir, "add", "docs/plans/main.md")
		runGit(t, executionDir, "commit", "-m", "add main plan")
		executionSvc, err := git.NewService(executionDir, noopLogger())
		require.NoError(t, err)

		moved, incomplete, err := moveCompletedPlan(executePlanRequest{
			PlanFile: executionPlan, MainPlanFile: mainPlan, GitSvc: executionSvc, MainGitSvc: mainSvc,
			ArchiveOnRunBranch: true, Mode: processor.ModeFull, Config: &config.Config{MovePlanOnCompletion: true},
		}, "# Report: Main\n", &recordingWarner{})

		require.NoError(t, err)
		require.NoError(t, incomplete)
		assert.True(t, moved)
		runGit(t, executionDir, "cat-file", "-e", "HEAD:docs/plans/completed/main.md")
		runGit(t, executionDir, "cat-file", "-e", "HEAD:docs/plans/completed/main.report.md")
		assert.FileExists(t, mainPlan, "the invoking checkout's plan is not archived")
		assert.NoDirExists(t, filepath.Join(mainDir, "docs", "plans", "completed"))
		assert.Equal(t, mainHead, strings.TrimSpace(gitOutput(t, mainDir, "rev-parse", "HEAD")))
	})

	t.Run("rejected_run_branch_archive_is_incomplete_not_fatal", func(t *testing.T) {
		dir := setupTestRepo(t)
		planFile := filepath.Join(dir, "docs", "plans", "hooked.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/hooked.md")
		runGit(t, dir, "commit", "-m", "add hooked plan")
		hook := filepath.Join(dir, ".git", "hooks", "commit-msg")
		require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\necho rejected by hook >&2\nexit 1\n"), 0o700)) //nolint:gosec // hook must be executable
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		moved, incomplete, moveErr := moveCompletedPlan(executePlanRequest{
			PlanFile: planFile, GitSvc: gitSvc, ArchiveOnRunBranch: true, Mode: processor.ModeFull,
			Config: &config.Config{MovePlanOnCompletion: true},
		}, "", &recordingWarner{})

		require.NoError(t, moveErr, "a single plan archived on its run branch keeps the single-plan semantics")
		assert.False(t, moved)
		require.ErrorContains(t, incomplete, "move hooked.md")
	})

	t.Run("report_write_failure_warns_after_archiving_plan", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		completedDir := filepath.Join(plansDir, "completed")
		require.NoError(t, os.MkdirAll(filepath.Join(completedDir, "failure.report.md"), 0o750))
		planFile := filepath.Join(plansDir, "failure.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/failure.md")
		runGit(t, dir, "commit", "-m", "add failure plan")
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		warner := &recordingWarner{}

		moved, incomplete, moveErr := moveCompletedPlan(executePlanRequest{
			PlanFile: planFile, GitSvc: gitSvc, Mode: processor.ModeFull,
			Config: &config.Config{MovePlanOnCompletion: true},
		}, "# Report: Failure\n", warner)

		require.NoError(t, moveErr)
		require.NoError(t, incomplete, "the plan itself archived, only its sidecar failed")
		assert.True(t, moved)
		require.Len(t, warner.msgs, 1)
		assert.Contains(t, warner.msgs[0], "failed to write completion report:")
		assert.FileExists(t, filepath.Join(completedDir, "failure.md"))
		assert.Equal(t, "move completed plan: failure.md",
			strings.TrimSpace(gitOutput(t, dir, "log", "-1", "--format=%s")))
	})

	t.Run("rejected_single_plan_archive_warns_and_reports_incomplete", func(t *testing.T) {
		// pins upstream #441: a commit hook rejecting the archive commit left the move staged
		// while the run reported a clean success with the reason only on stderr
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "hooked.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/hooked.md")
		runGit(t, dir, "commit", "-m", "add hooked plan")
		hook := filepath.Join(dir, ".git", "hooks", "commit-msg")
		require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\necho rejected by hook >&2\nexit 1\n"), 0o700)) //nolint:gosec // hook must be executable
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		warner := &recordingWarner{}

		moved, incomplete, moveErr := moveCompletedPlan(executePlanRequest{
			PlanFile: planFile, GitSvc: gitSvc, Mode: processor.ModeFull,
			Config: &config.Config{MovePlanOnCompletion: true},
		}, "", warner)

		require.NoError(t, moveErr, "a single plan's archive failure must not fail the run")
		assert.False(t, moved)
		require.ErrorContains(t, incomplete, "move hooked.md")
		require.Len(t, warner.msgs, 1)
		assert.Contains(t, warner.msgs[0], "failed to move plan to completed:")
	})

	t.Run("unrestored_finalize_checkout_leaves_the_plan_in_place", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "unrestored.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/unrestored.md")
		runGit(t, dir, "commit", "-m", "add unrestored plan")
		head := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		req := executePlanRequest{
			PlanFile: planFile, GitSvc: gitSvc, Mode: processor.ModeFull,
			Config: &config.Config{MovePlanOnCompletion: true},
		}
		warner := &recordingWarner{}

		moved, incomplete, moveErr := archiveAfterFinalize(req, processor.FinalizeOutcome{
			Status: processor.FinalizeBlocked, Reason: "x; restore failed: a merge is in progress", Unrestored: true,
		}, "", warner)

		require.NoError(t, moveErr, "an unrestored finalize must not fail the run")
		assert.False(t, moved)
		require.EqualError(t, incomplete, "plan left in place: finalize blocked: x; restore failed: a merge is in progress")
		require.Len(t, warner.msgs, 1)
		assert.FileExists(t, planFile)
		assert.Equal(t, head, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")), "no archive commit")

		moved, incomplete, moveErr = archiveAfterFinalize(req,
			processor.FinalizeOutcome{Status: processor.FinalizeBlocked, Reason: "conflict"}, "", warner)

		require.NoError(t, moveErr)
		require.NoError(t, incomplete)
		assert.True(t, moved, "a restored blocked sync archives as usual")
	})

	t.Run("merge_in_progress_before_finalize_leaves_plan_and_index_unchanged", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "pending.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/pending.md")
		runGit(t, dir, "commit", "-m", "add pending plan")
		runGit(t, dir, "checkout", "-b", "side")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "side.txt"), []byte("side\n"), 0o600))
		runGit(t, dir, "add", "side.txt")
		runGit(t, dir, "commit", "-m", "side work")
		runGit(t, dir, "checkout", "master")
		// -s ours leaves MERGE_HEAD with an index that matches HEAD, which finalize preserves
		runGit(t, dir, "merge", "--no-commit", "--no-ff", "-s", "ours", "side")
		head := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		mergeHead := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "MERGE_HEAD"))
		index := gitOutput(t, dir, "ls-files", "--stage")
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		req := executePlanRequest{
			PlanFile: planFile, GitSvc: gitSvc, Mode: processor.ModeFull,
			Config: &config.Config{MovePlanOnCompletion: true},
		}
		warner := &recordingWarner{}

		moved, incomplete, moveErr := archiveAfterFinalize(req, processor.FinalizeOutcome{
			Status: processor.FinalizeBlocked, Reason: "a merge is in progress", Unrestored: true,
		}, "report", warner)

		require.NoError(t, moveErr)
		assert.False(t, moved)
		require.EqualError(t, incomplete, "plan left in place: finalize blocked: a merge is in progress")
		assert.FileExists(t, planFile)
		assert.NoDirExists(t, filepath.Join(plansDir, "completed"))
		assert.Equal(t, head, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")), "no archive commit")
		assert.Equal(t, mergeHead, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "MERGE_HEAD")),
			"the user's merge is preserved")
		assert.Equal(t, index, gitOutput(t, dir, "ls-files", "--stage"), "nothing is staged into the merge")
		assert.Empty(t, gitOutput(t, dir, "status", "--porcelain"))
	})

	t.Run("stops_on_abort_even_when_executor_returns_nil", func(t *testing.T) {
		dir := setupTestRepo(t)
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{
			filepath.Join(plansDir, "one.md"),
			filepath.Join(plansDir, "two.md"),
		}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
		runGit(t, dir, "commit", "-m", "add abort chain plans")

		progressDir := filepath.Join(dir, ".loopai", "progress")
		require.NoError(t, os.MkdirAll(progressDir, 0o750))
		calls := 0
		var out bytes.Buffer
		err = runPlanChain(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), OrcaStop: &cleanupHolder{},
		}, nil, nil, &out, func(_ context.Context, gotOpts opts, _ executePlanRequest, _ *plan.Selector) error {
			calls++
			artifact := filepath.Join(progressDir,
				"progress-"+strings.TrimSuffix(filepath.Base(gotOpts.PlanFile), ".md")+".txt")
			require.NoError(t, os.WriteFile(artifact, []byte("started\n"), 0o600))
			return nil // executePlan's public abort contract
		})
		require.NoError(t, err)
		assert.Equal(t, 1, calls)
		assert.Contains(t, out.String(), "plan chain stopped: 0/2 plans succeeded")
		assert.NotContains(t, out.String(), "plan 2/2")
		assert.FileExists(t, filepath.Join(progressDir, "progress-one.txt"))
		assert.NoFileExists(t, filepath.Join(progressDir, "progress-two.txt"))
		assert.FileExists(t, plans[1], "the successor plan must remain active and untouched")
		assert.NoFileExists(t, filepath.Join(plansDir, "completed", "two.md"))
		assert.Empty(t, strings.TrimSpace(gitOutput(t, dir, "branch", "--list", "two")))
	})

	t.Run("archives_each_plan_and_writes_distinct_progress_files", func(t *testing.T) {
		dir := setupTestRepo(t)
		originalDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { require.NoError(t, os.Chdir(originalDir)) })

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{
			filepath.Join(plansDir, "one.md"),
			filepath.Join(plansDir, "two.md"),
		}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
		runGit(t, dir, "commit", "-m", "add archival chain plans")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		cfg := &config.Config{MovePlanOnCompletion: true}
		err = runPlanChain(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, executePlanRequest{
			Mode: processor.ModeFull, GitSvc: gitSvc, Config: cfg,
			Colors: testColors(), OrcaStop: &cleanupHolder{},
		}, nil, nil, io.Discard, func(_ context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
			branch := gotReq.GitSvc.EffectiveBranchName(gotOpts.PlanFile, "")
			log, logErr := progress.NewLogger(progress.Config{
				PlanFile: gotOpts.PlanFile, Mode: string(gotReq.Mode), Branch: branch, NoColor: true,
			}, testColors(), &status.PhaseHolder{})
			require.NoError(t, logErr)
			require.NoError(t, log.Close())
			require.NoError(t, gotReq.GitSvc.MovePlanToCompleted(gotOpts.PlanFile))
			gotReq.Outcome.succeeded = true
			return nil
		})
		require.NoError(t, err)

		for _, name := range []string{"one", "two"} {
			assert.NoFileExists(t, filepath.Join(plansDir, name+".md"))
			assert.FileExists(t, filepath.Join(plansDir, "completed", name+".md"))
			progressPath := filepath.Join(dir, ".loopai", "progress", "progress-"+name+".txt")
			assert.FileExists(t, progressPath)
			content, readErr := os.ReadFile(progressPath) //nolint:gosec // test-owned path under t.TempDir
			require.NoError(t, readErr)
			assert.Contains(t, string(content), filepath.Join(plansDir, name+".md"))
		}
	})

	t.Run("production_worktree_pipeline_stacks_archives_and_cleans_up", func(t *testing.T) {
		dir := setupTestRepo(t)
		originalDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { require.NoError(t, os.Chdir(originalDir)) })
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		for _, planFile := range plans {
			require.NoError(t, os.WriteFile(planFile,
				[]byte("# Plan\n\n### Task 1: Done\n\n- [x] already complete\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
		runGit(t, dir, "commit", "-m", "add production chain plans")
		fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
		writeExecutable(t, fakeClaude, `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"content_block_delta","delta":{"type":"text_delta","text":"<<<RALPHEX:ALL_TASKS_DONE>>>"}}'
printf '%s\n' '{"type":"result","result":""}'
`)
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		cfg := &config.Config{
			WorktreeEnabled: true, ClaudeCommand: fakeClaude, MovePlanOnCompletion: true,
		}
		req := executePlanRequest{
			Mode: processor.ModeTasksOnly, GitSvc: gitSvc, Config: cfg, Colors: testColors(),
			DefaultBranch: "master", BaseRef: "master", WtCleanup: &cleanupHolder{},
			OrcaStop: &cleanupHolder{}, SetupTitles: startOrcaReporter(cfg, "", status.PhaseTask),
		}
		err = runSelectedPlans(t.Context(), opts{
			TasksOnly: true, MaxIterations: 1, NoColor: true, Worktree: true,
			PlanFile: plans[0], PlanFiles: plans,
		}, req, plan.NewSelector(plansDir, testColors()), req.SetupTitles, io.Discard, selectAndExecutePlan)
		require.NoError(t, err)

		cwd, err := os.Getwd()
		require.NoError(t, err)
		resolvedDir, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)
		assert.Equal(t, resolvedDir, cwd)
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "one"))
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "two"))
		runGit(t, dir, "merge-base", "--is-ancestor", "one", "two")
		for _, name := range []string{"one", "two"} {
			assert.FileExists(t, filepath.Join(plansDir, name+".md"),
				"worktree chains must leave the source checkout untouched")
			assert.NoFileExists(t, filepath.Join(plansDir, "completed", name+".md"))
			assert.Contains(t, gitOutput(t, dir, "ls-tree", "--name-only", "two", "docs/plans/completed/"+name+".md"),
				"docs/plans/completed/"+name+".md")
			assert.Empty(t, strings.TrimSpace(gitOutput(t, dir, "ls-tree", "--name-only", "two", "docs/plans/"+name+".md")))
			logs, globErr := filepath.Glob(filepath.Join(dir, ".loopai", "progress", "progress-"+name+"*.txt"))
			require.NoError(t, globErr)
			assert.NotEmpty(t, logs)
		}
		assert.Contains(t, gitOutput(t, dir, "ls-tree", "--name-only", "one", "docs/plans/completed/one.md"),
			"docs/plans/completed/one.md")
		assert.Contains(t, gitOutput(t, dir, "ls-tree", "--name-only", "one", "docs/plans/two.md"),
			"docs/plans/two.md")
	})

	t.Run("worktree_chain_reconciles_dirty_inputs_before_closeout", func(t *testing.T) {
		dir := setupTestRepo(t)
		originalDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { require.NoError(t, os.Chdir(originalDir)) })
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
		basePlan := "# Base Plan\n\n### Task 1: Done\n\n- [x] complete\n"
		require.NoError(t, os.WriteFile(plans[0], []byte(basePlan), 0o600))
		runGit(t, dir, "add", "docs/plans/one.md")
		runGit(t, dir, "commit", "-m", "add tracked chain plan")
		require.NoError(t, os.WriteFile(plans[0], []byte(strings.Replace(basePlan, "Base", "Modified", 1)), 0o600))
		require.NoError(t, os.WriteFile(plans[1], []byte("# New Plan\n\n### Task 1: Done\n\n- [x] complete\n"), 0o600))
		fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
		writeExecutable(t, fakeClaude, `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"content_block_delta","delta":{"type":"text_delta","text":"<<<RALPHEX:ALL_TASKS_DONE>>>"}}'
printf '%s\n' '{"type":"result","result":""}'
`)
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		cfg := &config.Config{WorktreeEnabled: true, ClaudeCommand: fakeClaude, MovePlanOnCompletion: true}
		req := executePlanRequest{
			Mode: processor.ModeTasksOnly, GitSvc: gitSvc, Config: cfg, Colors: testColors(),
			DefaultBranch: "master", BaseRef: "master", WtCleanup: &cleanupHolder{},
			OrcaStop: &cleanupHolder{}, SetupTitles: startOrcaReporter(cfg, "", status.PhaseTask),
		}
		err = runSelectedPlans(t.Context(), opts{
			TasksOnly: true, MaxIterations: 1, NoColor: true, Worktree: true,
			PlanFile: plans[0], PlanFiles: plans,
		}, req, plan.NewSelector(plansDir, testColors()), req.SetupTitles, io.Discard, selectAndExecutePlan)
		require.NoError(t, err)

		contents, err := os.ReadFile(plans[0])
		require.NoError(t, err)
		assert.Equal(t, basePlan, string(contents))
		assert.NoFileExists(t, plans[1])
		dirty, err := gitSvc.IsDirtyAll()
		require.NoError(t, err)
		assert.False(t, dirty)
		runGit(t, dir, "merge", "two")
		assert.FileExists(t, filepath.Join(plansDir, "completed", "one.md"))
		assert.FileExists(t, filepath.Join(plansDir, "completed", "two.md"))
	})
}

func testPlanChainRejectsAdvancedCompletedBranch(t *testing.T) {
	dir := setupTestRepo(t)
	plansDir := filepath.Join(dir, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
	for _, planFile := range plans {
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
	}
	runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
	runGit(t, dir, "commit", "-m", "add resumable plans")
	runGit(t, dir, "checkout", "-b", "one")
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	savedTip, err := gitSvc.HeadHash()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "follow-up.txt"), []byte("fix\n"), 0o600))
	runGit(t, dir, "add", "follow-up.txt")
	runGit(t, dir, "commit", "-m", "follow up completed plan")
	o := opts{PlanFile: plans[0], PlanFiles: plans}
	require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
		Mode: string(processor.ModeFull), Completed: 1, PreviousTip: savedTip,
	}))

	_, _, err = verifiedPlanChainCheckpoint(t.Context(), o, gitSvc, false, false)
	require.ErrorContains(t, err, "tip changed from saved predecessor tip")
}

func TestValidateExecutionRepositoryRejectsBusyChainBeforeCheckpointRecovery(t *testing.T) {
	dir := setupTestRepo(t)
	plansDir := filepath.Join(dir, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
	for _, planFile := range plans {
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
	}
	runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
	runGit(t, dir, "commit", "-m", "add lock test plans")
	o := opts{PlanFile: plans[0], PlanFiles: plans}
	require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
		Mode: string(processor.ModeFull), Active: 1,
	}))

	owner, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	lockIdentity := planChainRunLockIdentity()
	release, err := owner.AcquirePlanChainRunLock(lockIdentity)
	require.NoError(t, err)
	defer func() { require.NoError(t, release()) }()

	contender, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	returnedRelease, err := validateExecutionRepository(t.Context(), o, contender, false, false, executionIO{})
	assert.Nil(t, returnedRelease)
	var busyErr *git.ErrPlanChainBusy
	require.ErrorAs(t, err, &busyErr)

	saved, found, loadErr := loadPlanChainCheckpoint(dir, plans, string(processor.ModeFull))
	require.NoError(t, loadErr)
	assert.True(t, found)
	assert.Equal(t, 1, saved.Active, "a busy contender must not rewrite a live checkpoint")

	otherPlans := []string{filepath.Join(plansDir, "three.md"), filepath.Join(plansDir, "four.md")}
	returnedRelease, err = validateExecutionRepository(t.Context(),
		opts{PlanFile: otherPlans[0], PlanFiles: otherPlans}, contender, false, false, executionIO{})
	assert.Nil(t, returnedRelease)
	require.ErrorAs(t, err, &busyErr, "different plan lists must share the repository-wide chain lock")
}

func TestValidateExecutionRepositoryReleasesChainLockAfterValidationFailure(t *testing.T) {
	dir := setupTestRepo(t)
	plansDir := filepath.Join(dir, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two..bad.md")}
	for _, planFile := range plans {
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
	}
	runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two..bad.md")
	runGit(t, dir, "commit", "-m", "add invalid lock test plans")
	o := opts{PlanFile: plans[0], PlanFiles: plans}

	svc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	release, err := validateExecutionRepository(t.Context(), o, svc, false, false, executionIO{})
	assert.Nil(t, release)
	require.ErrorContains(t, err, "invalid plan branch")

	lockIdentity := planChainRunLockIdentity()
	release, err = svc.AcquirePlanChainRunLock(lockIdentity)
	require.NoError(t, err, "validation failure must release the chain lock")
	require.NoError(t, release())
}

func testPlanChainRejectsRewrittenActiveBranch(t *testing.T) {
	dir := setupTestRepo(t)
	plansDir := filepath.Join(dir, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
	for _, planFile := range plans {
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
	}
	runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
	runGit(t, dir, "commit", "-m", "add recovery plans")
	runGit(t, dir, "checkout", "-b", "one")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "prepared.txt"), []byte("prepared\n"), 0o600))
	runGit(t, dir, "add", "prepared.txt")
	runGit(t, dir, "commit", "-m", "prepare active plan")
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	activeStartTip, err := gitSvc.HeadHash()
	require.NoError(t, err)
	runGit(t, dir, "checkout", "master")
	runGit(t, dir, "branch", "-f", "one", "master")
	o := opts{PlanFile: plans[0], PlanFiles: plans}
	require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
		Mode: string(processor.ModeFull), Active: 1, ActiveStartTip: activeStartTip,
		ActivePrepared: true, ActiveFinalizing: true,
	}))

	_, _, err = verifiedPlanChainCheckpoint(t.Context(), o, gitSvc, false, false)
	require.ErrorContains(t, err, "no longer contains saved start tip")
	saved, found, loadErr := loadPlanChainCheckpoint(dir, plans, string(processor.ModeFull))
	require.NoError(t, loadErr)
	assert.True(t, found)
	assert.Equal(t, 1, saved.Active, "failed recovery must preserve the active checkpoint")
}

func testPlanChainRecoveryWithoutArchival(t *testing.T) {
	dir := setupTestRepo(t)
	plansDir := filepath.Join(dir, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
	for _, planFile := range plans {
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
	}
	runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
	runGit(t, dir, "commit", "-m", "add no-archive recovery plans")
	runGit(t, dir, "checkout", "-b", "one")
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	activeStartTip, err := gitSvc.HeadHash()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(plans[0], []byte("# Plan\n\n- [x] Done\n"), 0o600))
	runGit(t, dir, "add", "docs/plans/one.md")
	runGit(t, dir, "commit", "-m", "complete first plan without archival")
	completedTip, err := gitSvc.HeadHash()
	require.NoError(t, err)
	o := opts{PlanFile: plans[0], PlanFiles: plans}
	require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
		Mode: string(processor.ModeFull), Active: 1, ActiveStartTip: activeStartTip,
		ActivePrepared: true, ActiveFinalizing: true,
	}))

	calls := 0
	err = runPlanChain(t.Context(), o, executePlanRequest{
		Mode: processor.ModeFull, GitSvc: gitSvc,
		Config: &config.Config{MovePlanOnCompletion: false}, OrcaStop: &cleanupHolder{},
	}, nil, nil, io.Discard, func(_ context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
		calls++
		assert.Equal(t, plans[1], gotOpts.PlanFile)
		assert.Equal(t, completedTip, gotReq.WorktreeStartRef)
		gotReq.Outcome.succeeded = true
		gotReq.Outcome.branchTip = completedTip
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
}

func testPlanChainClearsDeletedPreparedBranch(t *testing.T) {
	dir := setupTestRepo(t)
	plansDir := filepath.Join(dir, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
	for _, planFile := range plans {
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
	}
	runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
	runGit(t, dir, "commit", "-m", "add prepared resume plans")
	runGit(t, dir, "branch", "one")
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	preparedTip, err := gitSvc.BranchHash("one")
	require.NoError(t, err)
	initialPlans, err := gitSvc.CapturePlanChainSourceState(plans)
	require.NoError(t, err)
	o := opts{PlanFile: plans[0], PlanFiles: plans}
	require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
		Mode: string(processor.ModeFull), Worktree: true, MovePlanOnCompletion: true, Active: 1,
		InitialTip: preparedTip, InitialPlanStates: initialPlans,
		ActiveStartTip: preparedTip, ActivePrepared: true,
	}))

	state, found, err := verifiedPlanChainCheckpoint(t.Context(), o, gitSvc, true, true)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, preparedTip, state.ResumePreparedTip)
	runGit(t, dir, "branch", "-D", "one")

	state, found, err = verifiedPlanChainCheckpoint(t.Context(), o, gitSvc, true, true)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Empty(t, state.ResumePreparedTip)
	saved, savedFound, err := loadPlanChainCheckpoint(dir, plans, string(processor.ModeFull))
	require.NoError(t, err)
	assert.True(t, savedFound)
	assert.Empty(t, saved.ResumePreparedTip)
}

func testPlanChainClearsMissingPreparedRevision(t *testing.T) {
	dir := setupTestRepo(t)
	plansDir := filepath.Join(dir, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
	for _, planFile := range plans {
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
	}
	runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
	runGit(t, dir, "commit", "-m", "add missing prepared revision plans")
	runGit(t, dir, "branch", "one")
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	initialTip, err := gitSvc.HeadHash()
	require.NoError(t, err)
	initialPlans, err := gitSvc.CapturePlanChainSourceState(plans)
	require.NoError(t, err)
	o := opts{PlanFile: plans[0], PlanFiles: plans}
	missingTip := strings.Repeat("1", 40)
	require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
		Mode: string(processor.ModeFull), Worktree: true, MovePlanOnCompletion: true,
		InitialTip: initialTip, InitialPlanStates: initialPlans, ResumePreparedTip: missingTip,
	}))

	state, found, err := verifiedPlanChainCheckpoint(t.Context(), o, gitSvc, true, true)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Empty(t, state.ResumePreparedTip)
	saved, savedFound, err := loadPlanChainCheckpoint(dir, plans, string(processor.ModeFull))
	require.NoError(t, err)
	assert.True(t, savedFound)
	assert.Empty(t, saved.ResumePreparedTip)
}

func testPlanChainRejectsRewoundPreparedBranch(t *testing.T) {
	dir := setupTestRepo(t)
	plansDir := filepath.Join(dir, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
	for _, planFile := range plans {
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
	}
	runGit(t, dir, "add", "docs/plans/one.md", "docs/plans/two.md")
	runGit(t, dir, "commit", "-m", "add rewound prepared resume plans")
	runGit(t, dir, "branch", "one")
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	preparedTip, err := gitSvc.BranchHash("one")
	require.NoError(t, err)
	o := opts{PlanFile: plans[0], PlanFiles: plans}
	require.NoError(t, savePlanChainCheckpoint(dir, plans, planChainCheckpoint{
		Mode: string(processor.ModeFull), Worktree: true, MovePlanOnCompletion: true, ResumePreparedTip: preparedTip,
	}))
	runGit(t, dir, "branch", "-f", "one", "HEAD~1")

	_, _, err = verifiedPlanChainCheckpoint(t.Context(), o, gitSvc, true, true)
	require.ErrorContains(t, err, "no longer contains saved prepared tip")
	saved, found, err := loadPlanChainCheckpoint(dir, plans, string(processor.ModeFull))
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, preparedTip, saved.ResumePreparedTip)
}

func TestRunSelectedPlansKeepsSinglePlanPath(t *testing.T) {
	wantErr := errors.New("single plan result")
	for _, planFiles := range [][]string{nil, {"one.md"}} {
		calls := 0
		o := opts{PlanFile: "one.md", PlanFiles: planFiles, Commit: true}
		req := executePlanRequest{Mode: processor.ModeFull}
		err := runSelectedPlans(t.Context(), o, req, nil, nil, io.Discard,
			func(_ context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
				calls++
				assert.Equal(t, o, gotOpts)
				assert.Equal(t, req, gotReq)
				return wantErr
			})
		require.ErrorIs(t, err, wantErr)
		assert.Equal(t, 1, calls)
	}
}

func TestRunSelectedPlansDispatchesChain(t *testing.T) {
	dir := setupTestRepo(t)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	plans := []string{"one.md", "two.md"}
	var calls []string
	err = runSelectedPlans(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, executePlanRequest{
		Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{}, OrcaStop: &cleanupHolder{},
	}, nil, nil, io.Discard, func(_ context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
		calls = append(calls, gotOpts.PlanFile)
		assert.Equal(t, plans, gotReq.ChainPlanFiles)
		gotReq.Outcome.succeeded = true
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, plans, calls)
}

func TestRunPlanChainStopsBeforeCanceledSuccessorSetup(t *testing.T) {
	dir := setupTestRepo(t)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	plans := []string{"one.md", "two.md"}
	var out bytes.Buffer
	calls := 0
	err = runPlanChain(ctx, opts{PlanFile: plans[0], PlanFiles: plans}, executePlanRequest{
		Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{}, OrcaStop: &cleanupHolder{},
	}, nil, nil, &out, func(_ context.Context, _ opts, gotReq executePlanRequest, _ *plan.Selector) error {
		calls++
		gotReq.Outcome.succeeded = true
		cancel()
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, calls)
	assert.NotContains(t, out.String(), "plan 2/2")
}

func TestRunPlanChainWaitsForPerPlanLifecycle(t *testing.T) {
	dir := setupTestRepo(t)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	originalDir, err := os.Getwd()
	require.NoError(t, err)
	worktreeDir := t.TempDir()

	originalNewOrcaReporter := newOrcaReporter
	t.Cleanup(func() { newOrcaReporter = originalNewOrcaReporter })
	var reporterPlans []string
	var titleOut bytes.Buffer
	newOrcaReporter = func(enabled bool, planFile, executor string) *orca.Reporter {
		reporterPlans = append(reporterPlans, planFile)
		return orca.NewWithOutput(enabled, planFile, executor, &titleOut, func() bool { return true })
	}

	plans := []string{"one.md", "two.md"}
	loggerOpen := false
	handoffs := 0
	calls := 0
	err = runPlanChain(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, executePlanRequest{
		Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{Orca: true},
		Colors: testColors(), OrcaStop: &cleanupHolder{},
	}, nil, nil, io.Discard, func(_ context.Context, _ opts, gotReq executePlanRequest, _ *plan.Selector) error {
		assert.False(t, loggerOpen, "the previous plan logger must be closed before the next opens")
		loggerOpen = true
		defer func() { loggerOpen = false }()
		if calls == 0 {
			require.NoError(t, os.Chdir(worktreeDir))
			defer func() { require.NoError(t, os.Chdir(originalDir)) }()
		} else {
			cwd, cwdErr := os.Getwd()
			require.NoError(t, cwdErr)
			assert.Equal(t, originalDir, cwd, "cwd must be restored before the next plan starts")
		}
		calls++
		require.NotNil(t, gotReq.CmuxHandoff)
		gotReq.CmuxHandoff()
		handoffs++
		gotReq.Outcome.succeeded = true
		return nil
	})
	require.NoError(t, err)
	assert.False(t, loggerOpen)
	assert.Equal(t, 2, handoffs)
	assert.Equal(t, plans, reporterPlans, "each plan gets a fresh setup reporter")
}

func TestRunPlanChainRetainsCmuxBusyStateAcrossSuccessorSetup(t *testing.T) {
	dir := setupTestRepo(t)
	plansDir := filepath.Join(dir, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	plans := []string{filepath.Join(plansDir, "one.md"), filepath.Join(plansDir, "two.md")}
	for _, planFile := range plans {
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
	}
	binDir := t.TempDir()
	commandLog := filepath.Join(binDir, "commands.log")
	writeExecutable(t, filepath.Join(binDir, "cmux"), `#!/bin/sh
printf '%s\n' "$*" >> "$CMUX_TEST_LOG"
`)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-chain")
	t.Setenv("CMUX_TEST_LOG", commandLog)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)

	err = runPlanChain(t.Context(), opts{PlanFile: plans[0], PlanFiles: plans}, executePlanRequest{
		Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{},
		Colors: testColors(), OrcaStop: &cleanupHolder{}, CmuxStop: &cleanupHolder{},
	}, nil, nil, io.Discard, func(ctx context.Context, gotOpts opts, gotReq executePlanRequest, _ *plan.Selector) error {
		rep := cmux.New(gotOpts.PlanFile, cmux.Models{})
		require.NotNil(t, rep)
		rep.Start(ctx)
		gotReq.CmuxHandoff()
		rep.Quiesce()
		gotReq.CmuxRetain(retainedCmuxRun{
			reporter: rep, planFile: gotOpts.PlanFile, branch: filepath.Base(gotOpts.PlanFile), elapsed: "1s",
		})
		gotReq.Outcome.succeeded = true
		return nil
	})
	require.NoError(t, err)
	data, err := os.ReadFile(commandLog) //nolint:gosec // test-owned command log
	require.NoError(t, err)
	commands := string(data)
	assert.Equal(t, 2, strings.Count(commands, "set-status loopai starting"))
	assert.Contains(t, commands, "set-status loopai done in 1s")
	assert.NotContains(t, commands, "clear-status loopai")
}

func TestExecutePlanRetainsCmuxBusyStateUntilCoordinatorRelease(t *testing.T) {
	dir := setupTestRepo(t)
	originalDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { require.NoError(t, os.Chdir(originalDir)) })
	planPath := filepath.Join(dir, "docs", "plans", "one.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(planPath), 0o750))
	require.NoError(t, os.WriteFile(planPath,
		[]byte("# Plan\n\n### Task 1: Done\n\n- [x] already complete\n"), 0o600))
	fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
	writeExecutable(t, fakeClaude, `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"content_block_delta","delta":{"type":"text_delta","text":"<<<RALPHEX:ALL_TASKS_DONE>>>"}}'
printf '%s\n' '{"type":"result","result":""}'
`)
	binDir := t.TempDir()
	commandLog := filepath.Join(binDir, "commands.log")
	writeExecutable(t, filepath.Join(binDir, "cmux"), `#!/bin/sh
printf '%s\n' "$*" >> "$CMUX_TEST_LOG"
`)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-chain-execute")
	t.Setenv("CMUX_TEST_LOG", commandLog)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	var retained *retainedCmuxRun
	err = executePlan(t.Context(), opts{TasksOnly: true, MaxIterations: 1, NoColor: true}, executePlanRequest{
		PlanFile: planPath, Mode: processor.ModeTasksOnly, GitSvc: gitSvc,
		Config: &config.Config{ClaudeCommand: fakeClaude}, Colors: testColors(), BaseRef: "master",
		ChainPlanFiles: []string{planPath, filepath.Join(dir, "docs", "plans", "two.md")},
		CmuxRetain:     func(run retainedCmuxRun) { retained = &run }, Outcome: &planExecutionOutcome{},
	})
	require.NoError(t, err)
	require.NotNil(t, retained)
	data, err := os.ReadFile(commandLog) //nolint:gosec // test-owned command log
	require.NoError(t, err)
	assert.NotContains(t, string(data), "clear-status loopai")

	retained.reporter.Stop()
	data, err = os.ReadFile(commandLog) //nolint:gosec // test-owned command log
	require.NoError(t, err)
	assert.Contains(t, string(data), "clear-status loopai")
}

func TestExecutePlanRemovesRunRecordAfterArchival(t *testing.T) {
	dir := setupTestRepo(t)
	originalDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { require.NoError(t, os.Chdir(originalDir)) })

	planPath := filepath.Join(dir, "docs", "plans", "record-cleanup.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(planPath), 0o750))
	require.NoError(t, os.WriteFile(planPath,
		[]byte("# Plan\n\n### Task 1: Done\n\n- [x] already complete\n"), 0o600))
	fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
	writeExecutable(t, fakeClaude, `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"content_block_delta","delta":{"type":"text_delta","text":"<<<RALPHEX:ALL_TASKS_DONE>>>"}}'
printf '%s\n' '{"type":"result","result":""}'
`)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)

	err = executePlan(t.Context(), opts{TasksOnly: true, MaxIterations: 1, NoColor: true}, executePlanRequest{
		PlanFile: planPath, Mode: processor.ModeTasksOnly, GitSvc: gitSvc,
		Config: &config.Config{ClaudeCommand: fakeClaude, MovePlanOnCompletion: true},
		Colors: testColors(), BaseRef: "master", Outcome: &planExecutionOutcome{},
	})
	require.NoError(t, err)

	assert.FileExists(t, filepath.Join(dir, "docs", "plans", "completed", "record-cleanup.md"))
	records, err := filepath.Glob(filepath.Join(dir, ".loopai", "progress", "*.run.json"))
	require.NoError(t, err)
	assert.Empty(t, records)
}

func TestRemoveRunRecordAfterArchivalWarnsOnFailure(t *testing.T) {
	store := &runRecordStore{path: filepath.Join(t.TempDir(), "record.run.json")}
	require.NoError(t, os.MkdirAll(store.path, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(store.path, "keeps-directory-non-empty"), []byte("x"), 0o600))

	stderr := captureStderr(t, func() { removeRunRecordAfterArchival(store, true) })

	assert.Contains(t, stderr, "warning: failed to remove run record:")
}

func TestExecutePlanWiresLiveTimingsIntoCompletionReport(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on windows
	dir := setupTestRepo(t)
	t.Chdir(dir)
	planPath := filepath.Join(dir, "docs", "plans", "timing.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(planPath), 0o750))
	require.NoError(t, os.WriteFile(planPath, []byte("# Timing\n\n### Task 1: Done\n- [x] complete\n"), 0o600))
	fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
	writeExecutable(t, fakeClaude, `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"content_block_delta","delta":{"type":"text_delta","text":"<<<RALPHEX:REVIEW_DONE>>>"}}'
printf '%s\n' '{"type":"result","result":""}'
`)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	err = executePlan(t.Context(), opts{Review: true, MaxIterations: 1, NoColor: true}, executePlanRequest{
		PlanFile: planPath, Mode: processor.ModeReview, GitSvc: gitSvc,
		Config: &config.Config{ClaudeCommand: fakeClaude, ReportEnabled: true},
		Colors: testColors(), BaseRef: "master", Outcome: &planExecutionOutcome{},
	})
	require.NoError(t, err)

	records, err := filepath.Glob(filepath.Join(dir, ".loopai", "progress", "*.run.json"))
	require.NoError(t, err)
	require.Len(t, records, 1)
	record, found, err := (&runRecordStore{path: records[0]}).Load()
	require.NoError(t, err)
	require.True(t, found)
	assert.Contains(t, record.PhaseDurations, "internal review")
	assert.Contains(t, record.Report, "| internal review |", "the report must receive the snapshot before the timer is finalized")
	assert.NotContains(t, record.Report, "finished: not recorded")
}

// a review block on another provider than the task phase is the one misconfiguration that
// raises no error, so this drives createRunner's spec wiring through a real review run
func TestExecutePlanRunsReviewBlockOnReviewProvider(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on windows
	dir := setupTestRepo(t)
	t.Chdir(dir)
	planPath := filepath.Join(dir, "docs", "plans", "split.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(planPath), 0o750))
	require.NoError(t, os.WriteFile(planPath, []byte("# Split\n\n### Task 1: Done\n- [x] complete\n"), 0o600))
	logDir := t.TempDir()
	fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
	writeExecutable(t, fakeClaude, `#!/bin/sh
printf '%s\n' "$*" >> '`+filepath.Join(logDir, "claude-args")+`'
cat >> '`+filepath.Join(logDir, "claude-prompts")+`'
printf '%s\n' '{"type":"content_block_delta","delta":{"type":"text_delta","text":"<<<RALPHEX:REVIEW_DONE>>>"}}'
printf '%s\n' '{"type":"result","result":""}'
`)
	fakeCodex := filepath.Join(t.TempDir(), "fake-codex")
	writeExecutable(t, fakeCodex, "#!/bin/sh\ntouch '"+filepath.Join(logDir, "codex-ran")+"'\n")
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)

	err = executePlan(t.Context(), opts{Review: true, MaxIterations: 1, NoColor: true}, executePlanRequest{
		PlanFile: planPath, Mode: processor.ModeReview, GitSvc: gitSvc,
		Config: &config.Config{
			ClaudeCommand: fakeClaude, CodexCommand: fakeCodex,
			TaskModel: "codex:gpt-6.2-astra:medium", ReviewModel: "claude:opus:high",
			ReviewFirstPrompt: "first review {{agent:scanner}}",
			CustomAgents:      []config.CustomAgent{{Name: "scanner", Prompt: "scan the diff"}},
		},
		Colors: testColors(), BaseRef: "master", Outcome: &planExecutionOutcome{},
	})
	require.NoError(t, err)

	assert.NoFileExists(t, filepath.Join(logDir, "codex-ran"), "the codex task provider must not run the review block")
	args, err := os.ReadFile(filepath.Join(logDir, "claude-args")) //nolint:gosec // test-owned temporary path
	require.NoError(t, err)
	assert.Contains(t, string(args), "--model opus --effort high")
	prompts, err := os.ReadFile(filepath.Join(logDir, "claude-prompts")) //nolint:gosec // test-owned temporary path
	require.NoError(t, err)
	assert.Contains(t, string(prompts), "Use the Task tool to launch a general-purpose agent")
	assert.NotContains(t, string(prompts), "spawn_agent(", "a claude review block must not receive codex agent syntax")
}

func TestSetOrcaCleanupStopsReporterOnForceExit(t *testing.T) {
	var titleOut bytes.Buffer
	titles := orca.NewWithOutput(true, "", config.ExecutorClaude, &titleOut, func() bool { return true })
	require.NotNil(t, titles)
	holder := &cleanupHolder{}

	setOrcaCleanup(holder, titles)
	forceExitCleanup(func() {}, holder)()

	assert.Equal(t, "\x1b]0;✳ loopai\a", titleOut.String())
}

func TestBuildRunnerLoggerWithOrcaReporterWritesTitle(t *testing.T) {
	var titles bytes.Buffer
	titleRep := orca.NewWithOutput(true, "", config.ExecutorClaude, &titles, func() bool { return true })
	require.NotNil(t, titleRep)

	out, _ := buildRunnerLogger(nil, titleRep, nil, &runnerLoggerRecorder{}, nil)
	out.PrintSection(status.NewTaskIterationSection(3))

	assert.Equal(t, "\x1b]0;◐ loopai · task 3 · claude\a", titles.String())
}

func TestRunWithSectionTimingFinishesBeforeReturning(t *testing.T) {
	tests := []struct {
		name   string
		runErr error
	}{
		{name: "success"},
		{name: "failure", runErr: errors.New("runner failed")},
		{name: "user abort", runErr: processor.ErrUserAborted},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inner := &runnerLoggerRecorder{}
			timer := progress.NewSectionTimer(inner, nil)
			validationTimer := progress.NewValidationTimer([]string{"make test"}, inner)
			run := func(context.Context) error {
				timer.PrintSection(status.NewTaskIterationSection(1))
				validationTimer.Handler()("make test", 2*time.Second)
				return tt.runErr
			}

			gotErr := runWithSectionTiming(t.Context(), run, timer)
			validationTimer.FinishRun()
			inner.calls = append(inner.calls, "downstream result handling")

			if tt.runErr == nil {
				require.NoError(t, gotErr)
			} else {
				require.ErrorIs(t, gotErr, tt.runErr)
			}
			require.Len(t, inner.calls, 6)
			assert.Equal(t, "section: task iteration 1", inner.calls[0])
			assert.Equal(t, "print: validation: make test took 2s", inner.calls[1])
			assert.Regexp(t, `^print: task iteration 1 took .+$`, inner.calls[2])
			assert.Regexp(t, `^print: phase durations: tasks .+ \(1\)$`, inner.calls[3])
			assert.Equal(t, "print: validation: 2s (1 runs)", inner.calls[4])
			assert.Equal(t, "downstream result handling", inner.calls[5])
		})
	}
}

func TestExecutePlan_ValidationTimingFromClaudeStreamReachesProgressLog(t *testing.T) {
	dir := setupTestRepo(t)
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	planPath := filepath.Join(dir, "docs", "plans", "validation-wiring.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(planPath), 0o750))
	require.NoError(t, os.WriteFile(planPath, []byte(`# Validation wiring

## Validation Commands

- `+"`make test`"+`

## Implementation Steps

### Task 1: Done

- [x] already complete
`), 0o600))
	fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
	writeExecutable(t, fakeClaude, `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-1","name":"Bash","input":{"command":"make test --token secret"}}]}}'
printf '%s\n' '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":"ok"}]}}'
printf '%s\n' '{"type":"content_block_delta","delta":{"type":"text_delta","text":"<<<RALPHEX:ALL_TASKS_DONE>>>"}}'
printf '%s\n' '{"type":"result","result":""}'
`)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	outcome := &planExecutionOutcome{}

	err = executePlan(t.Context(), opts{TasksOnly: true, MaxIterations: 1, NoColor: true}, executePlanRequest{
		PlanFile: planPath, Mode: processor.ModeTasksOnly, GitSvc: gitSvc,
		Config: &config.Config{ClaudeCommand: fakeClaude}, Colors: testColors(), BaseRef: "master",
		Outcome: outcome,
	})
	require.NoError(t, err)
	assert.True(t, outcome.succeeded)

	logs, err := filepath.Glob(filepath.Join(dir, ".loopai", "progress", "progress-*.txt"))
	require.NoError(t, err)
	require.Len(t, logs, 1)
	content, err := os.ReadFile(logs[0])
	require.NoError(t, err)
	assert.Contains(t, string(content), "validation: make test took ")
	assert.Regexp(t, `validation: \S+ \(1 runs\)`, string(content))
	assert.NotContains(t, string(content), "--token secret")
}

func TestExecutePlan_ValidationSummaryIsWrittenOnRunnerFailure(t *testing.T) {
	dir := setupTestRepo(t)
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	planPath := filepath.Join(dir, "docs", "plans", "validation-failure.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(planPath), 0o750))
	require.NoError(t, os.WriteFile(planPath, []byte(`# Validation failure

## Validation Commands

- make test

### Task 1: Incomplete

- [ ] still incomplete
`), 0o600))
	fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
	writeExecutable(t, fakeClaude, `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"tool-1","name":"Bash","input":{"command":"make test"}}]}}'
printf '%s\n' '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tool-1","content":"failed"}]}}'
printf '%s\n' '{"type":"result","result":""}'
`)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	outcome := &planExecutionOutcome{}

	err = executePlan(t.Context(), opts{TasksOnly: true, MaxIterations: 1, NoColor: true}, executePlanRequest{
		PlanFile: planPath, Mode: processor.ModeTasksOnly, GitSvc: gitSvc,
		Config: &config.Config{ClaudeCommand: fakeClaude}, Colors: testColors(), BaseRef: "master",
		Outcome: outcome,
	})
	require.Error(t, err)
	assert.False(t, outcome.succeeded)

	logs, globErr := filepath.Glob(filepath.Join(dir, ".loopai", "progress", "progress-*.txt"))
	require.NoError(t, globErr)
	require.Len(t, logs, 1)
	content, readErr := os.ReadFile(logs[0])
	require.NoError(t, readErr)
	assert.Regexp(t, `validation: \S+ \(1 runs\)`, string(content))
	assert.Contains(t, string(content), "Failed:")
}

func TestExecutePlan_PlanParseFailureUsesReporterAfterWorktreeHandoff(t *testing.T) {
	dir := setupTestRepo(t)
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	binDir := t.TempDir()
	argvLog := filepath.Join(binDir, "argv.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + argvLog + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "cmux"), []byte(script), 0o755)) //nolint:gosec // executable test fixture
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")

	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	originalNewOrcaReporter := newOrcaReporter
	t.Cleanup(func() { newOrcaReporter = originalNewOrcaReporter })
	var titleOut bytes.Buffer
	newOrcaReporter = func(enabled bool, planFile, executor string) *orca.Reporter {
		return orca.NewWithOutput(enabled, planFile, executor, &titleOut, func() bool { return true })
	}
	missingPlan := filepath.Join(dir, "docs", "plans", "removed.md")
	handedOff := false
	err = executePlan(t.Context(), opts{NoColor: true}, executePlanRequest{
		PlanFile: missingPlan, Mode: processor.ModeFull, GitSvc: gitSvc,
		Config: &config.Config{Orca: true}, Colors: testColors(), BaseRef: "master",
		CmuxHandoff: func() { handedOff = true },
	})
	require.ErrorContains(t, err, "parse plan validation commands")
	assert.True(t, handedOff, "the predecessor must release ownership once the execution reporter starts")
	assert.Equal(t, "\x1b]0;◐ loopai · task · claude\a"+
		"\x1b]0;✳ loopai · failed\a", titleOut.String())

	recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path is a test-owned file under t.TempDir
	require.NoError(t, readErr)
	assert.Equal(t, 1, strings.Count(string(recorded), "notify --title"))
	logs, globErr := filepath.Glob(filepath.Join(dir, ".loopai", "progress", "progress-*.txt"))
	require.NoError(t, globErr)
	require.Len(t, logs, 1)
	content, logErr := os.ReadFile(logs[0])
	require.NoError(t, logErr)
	assert.Contains(t, string(content), "Failed:")
	assert.Contains(t, string(content), "parse plan validation commands")
}

// captureStdout runs fn while redirecting os.Stdout (and the fatih/color Output
// target, which many progress prints use) to a pipe and returns the captured output.
// uses defer to restore global state even if fn panics or calls t.FailNow, preventing
// leaked redirections from breaking later tests.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	origStdout := os.Stdout
	origColorOutput := color.Output
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	color.Output = w

	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r)
		done <- buf.String()
	}()

	// ensure pipe is closed and globals are restored even if fn panics or t.FailNow is called;
	// closing w unblocks the reader goroutine so the pipe FDs are released, and closing r
	// releases the read-end FD rather than waiting for GC finalization.
	var closed bool
	closePipe := func() {
		if !closed {
			_ = w.Close()
			closed = true
		}
	}
	defer func() {
		closePipe()
		_ = r.Close()
		os.Stdout = origStdout
		color.Output = origColorOutput
	}()

	fn()

	closePipe()
	return <-done
}

// captureStderr runs fn while redirecting os.Stderr to a pipe and returns the captured output.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	origStderr := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stderr = w

	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r)
		done <- buf.String()
	}()

	defer func() {
		_ = w.Close()
		_ = r.Close()
		os.Stderr = origStderr
	}()

	fn()
	require.NoError(t, w.Close())
	return <-done
}

// testColors returns a Colors instance for testing.
func testColors() *progress.Colors {
	return progress.NewColors(testColorConfig())
}

// testColorConfig is a fully populated color config, as config.Load guarantees for real runs.
func testColorConfig() config.ColorConfig {
	return config.ColorConfig{
		Task:       "0,255,0",
		Review:     "0,255,255",
		Codex:      "255,0,255",
		ClaudeEval: "100,200,255",
		Warn:       "255,255,0",
		Error:      "255,0,0",
		Signal:     "255,100,100",
		Timestamp:  "138,138,138",
		Info:       "180,180,180",
	}
}

// skipIfClaudeNotAvailable loads config (read-only) and skips test if configured claude command is not in PATH.
// uses LoadReadOnly to avoid installing defaults to real user config directory during tests.
func skipIfClaudeNotAvailable(t *testing.T) {
	t.Helper()
	cfg, err := config.LoadReadOnly("")
	if err != nil {
		t.Skipf("failed to load config: %v", err)
	}
	claudeCmd := cfg.ClaudeCommand
	if claudeCmd == "" {
		claudeCmd = "claude"
	}
	if _, err := exec.LookPath(claudeCmd); err != nil {
		t.Skipf("%s not installed", claudeCmd)
	}
}

// parseTestOpts parses command-line args and marks explicitly set flags.
func parseTestOpts(t *testing.T, args ...string) opts {
	t.Helper()
	var o opts
	parser := flags.NewParser(&o, flags.Default)
	remaining, err := parser.ParseArgs(args)
	require.NoError(t, err)
	o.markFlagsSet(parser)
	require.NoError(t, o.applyPositionalArgs(remaining))
	return o
}

func TestParsePlanFiles(t *testing.T) {
	tests := []struct {
		name    string
		arg     string
		want    []string
		wantErr string
	}{
		{name: "single", arg: "docs/plans/one.md", want: []string{"docs/plans/one.md"}},
		{name: "multiple", arg: "one.md,two.md,three.md", want: []string{"one.md", "two.md", "three.md"}},
		{name: "whitespace trimmed", arg: " one.md,  two.md ,three.md  ", want: []string{"one.md", "two.md", "three.md"}},
		{name: "empty argument", arg: "", wantErr: "entry 1 is empty"},
		{name: "empty middle entry", arg: "one.md,,three.md", wantErr: "entry 2 is empty"},
		{name: "empty trailing entry", arg: "one.md,two.md,", wantErr: "entry 3 is empty"},
		{name: "duplicate", arg: "one.md, two.md,one.md", wantErr: "duplicate entry \"one.md\""},
		{name: "cleaned duplicate", arg: "docs/plans/one.md,docs/plans/./one.md", wantErr: "duplicate entry"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePlanFiles(tc.arg)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestParsePlanFilesRejectsFilesystemAliases(t *testing.T) {
	dir := t.TempDir()
	planPath := filepath.Join(dir, "plan.md")
	require.NoError(t, os.WriteFile(planPath, []byte("# Plan\n"), 0o600))

	_, err := parsePlanFiles(filepath.Join(dir, ".", "plan.md") + "," + planPath)
	require.ErrorContains(t, err, "duplicate entry")

	alias := filepath.Join(dir, "alias.md")
	if symlinkErr := os.Symlink(planPath, alias); symlinkErr != nil {
		t.Skipf("symlinks unavailable: %v", symlinkErr)
	}
	_, err = parsePlanFiles(planPath + "," + alias)
	require.ErrorContains(t, err, "duplicate entry")
}

func TestApplyPositionalArgsPlanChain(t *testing.T) {
	o := opts{}
	require.NoError(t, o.applyPositionalArgs([]string{" one.md, two.md "}))
	assert.Equal(t, "one.md", o.PlanFile)
	assert.Equal(t, []string{"one.md", "two.md"}, o.PlanFiles)

	t.Run("single plan remains the selected plan", func(t *testing.T) {
		single := opts{}
		require.NoError(t, single.applyPositionalArgs([]string{"docs/plans/one.md"}))
		assert.Equal(t, "docs/plans/one.md", single.PlanFile)
		assert.Equal(t, []string{"docs/plans/one.md"}, single.PlanFiles)
		assert.Empty(t, single.extraArgs)
	})

	t.Run("closeout feature is not split", func(t *testing.T) {
		closeout := opts{mergeSet: true}
		require.NoError(t, closeout.applyPositionalArgs([]string{"feature,with-comma"}))
		assert.Equal(t, "feature,with-comma", closeout.PlanFile)
		assert.Nil(t, closeout.PlanFiles)
	})
}

func TestHelpDocumentsPlanChain(t *testing.T) {
	var o opts
	parser := flags.NewParser(&o, flags.HelpFlag)
	parser.Name = "loopai"
	parser.Usage = commandUsage

	var help bytes.Buffer
	parser.WriteHelp(&help)

	assert.Contains(t, help.String(), "Usage:\n  loopai [OPTIONS] [plan-file[,plan-file...]]")
	planFileField, ok := reflect.TypeFor[opts]().FieldByName("PlanFile")
	require.True(t, ok)
	assert.Contains(t, planFileField.Tag.Get("description"), "comma-separated plan chain")
}

func TestLoopaiEnvironmentOptions(t *testing.T) {
	t.Setenv("LOOPAI_WEB_HOST", "0.0.0.0")
	t.Setenv("LOOPAI_CONFIG_DIR", "/tmp/loopai-config")
	t.Setenv("LOOPAI_ORCA", "true")

	o := parseTestOpts(t)

	assert.Equal(t, "0.0.0.0", o.Host)
	assert.Equal(t, "/tmp/loopai-config", o.ConfigDir)
	assert.True(t, o.Orca)
}

func TestOrcaEnvironmentOptionRejectsInvalidBoolean(t *testing.T) {
	t.Setenv("LOOPAI_ORCA", "maybe")
	var o opts
	parser := flags.NewParser(&o, flags.Default&^flags.PrintErrors)

	_, err := parser.ParseArgs(nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "--orca")
	assert.Contains(t, err.Error(), "expected bool")
}

func TestOrcaEnvironmentOptionBooleanValues(t *testing.T) {
	for _, tt := range []struct {
		value string
		want  bool
	}{
		{value: "true", want: true},
		{value: "1", want: true},
		{value: "false"},
		{value: "0"},
	} {
		t.Run(tt.value, func(t *testing.T) {
			t.Setenv("LOOPAI_ORCA", tt.value)
			o := parseTestOpts(t)
			assert.Equal(t, tt.want, o.Orca)
		})
	}
}

func TestClearFlagParsing(t *testing.T) {
	o := parseTestOpts(t, "--clear")
	assert.True(t, o.Clear)
}

func TestCmuxWorkspaceFlagParsing(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "unset"},
		{name: "bare means always", args: []string{"--cmux-workspace"}, want: "always"},
		{name: "explicit always", args: []string{"--cmux-workspace=always"}, want: "always"},
		{name: "auto", args: []string{"--cmux-workspace=auto"}, want: "auto"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := parseTestOpts(t, tc.args...)
			assert.Equal(t, tc.want, o.CmuxWorkspace)
		})
	}
}

func TestOrcaWithCmuxWorkspaceIsValid(t *testing.T) {
	o := parseTestOpts(t, "--orca", "--cmux-workspace=always", "plan.md")

	assert.True(t, o.Orca)
	assert.Equal(t, "always", o.CmuxWorkspace)
	require.NoError(t, validateFlags(o))
}

func TestCommitFlagParsing(t *testing.T) {
	t.Run("short flag sets commit", func(t *testing.T) {
		o := parseTestOpts(t, "-c")
		assert.True(t, o.Commit)
		assert.False(t, o.Codex)
	})

	t.Run("long flag sets commit", func(t *testing.T) {
		o := parseTestOpts(t, "--commit")
		assert.True(t, o.Commit)
		assert.False(t, o.Codex)
	})
}

func TestMergeFlagParsing(t *testing.T) {
	t.Run("bare flag auto detects base", func(t *testing.T) {
		o := parseTestOpts(t, "--merge")
		assert.True(t, o.mergeSet)
		assert.Empty(t, o.Merge)
	})

	t.Run("explicit base", func(t *testing.T) {
		o := parseTestOpts(t, "--merge=develop")
		assert.True(t, o.mergeSet)
		assert.Equal(t, "develop", o.Merge)
	})

	t.Run("bare flag does not swallow conflicting execution flag", func(t *testing.T) {
		o := parseTestOpts(t, "--merge", "--worktree")
		assert.True(t, o.mergeSet)
		assert.True(t, o.Worktree)
		require.Error(t, validateFlags(o))
	})

	// the whole feature argument rests on optional-value leaving the next token positional; were
	// it consumed as the base, "--merge myfeature" would silently merge the current branch into a
	// branch named myfeature instead of closing out myfeature
	t.Run("bare flag leaves the feature argument positional", func(t *testing.T) {
		o := parseTestOpts(t, "--merge", "myfeature")
		assert.True(t, o.mergeSet)
		assert.Empty(t, o.Merge)
		assert.Equal(t, "myfeature", o.PlanFile)
		require.NoError(t, validateFlags(o))
	})

	t.Run("explicit base keeps the feature argument positional", func(t *testing.T) {
		o := parseTestOpts(t, "--merge=develop", "myfeature")
		assert.Equal(t, "develop", o.Merge)
		assert.Equal(t, "myfeature", o.PlanFile)
		require.NoError(t, validateFlags(o))
	})
}

func TestPRFlagParsing(t *testing.T) {
	t.Run("bare flag auto detects base", func(t *testing.T) {
		o := parseTestOpts(t, "--pr")
		assert.True(t, o.prSet)
		assert.Empty(t, o.PR)
	})

	t.Run("explicit base", func(t *testing.T) {
		o := parseTestOpts(t, "--pr=develop")
		assert.True(t, o.prSet)
		assert.Equal(t, "develop", o.PR)
	})

	t.Run("bare flag does not swallow conflicting execution flag", func(t *testing.T) {
		o := parseTestOpts(t, "--pr", "--tasks-only")
		assert.True(t, o.prSet)
		assert.True(t, o.TasksOnly)
		require.Error(t, validateFlags(o))
	})

	t.Run("bare flag leaves the feature argument positional", func(t *testing.T) {
		o := parseTestOpts(t, "--pr", "myfeature")
		assert.True(t, o.prSet)
		assert.Empty(t, o.PR)
		assert.Equal(t, "myfeature", o.PlanFile)
		require.NoError(t, validateFlags(o))
	})
}

func TestReportFlagParsing(t *testing.T) {
	t.Run("defaults to current branch", func(t *testing.T) {
		o := parseTestOpts(t, "--report")
		assert.True(t, o.Report)
		assert.Empty(t, o.PlanFile)
		require.NoError(t, validateFlags(o))
	})

	t.Run("leaves feature argument positional", func(t *testing.T) {
		o := parseTestOpts(t, "--report", "20260807-feature")
		assert.True(t, o.Report)
		assert.Equal(t, "20260807-feature", o.PlanFile)
		require.NoError(t, validateFlags(o))
	})
}

func TestCloseoutRejectsExplicitZeroOrEmptyExecutionFlags(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "clear with zero max iterations", args: []string{"--clear", "--max-iterations=0"}},
		{name: "merge with zero review patience", args: []string{"--merge", "--review-patience=0"}},
		{name: "pr with empty claude command", args: []string{"--pr", "--claude-command="}},
		{name: "report with zero max iterations", args: []string{"--report", "--max-iterations=0"}},
		{name: "clear with empty codex args", args: []string{"--clear", "--codex-args="}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := parseTestOpts(t, tt.args...)
			assert.True(t, o.executionModeSet)
			require.Error(t, validateFlags(o))
		})
	}
}

func TestPromptPlanDescription(t *testing.T) {
	colors := testColors()

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{name: "normal_input", input: "add user authentication\n", expected: "add user authentication"},
		{name: "input_with_whitespace", input: "  add caching  \n", expected: "add caching"},
		{name: "empty_input", input: "\n", expected: ""},
		{name: "only_whitespace", input: "   \n", expected: ""},
		{name: "multiword_description", input: "implement health check endpoint with metrics\n", expected: "implement health check endpoint with metrics"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reader := strings.NewReader(tc.input)
			result := plan.PromptDescription(t.Context(), reader, colors)
			assert.Equal(t, tc.expected, result)
		})
	}

	t.Run("eof_returns_empty", func(t *testing.T) {
		// empty reader simulates EOF (Ctrl+D)
		reader := strings.NewReader("")
		result := plan.PromptDescription(t.Context(), reader, colors)
		assert.Empty(t, result)
	})

	t.Run("context_canceled_returns_empty", func(t *testing.T) {
		// canceled context simulates Ctrl+C
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // cancel immediately
		reader := strings.NewReader("some input\n")
		result := plan.PromptDescription(ctx, reader, colors)
		assert.Empty(t, result)
	})
}

func TestDetermineMode(t *testing.T) {
	tests := []struct {
		name     string
		opts     opts
		expected processor.Mode
	}{
		{name: "default_is_full", opts: opts{}, expected: processor.ModeFull},
		{name: "review_flag", opts: opts{Review: true}, expected: processor.ModeReview},
		{name: "external_only_flag", opts: opts{ExternalOnly: true}, expected: processor.ModeCodexOnly},
		{name: "external_only_takes_precedence_over_review", opts: opts{Review: true, ExternalOnly: true}, expected: processor.ModeCodexOnly},
		{name: "tasks_only_flag", opts: opts{TasksOnly: true}, expected: processor.ModeTasksOnly},
		{name: "tasks_only_takes_precedence_over_external", opts: opts{TasksOnly: true, ExternalOnly: true}, expected: processor.ModeTasksOnly},
		{name: "tasks_only_takes_precedence_over_review", opts: opts{TasksOnly: true, Review: true}, expected: processor.ModeTasksOnly},
		{name: "plan_flag", opts: opts{PlanDescription: "add caching"}, expected: processor.ModePlan},
		{name: "plan_takes_precedence_over_review", opts: opts{PlanDescription: "add caching", Review: true}, expected: processor.ModePlan},
		{name: "plan_takes_precedence_over_external", opts: opts{PlanDescription: "add caching", ExternalOnly: true}, expected: processor.ModePlan},
		{name: "plan_takes_precedence_over_tasks_only", opts: opts{PlanDescription: "add caching", TasksOnly: true}, expected: processor.ModePlan},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := determineMode(tc.opts)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestWorktreeIgnoredWarning(t *testing.T) {
	const warningPrefix = "warning: --worktree is ignored by "
	tests := []struct {
		name string
		o    opts
		mode processor.Mode
		want string
	}{
		{
			name: "review",
			o:    opts{Worktree: true, Review: true},
			mode: processor.ModeReview,
			want: warningPrefix + "--review; review modes run in the current checkout and create no branch or worktree",
		},
		{
			name: "external only",
			o:    opts{Worktree: true, ExternalOnly: true},
			mode: processor.ModeCodexOnly,
			want: warningPrefix + "--external-only; review modes run in the current checkout and create no branch or worktree",
		},
		{
			name: "external only takes mode precedence over review",
			o:    opts{Worktree: true, Review: true, ExternalOnly: true},
			mode: processor.ModeCodexOnly,
			want: warningPrefix + "--external-only; review modes run in the current checkout and create no branch or worktree",
		},
		{name: "full mode", o: opts{Worktree: true}, mode: processor.ModeFull},
		{name: "tasks only", o: opts{Worktree: true, TasksOnly: true}, mode: processor.ModeTasksOnly},
		{name: "plan", o: opts{Worktree: true, PlanDescription: "plan"}, mode: processor.ModePlan},
		{name: "generate agents", o: opts{Worktree: true, GenAgents: true}, mode: processor.ModeGenAgents},
		{name: "review without worktree", o: opts{Review: true}, mode: processor.ModeReview},
		{name: "external only without worktree", o: opts{ExternalOnly: true}, mode: processor.ModeCodexOnly},
		{name: "config worktree alone", o: opts{}, mode: processor.ModeReview},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, worktreeIgnoredWarning(tc.o, tc.mode))
		})
	}
}

func TestReviewModePreflightWarnsAndAllowsFeatureBranch(t *testing.T) {
	dir := setupTestRepo(t)
	runGit(t, dir, "checkout", "-b", "feature")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
	runGit(t, dir, "add", "feature.txt")
	runGit(t, dir, "commit", "-m", "feature")

	o := opts{Worktree: true, Review: true}
	mode := determineMode(o)
	warning := worktreeIgnoredWarning(o, mode)
	assert.Equal(t, "warning: --worktree is ignored by --review; review modes run in the current checkout and create no branch or worktree", warning)
	var stderr bytes.Buffer
	printWorktreeIgnoredWarning(&stderr, o, mode)
	assert.Equal(t, warning+"\n", stderr.String())
	assert.Equal(t, 1, strings.Count(stderr.String(), warning))

	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	assert.NoError(t, checkReviewDiffRange(t.Context(), gitSvc, mode, "master"))
}

func TestRunReviewPreflightPrecedesReporterAndDependencies(t *testing.T) {
	dir := setupTestRepo(t)
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config"), []byte(
		"orca = true\nclaude_command = missing-loopai-claude-command\n"), 0o600))

	originalNewOrcaReporter := newOrcaReporter
	t.Cleanup(func() { newOrcaReporter = originalNewOrcaReporter })
	reporterCalls := 0
	newOrcaReporter = func(bool, string, string) *orca.Reporter {
		reporterCalls++
		return &orca.Reporter{}
	}

	var runErr error
	stderr := captureStderr(t, func() {
		runErr = run(t.Context(), opts{
			Review: true, Worktree: true, ConfigDir: configDir, NoColor: true,
		})
	})

	require.ErrorContains(t, runErr, "nothing to review")
	assert.NotContains(t, runErr.Error(), "install Claude Code")
	assert.Equal(t, 0, reporterCalls, "empty-range preflight must run before title reporting")
	assert.Equal(t, 1, strings.Count(stderr, "warning: --worktree is ignored by --review"))
	assert.NoDirExists(t, filepath.Join(dir, ".loopai", "progress"))
}

func TestCompleteReviewStartup(t *testing.T) {
	dir := setupTestRepo(t)
	runGit(t, dir, "checkout", "-b", "feature")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
	runGit(t, dir, "add", "feature.txt")
	runGit(t, dir, "commit", "-m", "feature")
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	selector := plan.NewSelector(filepath.Join(dir, "docs", "plans"), testColors())

	t.Run("non-review mode preserves startup", func(t *testing.T) {
		original := reviewStartup{planFile: "existing.md"}
		got, startupErr := completeReviewStartup(t.Context(), opts{}, &config.Config{},
			processor.ModeFull, "master", gitSvc, selector, &cleanupHolder{}, io.Discard, original)
		require.NoError(t, startupErr)
		assert.Equal(t, original.planFile, got.planFile)
	})

	t.Run("missing plan fails before dependencies", func(t *testing.T) {
		got, startupErr := completeReviewStartup(t.Context(), opts{PlanFile: filepath.Join(dir, "missing.md")},
			&config.Config{ClaudeCommand: "missing-loopai-claude-command"}, processor.ModeReview,
			"master", gitSvc, selector, &cleanupHolder{}, io.Discard, reviewStartup{})
		require.ErrorContains(t, startupErr, "select plan")
		assert.Empty(t, got.planFile)
	})

	t.Run("missing dependency fails after non-empty range", func(t *testing.T) {
		got, startupErr := completeReviewStartup(t.Context(), opts{},
			&config.Config{ClaudeCommand: "missing-loopai-claude-command"}, processor.ModeReview,
			"master", gitSvc, selector, &cleanupHolder{}, io.Discard, reviewStartup{})
		require.ErrorContains(t, startupErr, "install Claude Code")
		assert.Nil(t, got.setupTitles)
	})

	t.Run("successful review starts reporter", func(t *testing.T) {
		fakeClaude := filepath.Join(t.TempDir(), "claude-ok")
		writeExecutable(t, fakeClaude, "#!/bin/sh\nexit 0\n")
		planPath := filepath.Join(dir, "review.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Review\n"), 0o600))

		originalNewOrcaReporter := newOrcaReporter
		t.Cleanup(func() { newOrcaReporter = originalNewOrcaReporter })
		var titleOut bytes.Buffer
		newOrcaReporter = func(enabled bool, planFile, executor string) *orca.Reporter {
			return orca.NewWithOutput(enabled, planFile, executor, &titleOut, func() bool { return true })
		}

		got, startupErr := completeReviewStartup(t.Context(), opts{PlanFile: planPath},
			&config.Config{ClaudeCommand: fakeClaude, Orca: true}, processor.ModeReview,
			"master", gitSvc, selector, &cleanupHolder{}, io.Discard, reviewStartup{})
		require.NoError(t, startupErr)
		t.Cleanup(got.setupTitles.Stop)
		assert.Equal(t, planPath, got.planFile)
		assert.NotNil(t, got.setupTitles)
		assert.Contains(t, titleOut.String(), "loopai · review · claude")

		setSelectorInputWait(selector, nil)
		setSelectorInputWait(selector, got.setupTitles)
	})

	t.Run("automatic reviewer warning uses supplied writer", func(t *testing.T) {
		fakeClaude := filepath.Join(t.TempDir(), "claude-ok")
		writeExecutable(t, fakeClaude, "#!/bin/sh\nexit 0\n")
		var warnings bytes.Buffer

		got, startupErr := completeReviewStartup(t.Context(), opts{}, &config.Config{
			ClaudeCommand: fakeClaude,
			CodexCommand:  filepath.Join(t.TempDir(), "missing-codex"),
		}, processor.ModeReview, "master", gitSvc, selector, &cleanupHolder{}, &warnings,
			reviewStartup{externalReview: externalReviewSelection{
				Reviewers:    []resolvedReviewer{{Provider: config.ExternalReviewToolCodex}},
				AutoSelected: true,
			}})
		require.NoError(t, startupErr)
		t.Cleanup(got.setupTitles.Stop)
		assert.True(t, got.externalReview.DisabledByMissing)
		assert.Contains(t, warnings.String(), "automatically selected external reviewer unavailable")
	})
}

func TestCheckReviewDiffRange(t *testing.T) {
	newService := func(t *testing.T, dir string) *git.Service {
		t.Helper()
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		return gitSvc
	}
	commitFeature := func(t *testing.T, dir string) {
		t.Helper()
		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "feature")
	}

	t.Run("review on feature ahead of base passes", func(t *testing.T) {
		dir := setupTestRepo(t)
		commitFeature(t, dir)
		assert.NoError(t, checkReviewDiffRange(t.Context(), newService(t, dir), processor.ModeReview, "master"))
	})

	t.Run("review on base fails with useful message", func(t *testing.T) {
		dir := setupTestRepo(t)
		err := checkReviewDiffRange(t.Context(), newService(t, dir), processor.ModeReview, "master")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nothing to review")
		assert.Contains(t, err.Error(), `base "master"`)
		assert.Contains(t, err.Error(), "HEAD (master)")
	})

	t.Run("codex only on merged feature fails", func(t *testing.T) {
		dir := setupTestRepo(t)
		commitFeature(t, dir)
		runGit(t, dir, "checkout", "master")
		runGit(t, dir, "merge", "--ff-only", "feature")
		runGit(t, dir, "checkout", "feature")
		err := checkReviewDiffRange(t.Context(), newService(t, dir), processor.ModeCodexOnly, "master")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nothing to review")
		assert.Contains(t, err.Error(), "HEAD (feature)")
	})

	t.Run("unknown base reports preflight lookup failure", func(t *testing.T) {
		dir := setupTestRepo(t)
		err := checkReviewDiffRange(t.Context(), newService(t, dir), processor.ModeReview, "missing")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "review preflight")
		assert.Contains(t, err.Error(), "base ref not found")
	})

	for _, mode := range []processor.Mode{processor.ModeFull, processor.ModeTasksOnly, processor.ModePlan} {
		t.Run("non-review mode "+string(mode)+" passes", func(t *testing.T) {
			dir := setupTestRepo(t)
			assert.NoError(t, checkReviewDiffRange(t.Context(), newService(t, dir), mode, "master"))
		})
	}

	t.Run("detached head uses short hash", func(t *testing.T) {
		dir := setupTestRepo(t)
		hash := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		runGit(t, dir, "checkout", "--detach", hash)
		err := checkReviewDiffRange(t.Context(), newService(t, dir), processor.ModeReview, "master")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "HEAD ("+hash[:7]+")")
	})
}

func TestSelectAndExecutePlanRejectsEmptyReviewBeforeProgressSetup(t *testing.T) {
	dir := setupTestRepo(t)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	selector := plan.NewSelector(filepath.Join(dir, "docs", "plans"), testColors())
	req := executePlanRequest{
		Mode: processor.ModeReview, GitSvc: gitSvc, Config: &config.Config{}, Colors: testColors(),
		BaseRef: "master", OrcaStop: &cleanupHolder{},
	}

	err = selectAndExecutePlan(t.Context(), opts{Review: true}, req, selector)
	require.ErrorContains(t, err, "nothing to review")
	assert.NoDirExists(t, filepath.Join(dir, ".loopai", "progress"))
}

func TestIsWatchOnlyMode(t *testing.T) {
	tests := []struct {
		name            string
		opts            opts
		configWatchDirs []string
		expected        bool
	}{
		{name: "serve_with_watch_and_no_plan", opts: opts{Serve: true, Watch: []string{"/tmp"}}, configWatchDirs: nil, expected: true},
		{name: "serve_with_config_watch_and_no_plan", opts: opts{Serve: true}, configWatchDirs: []string{"/home"}, expected: true},
		{name: "serve_without_watch", opts: opts{Serve: true}, configWatchDirs: nil, expected: false},
		{name: "no_serve_with_watch", opts: opts{Watch: []string{"/tmp"}}, configWatchDirs: nil, expected: false},
		{name: "serve_with_plan_file", opts: opts{Serve: true, Watch: []string{"/tmp"}, PlanFile: "plan.md"}, configWatchDirs: nil, expected: false},
		{name: "serve_with_plan_description", opts: opts{Serve: true, Watch: []string{"/tmp"}, PlanDescription: "add feature"}, configWatchDirs: nil, expected: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := isWatchOnlyMode(tc.opts, tc.configWatchDirs)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestPlanFlagConflict(t *testing.T) {
	t.Run("returns_error_when_plan_and_planfile_both_set", func(t *testing.T) {
		o := opts{
			PlanDescription: "add caching",
			PlanFile:        "docs/plans/some-plan.md",
		}
		err := run(t.Context(), o)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--plan flag conflicts")
	})

	t.Run("no_error_when_only_plan_flag_set", func(t *testing.T) {
		// this test will fail at a later point (missing git repo etc), but not at validation
		o := opts{PlanDescription: "add caching", ConfigDir: t.TempDir()}
		err := run(t.Context(), o)
		// should fail at git repo check, not at validation
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "--plan flag conflicts")
	})

	t.Run("no_error_when_only_planfile_set", func(t *testing.T) {
		// this test will fail at a later point (file not found etc), but not at validation
		o := opts{PlanFile: "nonexistent-plan.md", ConfigDir: t.TempDir()}
		err := run(t.Context(), o)
		// should fail at git repo check, not at validation
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "--plan flag conflicts")
	})
}

func TestPlanModeIntegration(t *testing.T) {
	t.Run("plan_mode_requires_git_repo", func(t *testing.T) {
		// skip if configured claude command is not installed
		skipIfClaudeNotAvailable(t)

		// run from a non-git directory
		tmpDir := t.TempDir()
		origDir, err := os.Getwd()
		require.NoError(t, err)
		err = os.Chdir(tmpDir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		o := opts{PlanDescription: "add caching feature", ConfigDir: t.TempDir()}
		err = run(t.Context(), o)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no .git directory")
	})

	t.Run("plan_mode_runs_from_git_repo", func(t *testing.T) {
		// create a test git repo
		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		err = os.Chdir(dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		// run in plan mode - will fail at claude execution but should pass validation and setup
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // cancel immediately to stop execution

		o := opts{PlanDescription: "add caching feature", MaxIterations: 1, ConfigDir: t.TempDir()}
		err = run(ctx, o)

		// should fail with context canceled, not validation errors
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "--plan flag conflicts")
		assert.NotContains(t, err.Error(), "no .git directory")
	})

	t.Run("plan_mode_clears_setup_before_execution", func(t *testing.T) {
		// skip if configured claude command is not installed
		skipIfClaudeNotAvailable(t)

		// run() checks the context after flag validation, config load, external review
		// resolution and dependency checks, so a pre-canceled context stops exactly there.
		// reaching that point is what proves plan mode got through setup — the plan creation
		// loop itself is covered by the runner tests, it is never entered with a dead context
		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		err = os.Chdir(dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		// create docs/plans directory to avoid config loading errors
		require.NoError(t, os.MkdirAll("docs/plans", 0o750))

		// run with immediate cancel - should fail at executor, not validation
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		o := opts{PlanDescription: "test plan description", MaxIterations: 1, ConfigDir: t.TempDir()}
		err = run(ctx, o)

		// error must be the cancellation, not a config or validation failure
		require.Error(t, err)
		assert.Contains(t, err.Error(), "context canceled")
		assert.NotContains(t, err.Error(), "--plan flag conflicts")
		assert.NotContains(t, err.Error(), "load config")
		assert.NotContains(t, err.Error(), "no .git directory")
	})
}

func TestAutoPlanModeDetection(t *testing.T) {
	t.Run("feature_branch_with_no_plans_still_errors", func(t *testing.T) {
		// skip if configured claude command is not installed
		skipIfClaudeNotAvailable(t)

		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		err = os.Chdir(dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		// create empty plans dir
		require.NoError(t, os.MkdirAll("docs/plans", 0o750))

		// create and switch to a feature branch
		gitSvc, err := git.NewService(".", testColors().Info())
		require.NoError(t, err)
		require.NoError(t, gitSvc.CreateBranch("feature-test"))

		// run without arguments - should error because we're on feature branch
		o := opts{MaxIterations: 1, ConfigDir: t.TempDir()}
		err = run(t.Context(), o)
		require.Error(t, err)
		// should still get the no plans found error, not auto-plan-mode
		assert.ErrorIs(t, err, plan.ErrNoPlansFound, "should return ErrNoPlansFound on feature branch")
	})

	t.Run("review_mode_skips_auto_plan_mode", func(t *testing.T) {
		// skip if configured claude command is not installed
		skipIfClaudeNotAvailable(t)

		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		err = os.Chdir(dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		// create empty plans dir
		require.NoError(t, os.MkdirAll("docs/plans", 0o750))

		// run in review mode with canceled context - should not trigger auto-plan-mode
		// plan is optional in review mode, so it proceeds (then fails on canceled context)
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // cancel immediately to avoid actual execution

		o := opts{Review: true, MaxIterations: 1, ConfigDir: t.TempDir()}
		err = run(ctx, o)
		// error should be from context cancellation or runner, not "no plans found"
		// this verifies auto-plan-mode is skipped for --review flag
		require.Error(t, err)
		assert.NotErrorIs(t, err, plan.ErrNoPlansFound, "review mode should skip auto-plan-mode")
	})

	t.Run("external_only_mode_skips_auto_plan_mode", func(t *testing.T) {
		// skip if configured claude command is not installed
		skipIfClaudeNotAvailable(t)

		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		err = os.Chdir(dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		// create empty plans dir
		require.NoError(t, os.MkdirAll("docs/plans", 0o750))

		// run in external-only mode with canceled context - should not trigger auto-plan-mode
		// plan is optional in external-only mode, so it proceeds (then fails on canceled context)
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // cancel immediately to avoid actual execution

		o := opts{ExternalOnly: true, MaxIterations: 1, ConfigDir: t.TempDir()}
		err = run(ctx, o)
		// error should be from context cancellation or runner, not "no plans found"
		// this verifies auto-plan-mode is skipped for --external-only flag
		require.Error(t, err)
		assert.NotErrorIs(t, err, plan.ErrNoPlansFound, "external-only mode should skip auto-plan-mode")
	})
}

func TestTryAutoPlanMode(t *testing.T) {
	newReq := func(t *testing.T, branch string) (executePlanRequest, *plan.Selector) {
		t.Helper()
		dir := setupTestRepo(t)
		gitSvc, err := git.NewService(dir, testColors().Info())
		require.NoError(t, err)
		if branch != "master" {
			require.NoError(t, gitSvc.CreateBranch(branch))
		}
		selector := plan.NewSelector(filepath.Join(dir, "docs", "plans"), testColors())
		req := executePlanRequest{GitSvc: gitSvc, DefaultBranch: "master", Colors: testColors()}
		return req, selector
	}

	t.Run("non_default_branch_refuses_with_reason", func(t *testing.T) {
		req, selector := newReq(t, "feature-x")
		handled, err := tryAutoPlanMode(t.Context(), plan.ErrNoPlansFound, opts{}, req, selector)
		assert.True(t, handled, "missing-plans error on feature branch is handled")
		require.Error(t, err)
		require.ErrorIs(t, err, plan.ErrNoPlansFound, "wrapped sentinel preserved for callers")
		assert.Contains(t, err.Error(), "default branch")
		assert.Contains(t, err.Error(), "feature-x")
		assert.Contains(t, err.Error(), "--plan")
	})

	t.Run("origin_prefixed_default_branch_is_normalized_for_display", func(t *testing.T) {
		req, selector := newReq(t, "master")
		req.DefaultBranch = "origin/main"
		handled, err := tryAutoPlanMode(t.Context(), plan.ErrNoPlansFound, opts{}, req, selector)
		assert.True(t, handled)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `"main"`, "origin/ prefix stripped for display")
		assert.NotContains(t, err.Error(), "origin/main", "raw remote-tracking ref not shown to user")
	})

	t.Run("tasks_only_mode_refuses_with_reason", func(t *testing.T) {
		req, selector := newReq(t, "master")
		handled, err := tryAutoPlanMode(t.Context(), plan.ErrNoPlansFound, opts{TasksOnly: true}, req, selector)
		assert.True(t, handled)
		require.Error(t, err)
		require.ErrorIs(t, err, plan.ErrNoPlansFound)
		assert.Contains(t, err.Error(), "not available in this mode")
	})

	t.Run("missing_plan_provider_binary_refuses_before_prompting", func(t *testing.T) {
		req, selector := newReq(t, "master")
		// full mode checked the claude task and review binaries only; plan_model names codex
		req.Config = &config.Config{ClaudeCommand: "sh", CodexCommand: "/nonexistent/codex",
			PlanProvider: config.ExecutorCodex, TaskProvider: config.ExternalReviewToolClaude,
			ReviewProvider: config.ExternalReviewToolClaude}
		handled, err := tryAutoPlanMode(t.Context(), plan.ErrNoPlansFound, opts{}, req, selector)
		assert.True(t, handled)
		require.ErrorContains(t, err, "cannot offer interactive plan creation: /nonexistent/codex not found in PATH")
	})

	t.Run("unrelated_error_is_not_handled", func(t *testing.T) {
		req, selector := newReq(t, "master")
		handled, err := tryAutoPlanMode(t.Context(), errors.New("fzf not found"), opts{}, req, selector)
		assert.False(t, handled, "non-missing-plans error propagates to caller untouched")
		require.NoError(t, err)
	})

	t.Run("description_prompt_reports_input_wait", func(t *testing.T) {
		req, selector := newReq(t, "master")
		var titleOut bytes.Buffer
		req.SetupTitles = orca.NewWithOutput(true, "", config.ExecutorClaude, &titleOut, func() bool { return true })
		req.SetupTitles.OnPhase("", status.PhaseTask)
		titleOut.Reset()

		oldStdin := os.Stdin
		stdin, inputWriter, pipeErr := os.Pipe()
		require.NoError(t, pipeErr)
		_, writeErr := inputWriter.WriteString("\n")
		require.NoError(t, writeErr)
		require.NoError(t, inputWriter.Close())
		os.Stdin = stdin
		t.Cleanup(func() {
			os.Stdin = oldStdin
			_ = stdin.Close()
		})

		handled, err := tryAutoPlanMode(t.Context(), plan.ErrNoPlansFound, opts{}, req, selector)
		assert.True(t, handled)
		require.NoError(t, err)
		assert.Equal(t, "\x1b]0;loopai · waiting for input · claude\a"+
			"\x1b]0;◐ loopai · task · claude\a", titleOut.String())
	})
}

func TestCheckClaudeDep(t *testing.T) {
	t.Run("uses_configured_command", func(t *testing.T) {
		cfg := &config.Config{ClaudeCommand: "nonexistent-command-12345"}
		err := checkClaudeDep(cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nonexistent-command-12345")
	})

	t.Run("falls_back_to_claude_when_empty", func(t *testing.T) {
		// force PATH lookup to fail deterministically so the assertion runs on dev machines too
		t.Setenv("PATH", "")
		cfg := &config.Config{ClaudeCommand: ""}
		err := checkClaudeDep(cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "claude")
	})
}

func TestCheckCodexDep(t *testing.T) {
	t.Run("uses_configured_command", func(t *testing.T) {
		cfg := &config.Config{CodexCommand: "nonexistent-codex-12345"}
		err := checkCodexDep(cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nonexistent-codex-12345")
		assert.Contains(t, err.Error(), "not found in PATH")
	})

	t.Run("falls_back_to_codex_when_empty", func(t *testing.T) {
		// force PATH lookup to fail deterministically so the assertion runs on dev machines too
		t.Setenv("PATH", "")
		cfg := &config.Config{CodexCommand: ""}
		err := checkCodexDep(cfg)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "codex")
	})
}

func TestCreateRunner(t *testing.T) {
	t.Run("creates_runner_without_panic", func(t *testing.T) {
		tmpDir := t.TempDir()
		oldWd, wdErr := os.Getwd()
		require.NoError(t, wdErr)
		require.NoError(t, os.Chdir(tmpDir))
		t.Cleanup(func() { _ = os.Chdir(oldWd) })

		cfg := &config.Config{IterationDelayMs: 5000, TaskRetryCount: 3, CodexEnabled: false}
		o := opts{MaxIterations: 100, Debug: true, NoColor: true}

		colors := testColors()
		holder := &status.PhaseHolder{}
		log, err := progress.NewLogger(progress.Config{PlanFile: "", Mode: "full", Branch: "test", NoColor: true}, colors, holder)
		require.NoError(t, err)
		defer log.Close()

		req := executePlanRequest{PlanFile: "/path/to/plan.md", Mode: processor.ModeFull, Config: cfg, DefaultBranch: "master"}
		runner := createRunner(req, o, log, holder, nil)
		assert.NotNil(t, runner)
	})

	t.Run("codex_only_mode_creates_runner_without_panic", func(t *testing.T) {
		tmpDir := t.TempDir()
		oldWd, wdErr := os.Getwd()
		require.NoError(t, wdErr)
		require.NoError(t, os.Chdir(tmpDir))
		t.Cleanup(func() { _ = os.Chdir(oldWd) })

		cfg := &config.Config{CodexEnabled: false} // explicitly disabled in config
		o := opts{MaxIterations: 50}

		colors := testColors()
		holder := &status.PhaseHolder{}
		log, err := progress.NewLogger(progress.Config{PlanFile: "", Mode: "codex", Branch: "test", NoColor: true}, colors, holder)
		require.NoError(t, err)
		defer log.Close()

		// tests that codex-only mode code path runs without panic
		req := executePlanRequest{Mode: processor.ModeCodexOnly, Config: cfg, DefaultBranch: "main"}
		runner := createRunner(req, o, log, holder, nil)
		assert.NotNil(t, runner)
	})

	t.Run("max_external_iterations_cli_overrides_config", func(t *testing.T) {
		tmpDir := t.TempDir()
		oldWd, wdErr := os.Getwd()
		require.NoError(t, wdErr)
		require.NoError(t, os.Chdir(tmpDir))
		t.Cleanup(func() { _ = os.Chdir(oldWd) })

		cfg := &config.Config{MaxExternalIterations: 10}       // config says 10
		o := opts{MaxIterations: 50, MaxExternalIterations: 5} // CLI says 5

		colors := testColors()
		holder := &status.PhaseHolder{}
		log, err := progress.NewLogger(progress.Config{Mode: "full", Branch: "test", NoColor: true}, colors, holder)
		require.NoError(t, err)
		defer log.Close()

		// verify the resolution logic: CLI=5 should win over config=10
		// the resolve logic: maxExtIter = config(10), then CLI > 0 so maxExtIter = 5
		req := executePlanRequest{Mode: processor.ModeFull, Config: cfg, DefaultBranch: "main"}
		runner := createRunner(req, o, log, holder, nil)
		assert.NotNil(t, runner)
		// can't inspect Runner.cfg directly, but the wiring code is exercised
		// behavioral verification is in runner_test.go (TestRunner_MaxExternalIterations_ExplicitLimit)
	})

	t.Run("review_patience_cli_overrides_config", func(t *testing.T) {
		tmpDir := t.TempDir()
		oldWd, wdErr := os.Getwd()
		require.NoError(t, wdErr)
		require.NoError(t, os.Chdir(tmpDir))
		t.Cleanup(func() { _ = os.Chdir(oldWd) })

		cfg := &config.Config{ReviewPatience: 5}        // config says 5
		o := opts{MaxIterations: 50, ReviewPatience: 3} // CLI says 3

		colors := testColors()
		holder := &status.PhaseHolder{}
		log, err := progress.NewLogger(progress.Config{Mode: "full", Branch: "test", NoColor: true}, colors, holder)
		require.NoError(t, err)
		defer log.Close()

		// verify the resolution logic: CLI=3 should win over config=5
		req := executePlanRequest{Mode: processor.ModeFull, Config: cfg, DefaultBranch: "main"}
		runner := createRunner(req, o, log, holder, nil)
		assert.NotNil(t, runner)
		// behavioral verification is in runner_test.go
	})
}

func TestResolveDefaultBranch(t *testing.T) {
	tests := []struct {
		name         string
		cliRef       string
		configBranch string
		autoDetect   string
		expected     string
	}{
		{name: "cli_flag_wins", cliRef: "abc1234", configBranch: "develop", autoDetect: "main", expected: "abc1234"},
		{name: "config_when_no_flag", cliRef: "", configBranch: "develop", autoDetect: "main", expected: "develop"},
		{name: "auto_detect_when_nothing_set", cliRef: "", configBranch: "", autoDetect: "main", expected: "main"},
		{name: "cli_flag_commit_hash", cliRef: "deadbeef", configBranch: "", autoDetect: "master", expected: "deadbeef"},
		{name: "all_empty", cliRef: "", configBranch: "", autoDetect: "", expected: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := resolveDefaultBranch(tc.cliRef, tc.configBranch, tc.autoDetect)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestResolveBranchBase(t *testing.T) {
	tests := []struct {
		name          string
		cliRef        string
		cliRefBranch  string
		defaultBranch string
		currentBranch string
		expected      string
		expectedErr   string
	}{
		{
			name: "no_cli_ref_keeps_default", cliRef: "", defaultBranch: "main", currentBranch: "main",
			expected: "main",
		},
		{
			name: "branch_ref_becomes_base_when_checked_out", cliRef: "release/13.0.0", cliRefBranch: "release/13.0.0",
			defaultBranch: "main", currentBranch: "release/13.0.0", expected: "release/13.0.0",
		},
		{
			name: "remote_tracking_ref_resolves_to_local_branch", cliRef: "origin/main", cliRefBranch: "main",
			defaultBranch: "main", currentBranch: "main", expected: "main",
		},
		{
			name: "branch_ref_from_another_feature_branch_is_kept", cliRef: "release/13.0.0", cliRefBranch: "release/13.0.0",
			defaultBranch: "main", currentBranch: "some-feature", expected: "release/13.0.0",
		},
		{
			name: "branch_ref_from_the_default_branch_fails", cliRef: "release/13.0.0", cliRefBranch: "release/13.0.0",
			defaultBranch: "main", currentBranch: "main",
			expectedErr: `--base-ref "release/13.0.0" names a branch but the checkout is on "main"`,
		},
		{
			name: "branch_ref_from_the_remote_form_of_the_default_branch_fails", cliRef: "release/13.0.0",
			cliRefBranch: "release/13.0.0", defaultBranch: "origin/main", currentBranch: "main",
			expectedErr: `run "git checkout release/13.0.0"`,
		},
		{
			name: "commit_hash_keeps_default_outside_worktree_mode", cliRef: "abc1234", defaultBranch: "main",
			currentBranch: "main", expected: "main",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result, err := resolveBranchBase(tc.cliRef, tc.cliRefBranch, tc.defaultBranch, tc.currentBranch)
			if tc.expectedErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.expectedErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestResolveBaseRefs(t *testing.T) {
	t.Run("branch_base_ref_is_diff_only_in_worktree_mode", func(t *testing.T) {
		dir := setupTestRepo(t)
		runGit(t, dir, "checkout", "-b", "release/13.0.0")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		branchBase, diffBase, err := resolveBaseRefs(gitSvc, "release/13.0.0", "", true, true)
		require.NoError(t, err)
		assert.Equal(t, "master", branchBase, "worktree creation ignores the resolved branch base and uses current HEAD")
		assert.Equal(t, "release/13.0.0", diffBase, "review diffs honor the requested base")
	})

	t.Run("branch_base_ref_rejected_from_the_default_branch", func(t *testing.T) {
		dir := setupTestRepo(t)
		runGit(t, dir, "branch", "release/13.0.0")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		// on master with a release base: honoring it would make CreateBranchForPlan read the
		// mismatch as "already on a feature branch" and leave the run committing onto master
		_, _, err = resolveBaseRefs(gitSvc, "release/13.0.0", "", true, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `run "git checkout release/13.0.0"`)
	})

	t.Run("branch_base_ref_ignored_by_modes_that_create_no_branch", func(t *testing.T) {
		dir := setupTestRepo(t)
		runGit(t, dir, "branch", "release/13.0.0")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		// review modes never create a branch, so --base-ref is a pure diff base there
		branchBase, diffBase, err := resolveBaseRefs(gitSvc, "release/13.0.0", "", false, false)
		require.NoError(t, err)
		assert.Equal(t, "master", branchBase)
		assert.Equal(t, "release/13.0.0", diffBase)
	})

	t.Run("remote_tracking_base_ref_accepted_in_worktree_mode", func(t *testing.T) {
		dir := setupTestRepo(t)
		runGit(t, dir, "remote", "add", "origin", dir)
		runGit(t, dir, "update-ref", "refs/remotes/origin/master", "HEAD")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		branchBase, diffBase, err := resolveBaseRefs(gitSvc, "origin/master", "", true, true)
		require.NoError(t, err)
		assert.Equal(t, "master", branchBase, "worktree creation keeps the default branch metadata")
		assert.Equal(t, "origin/master", diffBase, "diffs keep the requested revision as written")
	})

	t.Run("commit_hash_base_ref_is_diff_only_in_worktree_mode", func(t *testing.T) {
		dir := setupTestRepo(t)
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		hash, err := gitSvc.HeadHash()
		require.NoError(t, err)

		branchBase, diffBase, err := resolveBaseRefs(gitSvc, hash, "", true, true)
		require.NoError(t, err)
		assert.Equal(t, "master", branchBase)
		assert.Equal(t, hash, diffBase)
	})

	t.Run("commit_hash_base_ref_kept_for_diffs_without_worktree", func(t *testing.T) {
		dir := setupTestRepo(t)
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		hash, err := gitSvc.HeadHash()
		require.NoError(t, err)

		branchBase, diffBase, err := resolveBaseRefs(gitSvc, hash, "", true, false)
		require.NoError(t, err)
		assert.Equal(t, "master", branchBase, "a hash cannot be a branch base, auto-detected default stays")
		assert.Equal(t, hash, diffBase, "diffs still honor the requested revision")
	})

	t.Run("config_branch_used_when_no_cli_ref", func(t *testing.T) {
		dir := setupTestRepo(t)
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		branchBase, diffBase, err := resolveBaseRefs(gitSvc, "", "develop", true, true)
		require.NoError(t, err)
		assert.Equal(t, "develop", branchBase)
		assert.Equal(t, "develop", diffBase)
	})
}

func TestLocalBranchRef(t *testing.T) {
	dir := setupTestRepo(t)
	runGit(t, dir, "branch", "release/13.0.0")
	runGit(t, dir, "remote", "add", "origin", dir)
	runGit(t, dir, "update-ref", "refs/remotes/origin/master", "HEAD")

	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)

	hash, err := gitSvc.HeadHash()
	require.NoError(t, err)

	tests := []struct {
		name     string
		ref      string
		expected string
	}{
		{name: "local branch", ref: "release/13.0.0", expected: "release/13.0.0"},
		{name: "remote tracking form", ref: "origin/master", expected: "master"},
		{name: "remote tracking form without a local branch", ref: "origin/nope", expected: ""},
		{name: "commit hash", ref: hash, expected: ""},
		{name: "empty ref", ref: "", expected: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, localBranchRef(gitSvc, tc.ref))
		})
	}
}

func TestResolveFinalize(t *testing.T) {
	dir := setupTestRepo(t)
	runGit(t, dir, "branch", "release")
	runGit(t, dir, "remote", "add", "origin", dir)
	runGit(t, dir, "update-ref", "refs/remotes/origin/master", "HEAD")
	runGit(t, dir, "update-ref", "refs/remotes/origin/release-remote", "HEAD")
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	hash, err := gitSvc.HeadHash()
	require.NoError(t, err)

	tests := []struct {
		name         string
		finalize     string
		configBase   string
		baseRef      string
		mode         processor.Mode
		chainNotLast bool
		wantEnabled  bool
		wantBase     string
	}{
		{name: "unset is none", finalize: "", baseRef: "master"},
		{name: "none", finalize: config.FinalizeNone, baseRef: "master"},
		{name: "sync uses the local base-ref branch", finalize: config.FinalizeSync, baseRef: "release",
			wantEnabled: true, wantBase: "release"},
		{name: "remote-tracking base-ref resolves to its local branch", finalize: config.FinalizePR,
			baseRef: "origin/master", wantEnabled: true, wantBase: "master"},
		{name: "remote-only base-ref is not replaced by the default branch", finalize: config.FinalizeSync,
			baseRef: "origin/release-remote", wantEnabled: true, wantBase: "release-remote"},
		{name: "commit base-ref falls back to the default branch", finalize: config.FinalizeMerge, baseRef: hash,
			wantEnabled: true, wantBase: "master"},
		{name: "commit base-ref falls back to the configured default branch", finalize: config.FinalizeSync,
			configBase: "origin/trunk", baseRef: hash, wantEnabled: true, wantBase: "trunk"},
		{name: "non-last chain member skips", finalize: config.FinalizeSync, baseRef: "master", chainNotLast: true},
		{name: "tasks-only skips", finalize: config.FinalizeSync, baseRef: "master", mode: processor.ModeTasksOnly},
		{name: "review mode syncs", finalize: config.FinalizePR, baseRef: "master", mode: processor.ModeReview,
			wantEnabled: true, wantBase: "master"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mode := tc.mode
			if mode == "" {
				mode = processor.ModeFull
			}
			req := executePlanRequest{
				Mode: mode, GitSvc: gitSvc, BaseRef: tc.baseRef, ChainNotLast: tc.chainNotLast,
				Config: &config.Config{Finalize: tc.finalize, DefaultBranch: tc.configBase},
			}
			enabled, base := resolveFinalize(req)
			assert.Equal(t, tc.wantEnabled, enabled)
			assert.Equal(t, tc.wantBase, base)
		})
	}

	t.Run("without a git service the base stays unknown", func(t *testing.T) {
		enabled, base := resolveFinalize(executePlanRequest{
			Mode: processor.ModeFull, BaseRef: "origin/main", Config: &config.Config{Finalize: config.FinalizeSync},
		})
		assert.True(t, enabled)
		assert.Empty(t, base)
	})
}

func TestForceExitCleanup(t *testing.T) {
	t.Run("waits for every holder", func(t *testing.T) {
		var restored, first, second atomic.Bool
		fast, slow := &cleanupHolder{}, &cleanupHolder{}
		fast.set(func() { first.Store(true) })
		// the sidebar reset shells out to cmux, so it is slower than an unset worktree holder;
		// a fire-and-forget goroutine here would lose the race against os.Exit
		slow.set(func() {
			time.Sleep(50 * time.Millisecond)
			second.Store(true)
		})

		forceExitCleanup(func() { restored.Store(true) }, fast, slow)()

		assert.True(t, restored.Load(), "the terminal must be restored")
		assert.True(t, first.Load())
		assert.True(t, second.Load(), "cleanup must not return before a slow holder finished")
	})

	t.Run("unset holders are skipped", func(t *testing.T) {
		assert.NotPanics(t, forceExitCleanup(func() {}, &cleanupHolder{}, &cleanupHolder{}))
	})
}

func TestResolveMaxIterations(t *testing.T) {
	tests := []struct {
		name     string
		cliValue int
		cfg      *config.Config
		expected int
	}{
		{name: "cli_explicitly_set", cliValue: 25, cfg: &config.Config{MaxIterations: 100, MaxIterationsSet: true}, expected: 25},
		{name: "cli_explicitly_50", cliValue: 50, cfg: &config.Config{MaxIterations: 30, MaxIterationsSet: true}, expected: 50},
		{name: "config_when_cli_not_set", cliValue: 0, cfg: &config.Config{MaxIterations: 100, MaxIterationsSet: true}, expected: 100},
		{name: "default_when_nothing_set", cliValue: 0, cfg: &config.Config{}, expected: 50},
		{name: "cli_value_no_config", cliValue: 10, cfg: &config.Config{}, expected: 10},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := resolveMaxIterations(tc.cliValue, tc.cfg)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestFinalizeFlags(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		cfg     config.Config
		want    string
		wantSet bool
	}{
		{name: "absent flags keep config", cfg: config.Config{Finalize: config.FinalizePR, FinalizeSet: true},
			want: config.FinalizePR, wantSet: true},
		{name: "absent flags keep embedded default", cfg: config.Config{Finalize: config.FinalizeNone},
			want: config.FinalizeNone},
		{name: "finalize overrides config", args: []string{"--finalize=merge"},
			cfg: config.Config{Finalize: config.FinalizeSync, FinalizeSet: true}, want: config.FinalizeMerge, wantSet: true},
		{name: "detached finalize value", args: []string{"--finalize", "sync"},
			cfg: config.Config{Finalize: config.FinalizeNone}, want: config.FinalizeSync, wantSet: true},
		{name: "finalize none disables config", args: []string{"--finalize=none"},
			cfg: config.Config{Finalize: config.FinalizeMerge, FinalizeSet: true}, want: config.FinalizeNone, wantSet: true},
		{name: "skip-finalize disables config", args: []string{"--skip-finalize"},
			cfg: config.Config{Finalize: config.FinalizeMerge, FinalizeSet: true}, want: config.FinalizeNone, wantSet: true},
		{name: "skip-finalize wins over finalize", args: []string{"--finalize=pr", "--skip-finalize"},
			cfg: config.Config{Finalize: config.FinalizeNone}, want: config.FinalizeNone, wantSet: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			o := parseTestOpts(t, tc.args...)
			require.NoError(t, applyCLIOverrides(o, &cfg))
			assert.Equal(t, tc.want, cfg.Finalize)
			assert.Equal(t, tc.wantSet, cfg.FinalizeSet)
			assert.Equal(t, len(tc.args) > 0, hasExecutionMode(o), "finalize flags select execution mode")
		})
	}

	t.Run("invalid finalize value is rejected by the parser", func(t *testing.T) {
		var o opts
		parser := flags.NewParser(&o, flags.Default&^flags.PrintErrors)
		_, err := parser.ParseArgs([]string{"--finalize=true"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "none")
		assert.Contains(t, err.Error(), "merge")
	})
}

func TestReviewCadenceFlag(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		cfg     config.Config
		want    string
		wantSet bool
	}{
		{name: "absent flag keeps config", cfg: config.Config{ReviewCadence: config.ReviewCadenceTask, ReviewCadenceSet: true},
			want: config.ReviewCadenceTask, wantSet: true},
		{name: "absent flag keeps unset config", cfg: config.Config{}, want: ""},
		{name: "flag overrides config", args: []string{"--review-cadence=end"},
			cfg:  config.Config{ReviewCadence: config.ReviewCadenceTask, ReviewCadenceSet: true},
			want: config.ReviewCadenceEnd, wantSet: true},
		{name: "detached flag value", args: []string{"--review-cadence", "task"},
			cfg: config.Config{}, want: config.ReviewCadenceTask, wantSet: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			o := parseTestOpts(t, tc.args...)
			require.NoError(t, applyCLIOverrides(o, &cfg))
			assert.Equal(t, tc.want, cfg.ReviewCadence)
			assert.Equal(t, tc.wantSet, cfg.ReviewCadenceSet)
			assert.Equal(t, len(tc.args) > 0, hasExecutionMode(o), "the flag selects execution mode")
		})
	}

	t.Run("invalid value is rejected by the parser", func(t *testing.T) {
		var o opts
		parser := flags.NewParser(&o, flags.Default&^flags.PrintErrors)
		_, err := parser.ParseArgs([]string{"--review-cadence=phase"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "end")
		assert.Contains(t, err.Error(), "task")
	})
}

func TestPreserveAnthropicAPIKeyFlag(t *testing.T) {
	t.Run("flag enables when config disabled", func(t *testing.T) {
		cfg := &config.Config{PreserveAnthropicAPIKey: false}
		o := parseTestOpts(t, "--preserve-anthropic-api-key")

		require.NoError(t, applyCLIOverrides(o, cfg))

		assert.True(t, cfg.PreserveAnthropicAPIKey, "CLI flag should enable preserve in config")
	})

	t.Run("absent flag preserves config true", func(t *testing.T) {
		cfg := &config.Config{PreserveAnthropicAPIKey: true}
		o := parseTestOpts(t)

		require.NoError(t, applyCLIOverrides(o, cfg))

		assert.True(t, cfg.PreserveAnthropicAPIKey, "config-set true should be preserved when flag absent")
	})

	t.Run("absent flag preserves config false", func(t *testing.T) {
		cfg := &config.Config{PreserveAnthropicAPIKey: false}
		o := parseTestOpts(t)

		require.NoError(t, applyCLIOverrides(o, cfg))

		assert.False(t, cfg.PreserveAnthropicAPIKey)
	})
}

func TestOrcaFlag(t *testing.T) {
	t.Run("flag enables when config disabled", func(t *testing.T) {
		cfg := &config.Config{}
		o := opts{Orca: true}

		require.NoError(t, applyCLIOverrides(o, cfg))

		assert.True(t, cfg.Orca)
	})

	t.Run("absent flag preserves config true", func(t *testing.T) {
		cfg := &config.Config{Orca: true}
		o := opts{Orca: false}

		require.NoError(t, applyCLIOverrides(o, cfg))

		assert.True(t, cfg.Orca)
	})
}

func TestProviderOverrideFlags(t *testing.T) {
	t.Run("external_reviewers_flag_is_tracked_and_overrides_config", func(t *testing.T) {
		cfg := &config.Config{ExternalReviewers: "claude:sonnet", ExternalReviewersSet: true}
		o := parseTestOpts(t, "--external-reviewers", "codex:gpt-5.6:xhigh,claude:fable:max")

		require.NoError(t, applyCLIOverrides(o, cfg))
		assert.True(t, o.externalReviewersSet)
		assert.Equal(t, "codex:gpt-5.6:xhigh,claude:fable:max", cfg.ExternalReviewers)
		assert.True(t, cfg.ExternalReviewersSet)
	})

	t.Run("claude_command_overrides_config", func(t *testing.T) {
		cfg := &config.Config{ClaudeCommand: "configured-claude"}
		o := parseTestOpts(t, "--claude-command", "/tmp/run-claude")

		require.NoError(t, applyCLIOverrides(o, cfg))

		assert.Equal(t, "/tmp/run-claude", cfg.ClaudeCommand)
	})

	t.Run("claude_args_overrides_config", func(t *testing.T) {
		cfg := &config.Config{ClaudeArgs: "--configured"}
		o := parseTestOpts(t, "--claude-args=--wrapper --stream")

		require.NoError(t, applyCLIOverrides(o, cfg))

		assert.Equal(t, "--wrapper --stream", cfg.ClaudeArgs)
	})

	t.Run("empty_claude_args_clears_config", func(t *testing.T) {
		cfg := &config.Config{ClaudeArgs: "--configured --args"}
		o := parseTestOpts(t, "--claude-args=")

		require.NoError(t, applyCLIOverrides(o, cfg))

		assert.Empty(t, cfg.ClaudeArgs)
		assert.True(t, cfg.ClaudeArgsSet)
	})

	t.Run("codex_args_overrides_config", func(t *testing.T) {
		cfg := &config.Config{CodexArgs: `-c service_tier="flex"`}
		o := parseTestOpts(t, `--codex-args=-c service_tier="default"`)

		require.NoError(t, applyCLIOverrides(o, cfg))

		assert.Equal(t, `-c service_tier="default"`, cfg.CodexArgs)
	})

	t.Run("empty_codex_args_clears_config", func(t *testing.T) {
		cfg := &config.Config{CodexArgs: `-c service_tier="default"`}
		o := parseTestOpts(t, "--codex-args=")

		require.NoError(t, applyCLIOverrides(o, cfg))

		assert.Empty(t, cfg.CodexArgs)
	})

	t.Run("detached_codex_args_value_is_rejected", func(t *testing.T) {
		// realistic values start with "-", which go-flags reads as the next option unless the
		// value is attached with "="; documented examples must use the attached form
		var o opts
		parser := flags.NewParser(&o, flags.Default&^flags.PrintErrors)
		_, err := parser.ParseArgs([]string{"--codex-args", `-c service_tier="default"`})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "expected argument for flag")
	})

	t.Run("absent_codex_args_keeps_config", func(t *testing.T) {
		cfg := &config.Config{CodexArgs: `-c service_tier="default"`}
		o := parseTestOpts(t)

		require.NoError(t, applyCLIOverrides(o, cfg))

		assert.Equal(t, `-c service_tier="default"`, cfg.CodexArgs)
	})

	t.Run("custom_review_script_overrides_config", func(t *testing.T) {
		cfg := &config.Config{CustomReviewScript: "/configured/review.sh"}
		o := parseTestOpts(t, "--custom-review-script", "/tmp/review.sh")

		require.NoError(t, applyCLIOverrides(o, cfg))

		assert.Equal(t, "/tmp/review.sh", cfg.CustomReviewScript)
	})
}

func TestExternalReviewLegacyConfigKeysRejected(t *testing.T) {
	tmp := t.TempDir()
	globalDir := filepath.Join(tmp, "global")
	localDir := filepath.Join(tmp, "project", ".loopai")
	require.NoError(t, os.MkdirAll(globalDir, 0o750))
	require.NoError(t, os.MkdirAll(localDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "config"), []byte("external_reviewers = codex\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(localDir, "config"), []byte(
		"external_review_tool = claude\nexternal_review_model = opus:high\n"), 0o600))
	t.Chdir(filepath.Dir(localDir))

	_, err := config.LoadReadOnly(globalDir)
	require.ErrorContains(t, err, "parse local config")
	require.ErrorContains(t, err, "config key external_review_tool was removed; use external_reviewers")

	require.NoError(t, os.WriteFile(filepath.Join(localDir, "config"), []byte("plans_dir = plans\n"), 0o600))
	_, err = config.LoadReadOnly(globalDir)
	require.NoError(t, err)
}

func TestExternalReviewersEmptyLocalValueDisablesGlobalChain(t *testing.T) {
	tmp := t.TempDir()
	globalDir := filepath.Join(tmp, "global")
	projectDir := filepath.Join(tmp, "project")
	localDir := filepath.Join(projectDir, ".loopai")
	require.NoError(t, os.MkdirAll(globalDir, 0o750))
	require.NoError(t, os.MkdirAll(localDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "config"), []byte("external_reviewers = codex\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(localDir, "config"), []byte("external_reviewers =\n"), 0o600))

	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(projectDir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	cfg, err := config.LoadReadOnly(globalDir)
	require.NoError(t, err)
	assert.True(t, cfg.ExternalReviewersSet)
	assert.Empty(t, cfg.ExternalReviewers)

	selection, err := resolveExternalReviewSelection(cfg, processor.ModeFull)
	require.NoError(t, err)
	assert.True(t, selection.Resolved)
	assert.True(t, selection.Explicit)
	assert.Empty(t, selection.Reviewers)
}

// reviewerChainConfig returns a config whose external_reviewers chain is explicitly set.
func reviewerChainConfig(chain string) config.Config {
	return config.Config{ExternalReviewers: chain, ExternalReviewersSet: true}
}

func TestResolveExternalReviewSelection(t *testing.T) {
	tests := []struct {
		name       string
		cfg        config.Config
		mode       processor.Mode
		wantTool   string
		wantModel  string
		wantEffort string
		wantAuto   bool
		wantMax    bool
		wantErr    string
	}{
		{name: "claude primary auto selects codex with its reviewer default", cfg: config.Config{CodexEnabled: true}, mode: processor.ModeFull, wantTool: "codex", wantModel: "gpt-6.2-astra", wantEffort: "high", wantAuto: true},
		{name: "codex primary auto selects claude dynamic default", cfg: config.Config{TaskProvider: config.ExecutorCodex, ReviewProvider: config.ExecutorCodex, CodexEnabled: true}, mode: processor.ModeFull, wantTool: "claude", wantModel: "opus", wantEffort: "xhigh", wantAuto: true},
		{name: "codex enabled false disables ordinary auto", cfg: config.Config{}, mode: processor.ModeFull, wantTool: "none", wantAuto: true},
		// a run with a task phase picks the automatic reviewer against task_model's provider alone,
		// whatever runs review
		{name: "codex task with claude review auto selects claude", cfg: config.Config{TaskProvider: config.ExecutorCodex,
			ReviewProvider: config.ExecutorClaude, CodexEnabled: true}, mode: processor.ModeFull, wantTool: "claude", wantModel: "opus", wantEffort: "xhigh", wantAuto: true},
		{name: "claude task with codex review auto selects codex", cfg: config.Config{TaskProvider: config.ExecutorClaude,
			ReviewProvider: config.ExecutorCodex, CodexEnabled: true}, mode: processor.ModeFull, wantTool: "codex", wantModel: "gpt-6.2-astra", wantEffort: "high", wantAuto: true},
		// the review-only modes run no task phase, so the reviewer differs from the review provider
		// that evaluates its findings
		{name: "review mode codex task with claude review auto selects codex", cfg: config.Config{TaskProvider: config.ExecutorCodex,
			ReviewProvider: config.ExecutorClaude, CodexEnabled: true}, mode: processor.ModeReview, wantTool: "codex", wantModel: "gpt-6.2-astra", wantEffort: "high", wantAuto: true},
		{name: "external only claude task with codex review auto selects claude", cfg: config.Config{TaskProvider: config.ExecutorClaude,
			ReviewProvider: config.ExecutorCodex}, mode: processor.ModeCodexOnly, wantTool: "claude", wantModel: "opus", wantEffort: "xhigh", wantAuto: true},
		{name: "external only forces auto despite legacy gate", cfg: config.Config{TaskProvider: config.ExecutorCodex, ReviewProvider: config.ExecutorCodex}, mode: processor.ModeCodexOnly, wantTool: "claude", wantModel: "opus", wantEffort: "xhigh", wantAuto: true},
		{name: "explicit chain ignores legacy gate", cfg: reviewerChainConfig("codex:gpt-5.5:xhigh"), mode: processor.ModeFull, wantTool: "codex", wantModel: "gpt-5.5", wantEffort: "xhigh"},
		{name: "tasks only requires no external provider", cfg: reviewerChainConfig("claude:opus:xhigh"), mode: processor.ModeTasksOnly, wantTool: "none"},
		{name: "explicit claude model overrides both defaults", cfg: reviewerChainConfig("claude:sonnet:high"), mode: processor.ModeFull, wantTool: "claude", wantModel: "sonnet", wantEffort: "high"},
		{name: "claude effort-only keeps opus", cfg: reviewerChainConfig("claude::max"), mode: processor.ModeFull, wantTool: "claude", wantModel: "opus", wantEffort: "max"},
		{name: "codex explicit model and effort", cfg: reviewerChainConfig("codex:gpt-5.6:low"), mode: processor.ModeFull, wantTool: "codex", wantModel: "gpt-5.6", wantEffort: "low"},
		{name: "codex max is dropped to the reviewer default with warning signal", cfg: reviewerChainConfig("codex:gpt-5.6:max"), mode: processor.ModeFull, wantTool: "codex", wantModel: "gpt-5.6", wantEffort: "high", wantMax: true},
		{name: "explicit empty chain disables review", cfg: reviewerChainConfig(""), mode: processor.ModeFull, wantTool: "none"},
		{name: "custom with model rejected", cfg: reviewerChainConfig("custom:anything"), mode: processor.ModeFull, wantErr: "must not specify a model"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveExternalReviewSelection(&tc.cfg, tc.mode)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.True(t, got.Resolved)
			reviewer, ok := got.firstReviewer()
			if tc.wantTool == config.ExternalReviewToolNone {
				assert.False(t, ok)
			} else {
				require.True(t, ok)
				assert.Equal(t, tc.wantTool, reviewer.Provider)
				assert.Equal(t, tc.wantModel, reviewer.Model)
				assert.Equal(t, tc.wantEffort, reviewer.Effort)
				assert.Equal(t, tc.wantMax, reviewer.MaxDropped)
			}
			assert.Equal(t, tc.wantAuto, got.AutoSelected)
		})
	}
}

func TestResolveExternalReviewerChain(t *testing.T) {
	cfg := &config.Config{
		ExternalReviewers:    "codex, claude:fable:max, custom",
		ExternalReviewersSet: true,
	}

	got, err := resolveExternalReviewSelection(cfg, processor.ModeFull)
	require.NoError(t, err)
	assert.True(t, got.Explicit)
	assert.Equal(t, []resolvedReviewer{
		{Provider: config.ExternalReviewToolCodex, Model: "gpt-6.2-astra", Effort: "high"},
		{Provider: config.ExternalReviewToolClaude, Model: "fable", Effort: "max", Spec: "fable:max"},
		{Provider: config.ExternalReviewToolCustom},
	}, got.Reviewers)

	tasksOnly, err := resolveExternalReviewSelection(cfg, processor.ModeTasksOnly)
	require.NoError(t, err)
	assert.Empty(t, tasksOnly.Reviewers)

	// --gen-agents never reviews, so a configured reviewer must not become a required dependency
	genAgents, err := resolveExternalReviewSelection(cfg, processor.ModeGenAgents)
	require.NoError(t, err)
	assert.True(t, genAgents.Resolved)
	assert.False(t, genAgents.Explicit)
	assert.Empty(t, genAgents.Reviewers)

	bad := &config.Config{ExternalReviewers: "codex,", ExternalReviewersSet: true}
	_, err = resolveExternalReviewSelection(bad, processor.ModeFull)
	require.ErrorContains(t, err, "parse external_reviewers")

	empty := &config.Config{ExternalReviewersSet: true}
	disabled, err := resolveExternalReviewSelection(empty, processor.ModeFull)
	require.NoError(t, err)
	assert.True(t, disabled.Resolved)
	assert.True(t, disabled.Explicit)
	assert.Empty(t, disabled.Reviewers)

	normalized := &config.Config{ExternalReviewers: "codex : gpt-5.6 : high", ExternalReviewersSet: true}
	resolved, err := resolveExternalReviewSelection(normalized, processor.ModeFull)
	require.NoError(t, err)
	require.Len(t, resolved.Reviewers, 1)
	assert.Equal(t, "gpt-5.6", resolved.Reviewers[0].Model)
	assert.Equal(t, "high", resolved.Reviewers[0].Effort)
}

func TestExternalReviewWarnings(t *testing.T) {
	t.Run("explicit same provider warns", func(t *testing.T) {
		cfg := &config.Config{TaskProvider: config.ExecutorCodex, ReviewProvider: config.ExecutorCodex, ExternalReviewers: "codex", ExternalReviewersSet: true}
		selection, err := resolveExternalReviewSelection(cfg, processor.ModeFull)
		require.NoError(t, err)
		var buf bytes.Buffer
		printExternalReviewWarnings(selection, cfg, processor.ModeFull, &buf)
		assert.Contains(t, buf.String(), "matches the task provider")
	})

	t.Run("review only mode compares against the review provider", func(t *testing.T) {
		cfg := &config.Config{TaskProvider: config.ExecutorCodex, ReviewProvider: config.ExecutorClaude,
			ExternalReviewers: "claude", ExternalReviewersSet: true}
		selection, err := resolveExternalReviewSelection(cfg, processor.ModeReview)
		require.NoError(t, err)
		var buf bytes.Buffer
		printExternalReviewWarnings(selection, cfg, processor.ModeReview, &buf)
		assert.Contains(t, buf.String(), `external reviewer "claude" matches the review provider`)

		// codex is the reviewer that differs from the claude evaluator, so it must not warn
		// just because the unused task spec names codex
		cfg.ExternalReviewers = "codex"
		selection, err = resolveExternalReviewSelection(cfg, processor.ModeReview)
		require.NoError(t, err)
		buf.Reset()
		printExternalReviewWarnings(selection, cfg, processor.ModeReview, &buf)
		assert.Empty(t, buf.String())
	})

	t.Run("auto cross provider does not warn", func(t *testing.T) {
		cfg := &config.Config{TaskProvider: config.ExecutorCodex, ReviewProvider: config.ExecutorCodex, CodexEnabled: true}
		selection, err := resolveExternalReviewSelection(cfg, processor.ModeFull)
		require.NoError(t, err)
		var buf bytes.Buffer
		printExternalReviewWarnings(selection, cfg, processor.ModeFull, &buf)
		assert.Empty(t, buf.String())
	})

	t.Run("repeated providers emit each warning once", func(t *testing.T) {
		cfg := &config.Config{TaskProvider: config.ExecutorCodex, ReviewProvider: config.ExecutorCodex}
		selection := externalReviewSelection{Explicit: true, Reviewers: []resolvedReviewer{
			{Provider: config.ExternalReviewToolCodex, MaxDropped: true},
			{Provider: config.ExternalReviewToolCodex, MaxDropped: true},
		}}

		var buf bytes.Buffer
		printExternalReviewWarnings(selection, cfg, processor.ModeFull, &buf)
		assert.Equal(t, 1, strings.Count(buf.String(), "matches the task provider"))
		assert.Equal(t, 1, strings.Count(buf.String(), "does not support 'max' reasoning effort"))
	})
}

func TestCheckExecutionDeps(t *testing.T) {
	fakeClaude := filepath.Join(t.TempDir(), "claude-ok")
	writeExecutable(t, fakeClaude, "#!/bin/sh\nexit 0\n")
	fakeCodex := filepath.Join(t.TempDir(), "codex-ok")
	writeExecutable(t, fakeCodex, "#!/bin/sh\nexit 0\n")
	missingClaude := filepath.Join(t.TempDir(), "missing-claude")
	missingCodex := filepath.Join(t.TempDir(), "missing-codex")

	tests := []struct {
		name        string
		cfg         config.Config
		selection   externalReviewSelection
		wantTool    string
		wantErr     string
		wantWarning bool
	}{
		{name: "both providers present", cfg: config.Config{ClaudeCommand: fakeClaude, CodexCommand: fakeCodex}, selection: externalReviewSelection{Reviewers: []resolvedReviewer{{Provider: "codex"}}, AutoSelected: true}, wantTool: "codex"},
		{name: "automatic external missing degrades", cfg: config.Config{ClaudeCommand: fakeClaude, CodexCommand: missingCodex}, selection: externalReviewSelection{Reviewers: []resolvedReviewer{{Provider: "codex"}}, AutoSelected: true}, wantTool: "none", wantWarning: true},
		{name: "explicit external missing fails", cfg: config.Config{ClaudeCommand: fakeClaude, CodexCommand: missingCodex}, selection: externalReviewSelection{Reviewers: []resolvedReviewer{{Provider: "codex"}}, Explicit: true}, wantTool: "codex", wantErr: "install the codex CLI"},
		{name: "codex primary automatic claude missing degrades", cfg: config.Config{TaskProvider: config.ExecutorCodex, ReviewProvider: config.ExecutorCodex, ClaudeCommand: missingClaude, CodexCommand: fakeCodex}, selection: externalReviewSelection{Reviewers: []resolvedReviewer{{Provider: "claude"}}, AutoSelected: true}, wantTool: "none", wantWarning: true},
		{name: "primary missing always fails", cfg: config.Config{ClaudeCommand: missingClaude, CodexCommand: fakeCodex}, selection: externalReviewSelection{}, wantTool: "none", wantErr: "install Claude Code"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var warnings bytes.Buffer
			got, err := checkExecutionDeps(&tc.cfg, processor.ModeFull, tc.selection, &warnings)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			reviewer, ok := got.firstReviewer()
			if tc.wantTool == config.ExternalReviewToolNone {
				assert.False(t, ok)
			} else {
				require.True(t, ok)
				assert.Equal(t, tc.wantTool, reviewer.Provider)
			}
			assert.Equal(t, tc.wantWarning, warnings.Len() > 0)
		})
	}
}

func TestCheckExecutionDepsChain(t *testing.T) {
	fakeClaude := filepath.Join(t.TempDir(), "claude-ok")
	writeExecutable(t, fakeClaude, "#!/bin/sh\nexit 0\n")
	missingCodex := filepath.Join(t.TempDir(), "missing-codex")

	t.Run("explicit chain missing binary fails", func(t *testing.T) {
		cfg := &config.Config{ClaudeCommand: fakeClaude, CodexCommand: missingCodex}
		selection := externalReviewSelection{Explicit: true, Reviewers: []resolvedReviewer{
			{Provider: config.ExternalReviewToolClaude},
			{Provider: config.ExternalReviewToolCodex},
			{Provider: config.ExternalReviewToolCodex, Model: "gpt-5.6"},
		}}
		_, err := checkExecutionDeps(cfg, processor.ModeFull, selection, io.Discard)
		assert.ErrorContains(t, err, "install the codex CLI")
	})

	t.Run("custom reviewer requires script", func(t *testing.T) {
		cfg := &config.Config{ClaudeCommand: fakeClaude}
		selection := externalReviewSelection{Explicit: true, Reviewers: []resolvedReviewer{{Provider: config.ExternalReviewToolCustom}}}
		_, err := checkExecutionDeps(cfg, processor.ModeFull, selection, io.Discard)
		require.EqualError(t, err, "custom external reviewer requires custom_review_script")

		cfg.CustomReviewScript = "/tmp/review.sh"
		_, err = checkExecutionDeps(cfg, processor.ModeFull, selection, io.Discard)
		require.NoError(t, err)
	})
}

func TestCheckExecutionDepsPhaseProviders(t *testing.T) {
	dir := t.TempDir()
	fakeClaude := filepath.Join(dir, "claude-ok")
	writeExecutable(t, fakeClaude, "#!/bin/sh\nexit 0\n")
	fakeCodex := filepath.Join(dir, "codex-ok")
	writeExecutable(t, fakeCodex, "#!/bin/sh\nexit 0\n")
	missingClaude := filepath.Join(dir, "missing-claude")
	missingCodex := filepath.Join(dir, "missing-codex")
	const claudeMissing, codexMissing = "install Claude Code", "install the codex CLI"
	split := config.Config{TaskProvider: config.ExecutorCodex, ReviewProvider: config.ExecutorClaude}

	tests := []struct {
		name          string
		cfg           config.Config
		mode          processor.Mode
		claude, codex string
		wantErrs      []string
		wantNotErrs   []string
	}{
		{name: "split run with both binaries passes", cfg: split, mode: processor.ModeFull,
			claude: fakeClaude, codex: fakeCodex},
		{name: "split run requires the codex task binary", cfg: split, mode: processor.ModeFull,
			claude: fakeClaude, codex: missingCodex, wantErrs: []string{missingCodex, codexMissing}, wantNotErrs: []string{claudeMissing}},
		{name: "split run requires the claude review binary", cfg: split, mode: processor.ModeFull,
			claude: missingClaude, codex: fakeCodex, wantErrs: []string{missingClaude, claudeMissing}, wantNotErrs: []string{codexMissing}},
		{name: "split run reports each missing binary", cfg: split, mode: processor.ModeFull,
			claude: missingClaude, codex: missingCodex, wantErrs: []string{missingClaude, claudeMissing, missingCodex, codexMissing}},
		{name: "review provider on codex requires codex", cfg: config.Config{ReviewProvider: config.ExecutorCodex}, mode: processor.ModeFull,
			claude: fakeClaude, codex: missingCodex, wantErrs: []string{codexMissing}},
		{name: "plan provider on codex requires codex in plan mode", cfg: config.Config{PlanProvider: config.ExecutorCodex}, mode: processor.ModePlan,
			claude: fakeClaude, codex: missingCodex, wantErrs: []string{codexMissing}},
		{name: "plan mode continues into a full run and needs the task binary", cfg: config.Config{TaskProvider: config.ExecutorCodex, ReviewProvider: config.ExecutorCodex}, mode: processor.ModePlan,
			claude: fakeClaude, codex: missingCodex, wantErrs: []string{codexMissing}},
		{name: "plan provider is not required outside plan mode", cfg: config.Config{PlanProvider: config.ExecutorCodex}, mode: processor.ModeFull,
			claude: fakeClaude, codex: missingCodex},
		{name: "tasks-only skips the review provider", cfg: split, mode: processor.ModeTasksOnly,
			claude: missingClaude, codex: fakeCodex},
		{name: "review-only skips the task provider", cfg: split, mode: processor.ModeReview,
			claude: fakeClaude, codex: missingCodex},
		{name: "external-only needs the review provider", cfg: split, mode: processor.ModeCodexOnly,
			claude: missingClaude, codex: fakeCodex, wantErrs: []string{claudeMissing}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.ClaudeCommand, cfg.CodexCommand = tc.claude, tc.codex
			_, err := checkExecutionDeps(&cfg, tc.mode, externalReviewSelection{}, io.Discard)
			if len(tc.wantErrs) == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, want := range tc.wantErrs {
				assert.Contains(t, err.Error(), want)
			}
			for _, notWant := range tc.wantNotErrs {
				assert.NotContains(t, err.Error(), notWant)
			}
		})
	}

	t.Run("provider shared by several phases is checked once", func(t *testing.T) {
		cfg := &config.Config{ClaudeCommand: missingClaude, CodexCommand: fakeCodex}
		_, err := checkExecutionDeps(cfg, processor.ModePlan, externalReviewSelection{}, io.Discard)
		require.Error(t, err)
		assert.Equal(t, 1, strings.Count(err.Error(), claudeMissing))
		assert.Equal(t, []string{config.ExternalReviewToolClaude}, modePhaseProviders(cfg, processor.ModePlan))

		mixed := &config.Config{PlanProvider: config.ExecutorCodex, TaskProvider: config.ExecutorClaude, ReviewProvider: config.ExecutorCodex}
		assert.Equal(t, []string{config.ExecutorCodex, config.ExternalReviewToolClaude}, modePhaseProviders(mixed, processor.ModePlan))
	})

	// the reviewer rules are independent of the phase providers: an automatically selected
	// reviewer whose binary is missing still degrades, an explicit one still fails
	t.Run("missing reviewer binary keeps its degradation rules", func(t *testing.T) {
		cfg := &config.Config{TaskProvider: config.ExecutorCodex, ReviewProvider: config.ExecutorCodex,
			ClaudeCommand: missingClaude, CodexCommand: fakeCodex}
		reviewers := []resolvedReviewer{{Provider: config.ExternalReviewToolClaude}}

		var warnings bytes.Buffer
		got, err := checkExecutionDeps(cfg, processor.ModeFull, externalReviewSelection{Reviewers: reviewers, AutoSelected: true}, &warnings)
		require.NoError(t, err)
		assert.Empty(t, got.Reviewers)
		assert.True(t, got.DisabledByMissing)
		assert.Contains(t, warnings.String(), "disabling external review")

		_, err = checkExecutionDeps(cfg, processor.ModeFull, externalReviewSelection{Reviewers: reviewers, Explicit: true}, io.Discard)
		require.ErrorContains(t, err, claudeMissing)
	})
}

func TestRunAppliesClaudeCommandOverrideBeforeDependencyCheck(t *testing.T) {
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")
	require.NoError(t, os.MkdirAll(cfgDir, 0o750))

	missingCommand := "missing-ralphex-claude-command"
	configData := []byte("claude_command = " + missingCommand + "\n")
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config"), configData, 0o600))

	fakeClaude := filepath.Join(tmpDir, "fake-claude")
	writeExecutable(t, fakeClaude, "#!/bin/sh\nexit 0\n")

	workDir := filepath.Join(tmpDir, "work")
	require.NoError(t, os.MkdirAll(workDir, 0o750))
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	o := parseTestOpts(t, "--config-dir", cfgDir, "--claude-command", fakeClaude)

	err = run(t.Context(), o)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "must run from repository root")
	assert.NotContains(t, err.Error(), missingCommand)
}

func TestWaitFlag(t *testing.T) {
	t.Run("wait_cli_overrides_config", func(t *testing.T) {
		cfg := &config.Config{WaitOnLimit: 10 * time.Minute, WaitOnLimitSet: true}
		o := opts{Wait: 2 * time.Hour}
		require.NoError(t, applyCLIOverrides(o, cfg))
		assert.Equal(t, 2*time.Hour, cfg.WaitOnLimit)
		assert.True(t, cfg.WaitOnLimitSet)
	})

	t.Run("wait_zero_preserves_config", func(t *testing.T) {
		cfg := &config.Config{WaitOnLimit: 30 * time.Minute, WaitOnLimitSet: true}
		o := opts{Wait: 0} // not set
		require.NoError(t, applyCLIOverrides(o, cfg))
		assert.Equal(t, 30*time.Minute, cfg.WaitOnLimit, "config value should be preserved when CLI not set")
		assert.True(t, cfg.WaitOnLimitSet)
	})

	t.Run("wait_cli_sets_unset_config", func(t *testing.T) {
		cfg := &config.Config{} // wait_on_limit not set
		o := opts{Wait: 1 * time.Hour}
		require.NoError(t, applyCLIOverrides(o, cfg))
		assert.Equal(t, 1*time.Hour, cfg.WaitOnLimit)
		assert.True(t, cfg.WaitOnLimitSet)
	})
}

func TestDetectClaudeSwapRecovery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on windows
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	cfg := &config.Config{ClaudeSwapEnabled: true, ClaudeCommand: "claude"}

	assert.Nil(t, detectClaudeSwapRecovery(opts{}, cfg, processor.ModeFull, externalReviewSelection{Reviewers: []resolvedReviewer{{Provider: config.ExternalReviewToolCodex}}}),
		"missing claude-swap keeps the optional integration disabled")
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "claude-swap"), []byte("#!/bin/sh\n"), 0o755)) //nolint:gosec // executable fixture for LookPath
	assert.NotNil(t, detectClaudeSwapRecovery(opts{}, cfg, processor.ModeFull, externalReviewSelection{Reviewers: []resolvedReviewer{{Provider: config.ExternalReviewToolCodex}}}))
	for _, command := range []string{"", " \tclaude\n", filepath.Join(binDir, "claude")} {
		cfg.ClaudeCommand = command
		assert.NotNil(t, detectClaudeSwapRecovery(opts{}, cfg, processor.ModeFull, externalReviewSelection{}), command)
	}
	cfg.ClaudeCommand = "claude"
	assert.Nil(t, detectClaudeSwapRecovery(opts{NoClaudeSwap: true}, cfg, processor.ModeFull, externalReviewSelection{Reviewers: []resolvedReviewer{{Provider: config.ExternalReviewToolCodex}}}))

	cfg.ClaudeSwapEnabled = false
	assert.Nil(t, detectClaudeSwapRecovery(opts{}, cfg, processor.ModeFull, externalReviewSelection{Reviewers: []resolvedReviewer{{Provider: config.ExternalReviewToolCodex}}}))
	cfg.ClaudeSwapEnabled = true
	cfg.ClaudeCommand = "claude-wrapper"
	assert.Nil(t, detectClaudeSwapRecovery(opts{}, cfg, processor.ModeFull, externalReviewSelection{Reviewers: []resolvedReviewer{{Provider: config.ExternalReviewToolCodex}}}),
		"custom stream-json wrappers must not mutate Claude Code credentials")

	cfg.ClaudeCommand = "claude"
	cfg.PlanProvider, cfg.TaskProvider, cfg.ReviewProvider = config.ExecutorCodex, config.ExecutorCodex, config.ExecutorCodex
	assert.Nil(t, detectClaudeSwapRecovery(opts{}, cfg, processor.ModeFull, externalReviewSelection{Reviewers: []resolvedReviewer{{Provider: config.ExternalReviewToolCodex}}}))
	assert.NotNil(t, detectClaudeSwapRecovery(opts{}, cfg, processor.ModeFull, externalReviewSelection{Reviewers: []resolvedReviewer{{Provider: config.ExternalReviewToolCodex}, {Provider: config.ExternalReviewToolClaude}}}),
		"a native external Claude reviewer uses the same failover integration")
	codexOnly := externalReviewSelection{Reviewers: []resolvedReviewer{{Provider: config.ExternalReviewToolCodex}}}
	cfg.TaskProvider, cfg.ReviewProvider = config.ExecutorCodex, config.ExternalReviewToolClaude
	assert.NotNil(t, detectClaudeSwapRecovery(opts{}, cfg, processor.ModeFull, codexOnly),
		"a claude review block under a codex task phase still runs claude")
	cfg.PlanProvider, cfg.TaskProvider, cfg.ReviewProvider = config.ExternalReviewToolClaude, config.ExecutorCodex, config.ExecutorCodex
	assert.NotNil(t, detectClaudeSwapRecovery(opts{}, cfg, processor.ModeFull, codexOnly),
		"full mode can fall into interactive plan creation on the claude plan provider")
	assert.Nil(t, detectClaudeSwapRecovery(opts{}, cfg, processor.ModeReview, codexOnly),
		"review-only modes never run the plan or task provider")
	cfg.PlanProvider, cfg.TaskProvider, cfg.ReviewProvider = config.ExecutorCodex, config.ExternalReviewToolClaude, config.ExecutorCodex
	assert.Nil(t, detectClaudeSwapRecovery(opts{}, cfg, processor.ModeCodexOnly, codexOnly),
		"external-only runs the codex review block and a codex reviewer only")
}

func TestSessionTimeoutFlag(t *testing.T) {
	t.Run("cli_overrides_config", func(t *testing.T) {
		cfg := &config.Config{SessionTimeout: 10 * time.Minute, SessionTimeoutSet: true}
		o := opts{SessionTimeout: 2 * time.Hour}
		require.NoError(t, applyCLIOverrides(o, cfg))
		assert.Equal(t, 2*time.Hour, cfg.SessionTimeout)
		assert.True(t, cfg.SessionTimeoutSet)
	})

	t.Run("zero_preserves_config", func(t *testing.T) {
		cfg := &config.Config{SessionTimeout: 30 * time.Minute, SessionTimeoutSet: true}
		o := opts{SessionTimeout: 0} // not set
		require.NoError(t, applyCLIOverrides(o, cfg))
		assert.Equal(t, 30*time.Minute, cfg.SessionTimeout, "config value should be preserved when CLI not set")
		assert.True(t, cfg.SessionTimeoutSet)
	})

	t.Run("cli_sets_unset_config", func(t *testing.T) {
		cfg := &config.Config{} // session_timeout not set
		o := opts{SessionTimeout: 1 * time.Hour}
		require.NoError(t, applyCLIOverrides(o, cfg))
		assert.Equal(t, 1*time.Hour, cfg.SessionTimeout)
		assert.True(t, cfg.SessionTimeoutSet)
	})
}

func TestIdleTimeoutFlag(t *testing.T) {
	t.Run("cli_overrides_config", func(t *testing.T) {
		cfg := &config.Config{IdleTimeout: 10 * time.Minute, IdleTimeoutSet: true}
		o := opts{IdleTimeout: 5 * time.Minute}
		require.NoError(t, applyCLIOverrides(o, cfg))
		assert.Equal(t, 5*time.Minute, cfg.IdleTimeout)
		assert.True(t, cfg.IdleTimeoutSet)
	})

	t.Run("zero_preserves_config", func(t *testing.T) {
		cfg := &config.Config{IdleTimeout: 10 * time.Minute, IdleTimeoutSet: true}
		o := opts{IdleTimeout: 0} // not set
		require.NoError(t, applyCLIOverrides(o, cfg))
		assert.Equal(t, 10*time.Minute, cfg.IdleTimeout, "config value should be preserved when CLI not set")
		assert.True(t, cfg.IdleTimeoutSet)
	})

	t.Run("cli_sets_unset_config", func(t *testing.T) {
		cfg := &config.Config{} // idle_timeout not set
		o := opts{IdleTimeout: 5 * time.Minute}
		require.NoError(t, applyCLIOverrides(o, cfg))
		assert.Equal(t, 5*time.Minute, cfg.IdleTimeout)
		assert.True(t, cfg.IdleTimeoutSet)
	})
}

func TestExplicitZeroOverridesConfig(t *testing.T) {
	// verify that --flag 0 on the command line overrides a non-zero config value.
	// uses markFlagsSet with a real go-flags parser to populate the *Set bools.
	makeOpts := func(flagName string) opts {
		var o opts
		p := flags.NewParser(&o, flags.Default)
		_, err := p.ParseArgs([]string{"--" + flagName, "0"})
		require.NoError(t, err)
		o.markFlagsSet(p)
		return o
	}

	t.Run("idle_timeout_zero_overrides_config", func(t *testing.T) {
		cfg := &config.Config{IdleTimeout: 5 * time.Minute, IdleTimeoutSet: true}
		o := makeOpts("idle-timeout")
		require.NoError(t, applyCLIOverrides(o, cfg))
		assert.Equal(t, time.Duration(0), cfg.IdleTimeout)
		assert.True(t, cfg.IdleTimeoutSet)
	})

	t.Run("session_timeout_zero_overrides_config", func(t *testing.T) {
		cfg := &config.Config{SessionTimeout: 30 * time.Minute, SessionTimeoutSet: true}
		o := makeOpts("session-timeout")
		require.NoError(t, applyCLIOverrides(o, cfg))
		assert.Equal(t, time.Duration(0), cfg.SessionTimeout)
		assert.True(t, cfg.SessionTimeoutSet)
	})

	t.Run("wait_zero_overrides_config", func(t *testing.T) {
		cfg := &config.Config{WaitOnLimit: 1 * time.Hour, WaitOnLimitSet: true}
		o := makeOpts("wait")
		require.NoError(t, applyCLIOverrides(o, cfg))
		assert.Equal(t, time.Duration(0), cfg.WaitOnLimit)
		assert.True(t, cfg.WaitOnLimitSet)
	})
}

func TestGetCurrentBranch(t *testing.T) {
	t.Run("returns_branch_name", func(t *testing.T) {
		dir := setupTestRepo(t)
		gitSvc, err := git.NewService(dir, testColors().Info())
		require.NoError(t, err)

		branch := getCurrentBranch(gitSvc)
		assert.Equal(t, "master", branch)
	})

	t.Run("returns_unknown_on_error", func(t *testing.T) {
		// create a repo but then break it by removing .git
		dir := setupTestRepo(t)
		gitSvc, err := git.NewService(dir, testColors().Info())
		require.NoError(t, err)

		// close and remove git dir to simulate error
		require.NoError(t, os.RemoveAll(filepath.Join(dir, ".git")))

		// getCurrentBranch should return "unknown" on error
		branch := getCurrentBranch(gitSvc)
		assert.Equal(t, "unknown", branch)
	})
}

func TestRunPreConfigCommandDetach(t *testing.T) {
	o := parseTestOpts(t, "--detach", "docs/plans/x.md")

	t.Run("the launcher continues to config outside a sandbox", func(t *testing.T) {
		handled, err := runPreConfigCommand(t.Context(), o)
		require.NoError(t, err)
		assert.False(t, handled)
	})

	t.Run("the launcher is refused inside a sandbox before config", func(t *testing.T) {
		t.Setenv("SANDBOX_RUNTIME", "1")
		handled, err := runPreConfigCommand(t.Context(), o)
		assert.True(t, handled)
		require.ErrorContains(t, err, "inside an agent sandbox (SANDBOX_RUNTIME=1)")
	})

	t.Run("other commands are not refused", func(t *testing.T) {
		t.Setenv("SANDBOX_RUNTIME", "1")
		handled, err := runPreConfigCommand(t.Context(), parseTestOpts(t, "docs/plans/x.md"))
		require.NoError(t, err)
		assert.False(t, handled)
	})
}

func TestValidateFlags(t *testing.T) {
	tests := []struct {
		name    string
		opts    opts
		wantErr bool
		errMsg  string
	}{
		{name: "no_flags_is_valid", opts: opts{}, wantErr: false},
		{name: "plan_flag_only_is_valid", opts: opts{PlanDescription: "add feature"}, wantErr: false},
		{name: "plan_file_only_is_valid", opts: opts{PlanFile: "docs/plans/test.md"}, wantErr: false},
		{name: "clear_only_is_valid", opts: opts{Clear: true}, wantErr: false},
		{name: "clear_with_plan_file_conflicts", opts: opts{Clear: true, PlanFile: "docs/plans/test.md"}, wantErr: true, errMsg: "--clear cannot be combined"},
		{name: "clear_with_plan_mode_conflicts", opts: opts{Clear: true, PlanDescription: "add feature"}, wantErr: true, errMsg: "other mode flags"},
		{name: "clear_with_review_mode_conflicts", opts: opts{Clear: true, Review: true}, wantErr: true, errMsg: "other mode flags"},
		{name: "clear_with_worktree_conflicts", opts: opts{Clear: true, Worktree: true}, wantErr: true, errMsg: "other mode flags"},
		{name: "clear_with_init_mode_conflicts", opts: opts{Clear: true, Init: true}, wantErr: true, errMsg: "other mode flags"},
		{name: "merge_only_is_valid", opts: opts{mergeSet: true}, wantErr: false},
		{name: "merge_with_explicit_base_is_valid", opts: opts{Merge: "develop"}, wantErr: false},
		{name: "merge_with_feature_argument_is_valid", opts: opts{mergeSet: true, PlanFile: "docs/plans/test.md"}, wantErr: false},
		{name: "merge_with_review_conflicts", opts: opts{mergeSet: true, Review: true}, wantErr: true, errMsg: "other mode flags"},
		{name: "merge_with_branch_conflicts", opts: opts{mergeSet: true, Branch: "feature"}, wantErr: true, errMsg: "other mode flags"},
		{name: "merge_with_clear_conflicts", opts: opts{mergeSet: true, Clear: true}, wantErr: true, errMsg: "--clear cannot be combined"},
		{name: "pr_only_is_valid", opts: opts{prSet: true}, wantErr: false},
		{name: "pr_with_explicit_base_is_valid", opts: opts{PR: "develop"}, wantErr: false},
		{name: "pr_with_feature_argument_is_valid", opts: opts{prSet: true, PlanFile: "docs/plans/test.md"}, wantErr: false},
		{name: "pr_with_review_conflicts", opts: opts{prSet: true, Review: true}, wantErr: true, errMsg: "other mode flags"},
		{name: "pr_with_base_ref_conflicts", opts: opts{prSet: true, BaseRef: "develop"}, wantErr: true, errMsg: "other mode flags"},
		{name: "pr_with_model_conflicts", opts: opts{prSet: true, TaskModel: "opus"}, wantErr: true, errMsg: "other mode flags"},
		{name: "pr_with_merge_conflicts", opts: opts{prSet: true, mergeSet: true}, wantErr: true, errMsg: "--pr cannot be combined"},
		{name: "pr_with_clear_conflicts", opts: opts{prSet: true, Clear: true}, wantErr: true, errMsg: "--clear cannot be combined"},
		{name: "both_plan_and_planfile_conflicts", opts: opts{PlanDescription: "add feature", PlanFile: "docs/plans/test.md"}, wantErr: true, errMsg: "conflicts"},
		{name: "negative_wait_is_invalid", opts: opts{Wait: -30 * time.Minute}, wantErr: true, errMsg: "non-negative"},
		{name: "positive_wait_is_valid", opts: opts{Wait: time.Hour}, wantErr: false},
		{name: "zero_wait_is_valid", opts: opts{Wait: 0}, wantErr: false},
		{name: "negative_session_timeout_is_invalid", opts: opts{SessionTimeout: -10 * time.Minute}, wantErr: true, errMsg: "non-negative"},
		{name: "positive_session_timeout_is_valid", opts: opts{SessionTimeout: 30 * time.Minute}, wantErr: false},
		{name: "zero_session_timeout_is_valid", opts: opts{SessionTimeout: 0}, wantErr: false},
		{name: "negative_idle_timeout_is_invalid", opts: opts{IdleTimeout: -5 * time.Minute}, wantErr: true, errMsg: "non-negative"},
		{name: "positive_idle_timeout_is_valid", opts: opts{IdleTimeout: 5 * time.Minute}, wantErr: false},
		{name: "zero_idle_timeout_is_valid", opts: opts{IdleTimeout: 0}, wantErr: false},
		{name: "commit_with_worktree_is_valid", opts: opts{Commit: true, Worktree: true}, wantErr: false},
		{name: "commit_without_worktree_is_deferred_until_config_merge", opts: opts{Commit: true}, wantErr: false},
		{name: "commit_with_review_is_invalid", opts: opts{Commit: true, Worktree: true, Review: true}, wantErr: true, errMsg: "only supported for full"},
		{name: "commit_with_external_only_is_invalid", opts: opts{Commit: true, Worktree: true, ExternalOnly: true}, wantErr: true, errMsg: "only supported for full"},
		// --pass-claude-md is checked by resolvePhaseProviders after the config merge, so a codex
		// provider set in config is also accepted; validateFlags lets it through at CLI parse time.
		{name: "merge_with_executor_option_conflicts", opts: opts{mergeSet: true, PassClaudeMd: true}, wantErr: true, errMsg: "other mode flags"},
		{name: "removed_codex_flag_is_rejected", opts: opts{Codex: true}, wantErr: true, errMsg: "--codex was removed"},
		{name: "removed_flag_wins_over_closeout_conflict", opts: opts{mergeSet: true, Codex: true}, wantErr: true, errMsg: "--codex was removed"},
		{name: "pass_claude_md_without_codex_is_valid_at_cli_stage", opts: opts{PassClaudeMd: true}, wantErr: false},
	}

	// parser-based cases: opts built through a real go-flags parse so tag defaults
	// (e.g. max-external-iterations, review-patience default:"0") are applied exactly
	// as in production. hand-built opts above never see defaults and cannot catch a
	// default being mistaken for an explicit CLI value.
	t.Run("parsed_standalone_closeout_flags_are_valid", func(t *testing.T) {
		for _, args := range [][]string{{"--clear"}, {"--merge"}, {"--pr"}} {
			var o opts
			p := flags.NewParser(&o, flags.Default)
			_, err := p.ParseArgs(args)
			require.NoError(t, err)
			o.markFlagsSet(p)
			assert.NoError(t, validateFlags(o), "bare %v must be valid", args)
		}
	})

	// "--merge <base> <feature>" is the documented "--merge=<base> <feature>" form with the "="
	// forgotten. go-flags leaves --merge empty and hands both tokens back as positionals, so the
	// base would be closed out as the feature. reject it end to end, from a real parse.
	t.Run("parsed_closeout_rejects_surplus_positional", func(t *testing.T) {
		for _, tc := range []struct{ flag, args string }{{"--merge", "--merge"}, {"--pr", "--pr"}} {
			var o opts
			p := flags.NewParser(&o, flags.Default)
			args, err := p.ParseArgs([]string{tc.args, "release/13", "feature"})
			require.NoError(t, err)
			o.markFlagsSet(p)
			require.NoError(t, o.applyPositionalArgs(args))
			assert.Equal(t, "release/13", o.PlanFile)
			assert.Equal(t, []string{"feature"}, o.extraArgs)
			require.ErrorContains(t, validateFlags(o), tc.flag+" accepts at most one feature argument")
		}
	})

	t.Run("parsed_closeout_accepts_single_positional", func(t *testing.T) {
		var o opts
		p := flags.NewParser(&o, flags.Default)
		args, err := p.ParseArgs([]string{"--merge", "feature"})
		require.NoError(t, err)
		o.markFlagsSet(p)
		require.NoError(t, o.applyPositionalArgs(args))
		assert.Equal(t, "feature", o.PlanFile)
		assert.Empty(t, o.extraArgs)
		assert.NoError(t, validateFlags(o))
	})

	t.Run("parsed_explicit_zero_execution_flag_still_conflicts", func(t *testing.T) {
		var o opts
		p := flags.NewParser(&o, flags.Default)
		_, err := p.ParseArgs([]string{"--clear", "--max-external-iterations", "0"})
		require.NoError(t, err)
		o.markFlagsSet(p)
		require.ErrorContains(t, validateFlags(o), "--clear cannot be combined")
	})

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateFlags(tc.opts)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.errMsg)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidatePlanChain(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.md")
	second := filepath.Join(dir, "second.md")
	require.NoError(t, os.WriteFile(first, []byte("# First\n"), 0o600))
	require.NoError(t, os.WriteFile(second, []byte("# Second\n"), 0o600))

	t.Run("valid files", func(t *testing.T) {
		o := opts{PlanFile: first, PlanFiles: []string{first, second}}
		require.NoError(t, validateFlags(o))
	})

	for _, tc := range []struct {
		name string
		o    opts
		want string
	}{
		{
			name: "branch rejected",
			o:    opts{PlanFile: first, PlanFiles: []string{first, second}, Branch: "shared"},
			want: "--branch cannot be combined with a plan chain",
		},
		{
			name: "serve rejected",
			o:    opts{PlanFile: first, PlanFiles: []string{first, second}, Serve: true},
			want: "--serve cannot be combined with a plan chain",
		},
		{
			name: "plan mode rejected",
			o:    opts{PlanFile: first, PlanFiles: []string{first, second}, PlanDescription: "make another plan"},
			want: "--plan cannot be combined with a plan chain",
		},
		{
			name: "review mode rejected",
			o:    opts{PlanFile: first, PlanFiles: []string{first, second}, Review: true},
			want: "--review cannot be combined with a plan chain",
		},
		{
			name: "external-only mode rejected",
			o:    opts{PlanFile: first, PlanFiles: []string{first, second}, ExternalOnly: true},
			want: "--external-only cannot be combined with a plan chain",
		},
		{
			name: "missing second file",
			o:    opts{PlanFile: first, PlanFiles: []string{first, filepath.Join(dir, "missing.md")}},
			want: "plan file not found",
		},
		{
			name: "second file is a directory",
			o:    opts{PlanFile: first, PlanFiles: []string{first, dir}},
			want: "plan file is not a regular file",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, validateFlags(tc.o), tc.want)
		})
	}

	t.Run("same file through hard link is rejected", func(t *testing.T) {
		alias := filepath.Join(dir, "hard-link.md")
		require.NoError(t, os.Link(first, alias))
		err := validateFlags(opts{PlanFile: first, PlanFiles: []string{first, alias}})
		require.ErrorContains(t, err, "duplicate file")
	})

	t.Run("derived branch collision is rejected", func(t *testing.T) {
		firstCollision := filepath.Join(dir, "20260830-api.md")
		secondCollision := filepath.Join(dir, "20260831-api.md")
		require.NoError(t, os.WriteFile(firstCollision, []byte("# First\n"), 0o600))
		require.NoError(t, os.WriteFile(secondCollision, []byte("# Second\n"), 0o600))
		err := validateFlags(opts{PlanFile: firstCollision, PlanFiles: []string{firstCollision, secondCollision}})
		require.ErrorContains(t, err, `resolve to the same branch "api"`)
	})

	t.Run("unreadable second file", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("os.Chmod does not restrict read access on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root bypasses file permissions")
		}
		locked := filepath.Join(dir, "locked.md")
		require.NoError(t, os.WriteFile(locked, []byte("# Locked\n"), 0o600))
		require.NoError(t, os.Chmod(locked, 0o000))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o600) })

		o := opts{PlanFile: first, PlanFiles: []string{first, locked}}
		require.ErrorContains(t, validateFlags(o), "plan file not readable")
	})

	t.Run("single plan retains deferred file validation", func(t *testing.T) {
		missing := filepath.Join(dir, "single-missing.md")
		o := opts{PlanFile: missing, PlanFiles: []string{missing}}
		require.NoError(t, validateFlags(o))
	})

	t.Run("saved completed prefix may already be archived", func(t *testing.T) {
		repo := t.TempDir()
		plansDir := filepath.Join(repo, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		archived := filepath.Join(plansDir, "one.md")
		pending := filepath.Join(plansDir, "two.md")
		require.NoError(t, os.WriteFile(pending, []byte("# Two\n"), 0o600))
		o := opts{PlanFile: archived, PlanFiles: []string{archived, pending}}
		require.NoError(t, savePlanChainCheckpoint(repo, o.PlanFiles, planChainCheckpoint{
			Mode: string(processor.ModeFull), Completed: 1, PreviousTip: "saved-tip",
		}))
		originalDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(repo))
		t.Cleanup(func() { require.NoError(t, os.Chdir(originalDir)) })

		require.NoError(t, validateFlags(o))
	})

	t.Run("missing successor fails before branch or runtime artifacts", func(t *testing.T) {
		repo := setupTestRepo(t)
		plansDir := filepath.Join(repo, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		firstPlan := filepath.Join(plansDir, "first.md")
		require.NoError(t, os.WriteFile(firstPlan, []byte("# First\n"), 0o600))
		runGit(t, repo, "add", "docs/plans/first.md")
		runGit(t, repo, "commit", "-m", "add first plan")
		branchesBefore := gitOutput(t, repo, "for-each-ref", "--format=%(refname)", "refs/heads")

		o := opts{PlanFile: firstPlan, PlanFiles: []string{
			firstPlan,
			filepath.Join(plansDir, "missing.md"),
		}}
		require.ErrorContains(t, validateFlags(o), "plan file not found")

		assert.Equal(t, branchesBefore,
			gitOutput(t, repo, "for-each-ref", "--format=%(refname)", "refs/heads"))
		assert.NoDirExists(t, filepath.Join(repo, ".loopai"))
	})
}

func TestResumeWorktreeFlagIsRemoved(t *testing.T) {
	var parsed opts
	parser := flags.NewParser(&parsed, flags.Default)
	_, err := parser.ParseArgs([]string{"--resume-worktree"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown flag")
}

func TestRejectRemovedFlags(t *testing.T) {
	const codexMsg = "--codex was removed; set the provider in the model spec instead, e.g. --task-model codex:gpt-6.2-astra:medium"
	const codexOnlyMsg = "--codex-only was removed; use --external-only instead"
	const genericReviewers = "use --external-reviewers=<provider>[:model[:effort]] instead, e.g. --external-reviewers=codex:gpt-6.2-astra:high"
	const t3Msg = "--t3 was removed; show a run in a T3 thread with loopai --detach --t3-thread <thread-id> or the loopai-t3 skill"
	const noT3Msg = "--no-t3 was removed; omit it, loopai reports to T3 only with --t3-thread"
	const t3ProgressMsg = "--t3-progress-thread was removed; use loopai --detach --t3-thread <thread-id>"
	const t3LaunchMsg = "--t3-launch was removed; use the loopai-t3 skill (a terminal in this thread or a new loopai thread)"
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "codex", args: []string{"--codex"}, want: codexMsg},
		{name: "codex with a task model", args: []string{"--codex", "--task-model", "gpt-6.2-astra:medium"}, want: codexMsg},
		{name: "codex only", args: []string{"--codex-only"}, want: codexOnlyMsg},
		{name: "codex and codex only are both reported", args: []string{"--codex", "--codex-only"}, want: codexMsg + "\n" + codexOnlyMsg},
		{
			name: "tool alone",
			args: []string{"--external-review-tool=codex"},
			want: "--external-review-tool was removed; use --external-reviewers=codex instead",
		},
		{
			name: "tool and model fold into one entry",
			args: []string{"--external-review-tool=codex", "--external-review-model=gpt-5.6:high"},
			want: "--external-review-tool and --external-review-model were removed; use --external-reviewers=codex:gpt-5.6:high instead",
		},
		{
			name: "model alone takes its provider from the model name",
			args: []string{"--external-review-model=fable:high"},
			want: "--external-review-model was removed; use --external-reviewers=claude:fable:high instead",
		},
		{
			name: "auto with a recognizable model names that provider",
			args: []string{"--external-review-tool=auto", "--external-review-model=gpt-5.6"},
			want: "--external-review-tool and --external-review-model were removed; use --external-reviewers=codex:gpt-5.6 instead",
		},
		{
			name: "auto alone keeps the automatic reviewer",
			args: []string{"--external-review-tool=auto"},
			want: "--external-review-tool was removed; omit it to keep the automatic reviewer, or name reviewers with --external-reviewers=<provider>[:model[:effort]]",
		},
		{
			name: "none disables through an empty chain",
			args: []string{"--external-review-tool=none", "--external-review-model=opus"},
			want: "--external-review-tool and --external-review-model were removed; disable external review with --external-reviewers=",
		},
		{
			name: "custom carries no model",
			args: []string{"--external-review-tool", "custom"},
			want: "--external-review-tool was removed; use --external-reviewers=custom instead",
		},
		{name: "unknown model has no provider to suggest", args: []string{"--external-review-model", "my-alias"}, want: "--external-review-model was removed; " + genericReviewers},
		{name: "explicit empty model is still a use", args: []string{"--external-review-model="}, want: "--external-review-model was removed; " + genericReviewers},
		{name: "former invalid choice still gets the migration message", args: []string{"--external-review-tool=bogus"}, want: "--external-review-tool was removed; " + genericReviewers},
		{name: "t3", args: []string{"--t3"}, want: t3Msg},
		{name: "no-t3", args: []string{"--no-t3"}, want: noT3Msg},
		{name: "t3 progress thread", args: []string{"--t3-progress-thread=x"}, want: t3ProgressMsg},
		{name: "t3 progress thread detached value", args: []string{"--t3-progress-thread", "x", "plan.md"}, want: t3ProgressMsg},
		{name: "explicit empty t3 progress thread is still a use", args: []string{"--t3-progress-thread="}, want: t3ProgressMsg},
		{name: "bare t3 launch", args: []string{"--t3-launch", "plan.md"}, want: t3LaunchMsg},
		{name: "t3 launch agent", args: []string{"--t3-launch=agent", "plan.md"}, want: t3LaunchMsg},
		{name: "former invalid t3 launch mode still gets the migration message", args: []string{"--t3-launch=bogus"}, want: t3LaunchMsg},
		{name: "explicit empty t3 launch is still a use", args: []string{"--t3-launch="}, want: t3LaunchMsg},
		{name: "every removed t3 flag is reported", args: []string{"--t3", "--no-t3", "--t3-progress-thread=x", "--t3-launch"},
			want: t3Msg + "\n" + noT3Msg + "\n" + t3ProgressMsg + "\n" + t3LaunchMsg},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := parseTestOpts(t, tc.args...)
			require.EqualError(t, rejectRemovedFlags(o), tc.want)
			require.EqualError(t, validateFlags(o), tc.want, "validateFlags must surface the migration message first")
		})
	}

	t.Run("no removed flag passes", func(t *testing.T) {
		o := parseTestOpts(t, "--external-only", "--external-reviewers=codex:gpt-5.6:high", "--codex-args=-c x=1")
		require.NoError(t, rejectRemovedFlags(o))
	})
}

// LOOPAI_T3 lost its env tag together with --t3: a shell or terminal that still exports it must
// neither turn on the removed flag nor fail the run, and a cmux hand-off does not carry it across.
func TestLoopaiT3EnvironmentIsInert(t *testing.T) {
	t.Setenv("LOOPAI_T3", "true")
	clearCmuxEnvOptions(t)

	o := parseTestOpts(t, "docs/plans/x.md")

	assert.False(t, o.T3)
	require.NoError(t, rejectRemovedFlags(o))
	require.NoError(t, validateFlags(o))
	assert.Equal(t, []string{"/bin/loopai", "docs/plans/x.md"}, cmuxHandOffArgv("/bin/loopai", []string{"docs/plans/x.md"}))
}

func TestValidatePassThroughValues(t *testing.T) {
	tests := []struct {
		name    string
		o       opts
		wantErr string
	}{
		{name: "nothing forwarded", o: opts{}},
		{name: "valid specs", o: opts{TaskModel: "codex:gpt-5:high", ReviewModel: "claude:opus",
			ExternalReviewers: "claude:opus:high,codex"}},
		{name: "effort only", o: opts{TaskModel: "codex::medium", ReviewModel: "claude::max"}},
		{name: "duplicate reviewer providers pass", o: opts{ExternalReviewers: "codex:gpt-5,codex:gpt-5.6:high,codex"}},
		{name: "invalid task model charset", o: opts{TaskModel: "opus; rm -rf"},
			wantErr: `launch: invalid --task-model value "opus; rm -rf"`},
		{name: "invalid review model charset", o: opts{ReviewModel: "claude:$(id)"},
			wantErr: `launch: invalid --review-model value "claude:$(id)"`},
		{name: "invalid reviewers charset", o: opts{ExternalReviewers: "codex, claude"},
			wantErr: `launch: invalid --external-reviewers value "codex, claude"`},
		{name: "task model missing provider", o: opts{TaskModel: "opus:high"},
			wantErr: `launch: --task-model "opus:high" needs a claude or codex provider prefix (provider[:model[:effort]])`},
		{name: "review model missing provider", o: opts{ReviewModel: ":high"},
			wantErr: `launch: --review-model ":high" needs a claude or codex provider prefix`},
		{name: "custom is not a model provider", o: opts{ReviewModel: "custom"},
			wantErr: `launch: --review-model "custom" needs a claude or codex provider prefix`},
		{name: "unknown provider", o: opts{TaskModel: "gemini:pro"},
			wantErr: `launch: --task-model "gemini:pro" needs a claude or codex provider prefix`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validatePassThroughValues("launch", tc.o)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestRemovedFlagsAreHiddenFromHelp(t *testing.T) {
	var o opts
	parser := flags.NewParser(&o, flags.Default)
	var help bytes.Buffer
	parser.WriteHelp(&help)

	assert.NotRegexp(t, `--codex\s`, help.String())
	assert.NotRegexp(t, `--t3\s`, help.String())
	for _, removed := range []string{"--codex-only", "--external-review-tool", "--external-review-model",
		"--no-t3", "--t3-launch", "--t3-progress-thread"} {
		assert.NotContains(t, help.String(), removed)
	}
	assert.Contains(t, help.String(), "--codex-args", "a live flag sharing the prefix must stay listed")
	assert.Contains(t, help.String(), "--external-reviewers")
}

// the migration message must reach a user whose machine can no longer run the old setup: no
// executor binary on PATH, and a config the loader would itself reject for a removed key.
func TestRunRejectsRemovedFlagsBeforeConfigAndDependencies(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on windows
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Chdir(t.TempDir())
	cfgDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config"), []byte("executor = codex\n"), 0o600))

	for _, args := range [][]string{
		{"--codex"},
		{"--codex-only"},
		{"--external-review-tool=claude"},
		{"--external-review-model=opus"},
		{"--t3"},
		{"--no-t3"},
		{"--t3-progress-thread=thread"},
		{"--t3-launch"},
	} {
		t.Run(args[0], func(t *testing.T) {
			o := parseTestOpts(t, append([]string{"--config-dir", cfgDir, "--no-color"}, args...)...)
			err := run(t.Context(), o)
			require.Error(t, err)
			assert.Contains(t, err.Error(), " removed; ")
			assert.NotContains(t, err.Error(), "config key executor", "config must not be loaded before the flag check")
			assert.NotContains(t, err.Error(), "not found", "dependency checks must not run before the flag check")
		})
	}
}

func TestResolvePhaseProviders(t *testing.T) {
	const claude, codex = config.ExternalReviewToolClaude, config.ExternalReviewToolCodex
	tests := []struct {
		name string
		cfg  config.Config
		opts opts
		want phaseProviders
	}{
		{
			name: "both phases codex",
			cfg:  config.Config{TaskModel: "codex:gpt-6.2-astra:medium", ReviewModel: "codex:gpt-6.2-astra:high"},
			want: phaseProviders{Plan: codex, Task: codex, Review: codex},
		},
		{
			name: "both phases claude",
			cfg:  config.Config{TaskModel: "claude:opus:high", ReviewModel: "claude:opus:xhigh"},
			want: phaseProviders{Plan: claude, Task: claude, Review: claude},
		},
		{
			name: "task codex with review claude",
			cfg:  config.Config{TaskModel: "codex:gpt-6.2-astra:medium", ReviewModel: "claude:opus:high"},
			want: phaseProviders{Plan: codex, Task: codex, Review: claude},
		},
		{
			name: "task claude with review codex",
			cfg:  config.Config{TaskModel: "claude:opus", ReviewModel: "codex:gpt-6.2-astra"},
			want: phaseProviders{Plan: claude, Task: claude, Review: codex},
		},
		{
			name: "unset task model defaults to claude",
			want: phaseProviders{Plan: claude, Task: claude, Review: claude},
		},
		{
			name: "unset task model with codex review keeps claude task",
			cfg:  config.Config{ReviewModel: "codex:gpt-6.2-astra"},
			want: phaseProviders{Plan: claude, Task: claude, Review: codex},
		},
		{
			name: "plan and review follow task model when unset",
			cfg:  config.Config{TaskModel: "codex::high"},
			want: phaseProviders{Plan: codex, Task: codex, Review: codex},
		},
		{
			name: "plan model is resolved independently",
			cfg:  config.Config{PlanModel: "claude:opus", TaskModel: "codex:gpt-6.2-astra"},
			want: phaseProviders{Plan: claude, Task: codex, Review: codex},
		},
		{
			name: "CLI task model overrides config",
			cfg:  config.Config{TaskModel: "claude:fable:high"},
			opts: opts{TaskModel: "codex:gpt-6.2-astra:medium"},
			want: phaseProviders{Plan: codex, Task: codex, Review: codex},
		},
		{
			name: "CLI review model overrides config",
			cfg:  config.Config{TaskModel: "codex:gpt-6.2-astra", ReviewModel: "codex:gpt-6.2-astra:high"},
			opts: opts{ReviewModel: "claude:opus"},
			want: phaseProviders{Plan: codex, Task: codex, Review: claude},
		},
		{
			name: "bare model is not inferred",
			cfg:  config.Config{TaskModel: "gpt-6.2-astra:medium"},
			want: phaseProviders{Plan: claude, Task: claude, Review: claude},
		},
		{
			name: "provider prefix is case-insensitive",
			cfg:  config.Config{TaskModel: "CODEX:gpt-6.2-astra"},
			want: phaseProviders{Plan: codex, Task: codex, Review: codex},
		},
		{
			name: "wrapper command does not block an explicit codex provider",
			cfg:  config.Config{TaskModel: "codex:gpt-5", ClaudeCommand: "pi-as-claude.sh", CodexCommand: "my-codex-wrapper"},
			want: phaseProviders{Plan: codex, Task: codex, Review: codex},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolvePhaseProviders(tt.opts, &tt.cfg)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolvePhaseProviders_PassClaudeMd(t *testing.T) {
	tests := []struct {
		name    string
		cfg     config.Config
		opts    opts
		wantErr bool
	}{
		{name: "codex task provider accepts the flag", cfg: config.Config{TaskModel: "codex:gpt-6.2-astra"}, opts: opts{PassClaudeMd: true}},
		{name: "codex review provider accepts the flag",
			cfg: config.Config{TaskModel: "claude:opus", ReviewModel: "codex:gpt-6.2-astra"}, opts: opts{PassClaudeMd: true}},
		{name: "codex task provider accepts the config key", cfg: config.Config{TaskModel: "codex:gpt-6.2-astra", PassClaudeMd: true}},
		{name: "claude task and review reject the flag", cfg: config.Config{TaskModel: "claude:fable"}, opts: opts{PassClaudeMd: true}, wantErr: true},
		{name: "codex plan provider alone rejects the flag",
			cfg: config.Config{PlanModel: "codex:gpt-6.2-astra", TaskModel: "claude:opus"}, opts: opts{PassClaudeMd: true}, wantErr: true},
		{name: "default claude rejects the config key", cfg: config.Config{PassClaudeMd: true}, wantErr: true},
		{name: "claude without the flag is fine", cfg: config.Config{TaskModel: "claude:fable"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := resolvePhaseProviders(tt.opts, &tt.cfg)
			if tt.wantErr {
				require.EqualError(t, err, "--pass-claude-md / pass_claude_md requires codex as the task or review provider, "+
					"e.g. --task-model codex:<model>")
				return
			}
			require.NoError(t, err)
		})
	}

	// a pre-migration config pairs a bare codex task_model with pass_claude_md; the bare spec
	// resolves to claude and trips the gate, but the rewrite is the error the user needs
	t.Run("bare codex task model reports the missing prefix, not the gate", func(t *testing.T) {
		cfg := config.Config{TaskModel: "gpt-6.2-astra:high", PassClaudeMd: true}
		_, err := resolvePhaseProviders(opts{}, &cfg)
		require.ErrorIs(t, err, config.ErrMissingProvider)
		require.ErrorContains(t, err, `write "codex:gpt-6.2-astra:high"`)
	})
}

func TestApplyCLIOverrides_PhaseProviders(t *testing.T) {
	t.Run("stores the resolved provider of every phase", func(t *testing.T) {
		cfg := &config.Config{PlanModel: "claude:opus", TaskModel: "codex:gpt-6.2-astra"}
		o := parseTestOpts(t, "--review-model", "claude:opus:high")

		require.NoError(t, applyCLIOverrides(o, cfg))

		assert.Equal(t, config.ExternalReviewToolClaude, cfg.PlanProvider)
		assert.Equal(t, config.ExecutorCodex, cfg.TaskProvider)
		assert.Equal(t, config.ExternalReviewToolClaude, cfg.ReviewProvider)
	})

	t.Run("absent task model keeps claude for every phase", func(t *testing.T) {
		cfg := &config.Config{}

		require.NoError(t, applyCLIOverrides(parseTestOpts(t), cfg))

		assert.Equal(t, config.ExternalReviewToolClaude, cfg.PlanProvider)
		assert.Equal(t, config.ExternalReviewToolClaude, cfg.TaskProvider)
		assert.Equal(t, config.ExternalReviewToolClaude, cfg.ReviewProvider)
	})

	t.Run("pass claude md flag sets the config value", func(t *testing.T) {
		cfg := &config.Config{}
		o := parseTestOpts(t, "--task-model", "codex:gpt-6.2-astra", "--pass-claude-md")

		require.NoError(t, applyCLIOverrides(o, cfg))

		assert.True(t, cfg.PassClaudeMd)
	})

	t.Run("config codex task model accepts CLI pass claude md", func(t *testing.T) {
		cfg := &config.Config{TaskModel: "codex:gpt-6.2-astra"}

		require.NoError(t, applyCLIOverrides(parseTestOpts(t, "--pass-claude-md"), cfg))

		assert.True(t, cfg.PassClaudeMd)
		assert.Equal(t, config.ExecutorCodex, cfg.TaskProvider)
	})

	t.Run("pass claude md without any codex phase fails after the merge", func(t *testing.T) {
		err := applyCLIOverrides(parseTestOpts(t, "--pass-claude-md"), &config.Config{})
		require.ErrorContains(t, err, "requires codex as the task or review provider")
	})

	t.Run("codex task model combines with external only", func(t *testing.T) {
		cfg := &config.Config{}

		require.NoError(t, applyCLIOverrides(parseTestOpts(t, "--task-model", "codex:gpt-6.2-astra", "--external-only"), cfg))

		assert.Equal(t, config.ExecutorCodex, cfg.TaskProvider)
	})
}

func TestValidateJournalDirFlags(t *testing.T) {
	const planFile = "docs/plans/one.md"
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "full mode plan", args: []string{"--journal-dir", "/tmp/j", planFile}},
		{name: "tasks-only plan", args: []string{"--journal-dir=/tmp/j", "--tasks-only", planFile}},
		{name: "branch and models pass", args: []string{"--journal-dir", "/tmp/j", "--branch", "feat",
			"--task-model", "claude:opus", planFile}},
		{name: "empty value", args: []string{"--journal-dir=", planFile}, wantErr: "--journal-dir requires a directory"},
		{name: "blank value", args: []string{"--journal-dir", "  ", planFile}, wantErr: "--journal-dir requires a directory"},
		{name: "missing plan", args: []string{"--journal-dir", "/tmp/j"}, wantErr: "--journal-dir requires a plan file argument"},
		{name: "plan chain", args: []string{"--journal-dir", "/tmp/j", "one.md,two.md"},
			wantErr: "--journal-dir takes exactly one plan; plan chains are not supported"},
		{name: "extra positional", args: []string{"--journal-dir", "/tmp/j", planFile, "two.md"},
			wantErr: "--journal-dir takes exactly one plan argument, got 2"},
		{name: "worktree", args: []string{"--journal-dir", "/tmp/j", "--worktree", planFile},
			wantErr: "--journal-dir cannot be combined with --worktree"},
		{name: "commit", args: []string{"--journal-dir", "/tmp/j", "--commit", planFile},
			wantErr: "--journal-dir cannot be combined with --commit"},
		{name: "review", args: []string{"--journal-dir", "/tmp/j", "--review", planFile},
			wantErr: "--journal-dir cannot be combined with --review"},
		{name: "external-only", args: []string{"--journal-dir", "/tmp/j", "--external-only", planFile},
			wantErr: "--journal-dir cannot be combined with --external-only"},
		{name: "plan creation", args: []string{"--journal-dir", "/tmp/j", "--plan", "add a feature"},
			wantErr: "--journal-dir cannot be combined with --plan"},
		{name: "gen-agents", args: []string{"--journal-dir", "/tmp/j", "--gen-agents"},
			wantErr: "--journal-dir cannot be combined with --gen-agents"},
		{name: "serve", args: []string{"--journal-dir", "/tmp/j", "--serve", planFile},
			wantErr: "--journal-dir cannot be combined with --serve"},
		{name: "watch", args: []string{"--journal-dir", "/tmp/j", "--watch", "/tmp/w", planFile},
			wantErr: "--journal-dir cannot be combined with --watch"},
		{name: "detach", args: []string{"--journal-dir", "/tmp/j", "--detach", planFile},
			wantErr: "--journal-dir cannot be combined with --detach"},
		{name: "cmux-workspace", args: []string{"--journal-dir", "/tmp/j", "--cmux-workspace", planFile},
			wantErr: "--journal-dir cannot be combined with --cmux-workspace"},
		{name: "cmux-workspace auto", args: []string{"--journal-dir", "/tmp/j", "--cmux-workspace=auto", planFile},
			wantErr: "--journal-dir cannot be combined with --cmux-workspace"},
		{name: "init", args: []string{"--journal-dir", "/tmp/j", "--init"},
			wantErr: "--journal-dir cannot be combined with --init"},
		{name: "reset", args: []string{"--journal-dir", "/tmp/j", "--reset", planFile},
			wantErr: "--journal-dir cannot be combined with --reset"},
		{name: "dump-defaults", args: []string{"--journal-dir", "/tmp/j", "--dump-defaults", "/tmp/d"},
			wantErr: "--journal-dir cannot be combined with --dump-defaults"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := parseTestOpts(t, tc.args...)
			err := validateJournalDirFlags(o)
			if tc.wantErr == "" {
				require.NoError(t, err)
				require.NoError(t, validateFlags(o), "validateFlags must accept what validateJournalDirFlags accepts")
				return
			}
			require.EqualError(t, err, tc.wantErr)
			require.Error(t, validateFlags(o))
		})
	}

	t.Run("absent flag is not checked", func(t *testing.T) {
		require.NoError(t, validateJournalDirFlags(parseTestOpts(t, "--worktree", "one.md,two.md")))
	})

	t.Run("detach launcher reports the journal-dir conflict", func(t *testing.T) {
		err := validateFlags(parseTestOpts(t, "--detach", "--journal-dir", "/tmp/j", planFile))
		require.EqualError(t, err, "--journal-dir cannot be combined with --detach")
	})

	t.Run("chain is refused before its entries are inspected", func(t *testing.T) {
		err := validateFlags(parseTestOpts(t, "--journal-dir", "/tmp/j", "missing-one.md,missing-two.md"))
		require.EqualError(t, err, "--journal-dir takes exactly one plan; plan chains are not supported")
	})

	t.Run("detached child and standalone commands are refused", func(t *testing.T) {
		for _, tc := range []struct {
			flag string
			o    opts
		}{
			{"--detached-run", opts{DetachedRun: "run-1"}},
			{"--acp", opts{ACP: true}},
			{"--clear", opts{Clear: true}},
			{"--merge", opts{mergeSet: true}},
			{"--pr", opts{prSet: true}},
			{"--report", opts{Report: true}},
			{"--attach", opts{Attach: true}},
			{"--runs", opts{Runs: true}},
			{"--stop", opts{Stop: true}},
		} {
			o := tc.o
			o.JournalDir, o.journalDirSet, o.PlanFile, o.PlanFiles = "/tmp/j", true, planFile, []string{planFile}
			assert.EqualError(t, validateJournalDirFlags(o), "--journal-dir cannot be combined with "+tc.flag, tc.flag)
		}
	})
}

func TestJournalDirFlagSelectsExecutionMode(t *testing.T) {
	o := parseTestOpts(t, "--journal-dir=")
	assert.True(t, o.journalDirSet, "an explicit empty value is still a use of the flag")
	assert.True(t, o.executionModeSet)
	assert.True(t, hasExecutionMode(o))
	assert.True(t, hasExecutionMode(opts{JournalDir: "/tmp/j"}), "the value alone selects execution mode")

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "merge", args: []string{"--merge", "--journal-dir", "/tmp/j"}, wantErr: "--merge cannot be combined with other mode flags"},
		{name: "merge with feature", args: []string{"--merge", "--journal-dir", "/tmp/j", "feature"},
			wantErr: "--merge cannot be combined with other mode flags"},
		{name: "pr", args: []string{"--pr", "--journal-dir", "/tmp/j"}, wantErr: "--pr cannot be combined with other mode flags"},
		{name: "report", args: []string{"--report", "--journal-dir", "/tmp/j"}, wantErr: "--report cannot be combined with other mode flags"},
		{name: "clear", args: []string{"--clear", "--journal-dir", "/tmp/j"}, wantErr: "--clear cannot be combined with a plan file or other mode flags"},
		{name: "runs", args: []string{"--runs", "--journal-dir", "/tmp/j"}, wantErr: "--runs cannot be combined with other mode flags"},
		{name: "attach", args: []string{"--attach", "--journal-dir", "/tmp/j"}, wantErr: "--attach cannot be combined with other mode flags"},
		{name: "stop", args: []string{"--stop", "--journal-dir", "/tmp/j", "run-1"}, wantErr: "--stop cannot be combined with other mode flags"},
		{name: "acp", args: []string{"--acp", "--journal-dir", "/tmp/j"}, wantErr: "--acp cannot be combined with execution flags; " +
			"pass --task-model, --review-model, --external-reviewers, or --finalize in the thread's message"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.EqualError(t, validateFlags(parseTestOpts(t, tc.args...)), tc.wantErr)
		})
	}
}

func TestApplyCLIOverrides_JournalDirRunsInPlace(t *testing.T) {
	cfg := &config.Config{WorktreeEnabled: true}
	require.NoError(t, applyCLIOverrides(opts{JournalDir: "/tmp/j"}, cfg))
	assert.False(t, cfg.WorktreeEnabled, "a use_worktree config value must not move a --journal-dir run into a worktree")

	cfg = &config.Config{WorktreeEnabled: true}
	require.NoError(t, applyCLIOverrides(opts{}, cfg))
	assert.True(t, cfg.WorktreeEnabled, "without the flag the config value is kept")
}

func TestApplyCLIOverrides_JournalDirTurnsOrcaOff(t *testing.T) {
	for _, tc := range []struct {
		name string
		o    opts
		cfg  bool
	}{
		{name: "config value", o: opts{JournalDir: "/tmp/j"}, cfg: true},
		{name: "--orca flag", o: opts{JournalDir: "/tmp/j", Orca: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Orca: tc.cfg}
			require.NoError(t, applyCLIOverrides(tc.o, cfg))
			assert.False(t, cfg.Orca, "a --journal-dir run starts no Orca title reporter")
			assert.Equal(t, launcherCLI, launcherFor(cfg), "launch history records a plain CLI launch")
		})
	}

	cfg := &config.Config{Orca: true}
	require.NoError(t, applyCLIOverrides(opts{}, cfg))
	assert.True(t, cfg.Orca, "without the flag the config value is kept")
}

func TestApplyCLIOverrides_CommitRequiresEffectiveWorktree(t *testing.T) {
	t.Run("accepts config enabled worktree", func(t *testing.T) {
		cfg := &config.Config{WorktreeEnabled: true}
		require.NoError(t, applyCLIOverrides(opts{Commit: true}, cfg))
		assert.True(t, cfg.WorktreeEnabled)
	})

	t.Run("accepts CLI enabled worktree", func(t *testing.T) {
		cfg := &config.Config{}
		require.NoError(t, applyCLIOverrides(opts{Commit: true, Worktree: true}, cfg))
		assert.True(t, cfg.WorktreeEnabled)
	})

	t.Run("rejects when worktree is disabled", func(t *testing.T) {
		require.ErrorContains(t, applyCLIOverrides(opts{Commit: true}, &config.Config{}), "--commit requires --worktree")
	})
}

func TestResolveModelSpecs(t *testing.T) {
	t.Run("resolve_spec_prefers_cli", func(t *testing.T) {
		assert.Equal(t, "cli-model:high", resolveSpec("cli-model:high", "cfg-model:low"))
		assert.Equal(t, "cfg-model:low", resolveSpec("", "cfg-model:low"))
	})

	t.Run("plan_spec_precedence", func(t *testing.T) {
		cfg := &config.Config{PlanModel: "cfg-plan:medium", TaskModel: "cfg-task:low"}

		assert.Equal(t, "cli-plan:high", resolvePlanSpec(opts{PlanModel: "cli-plan:high", TaskModel: "cli-task:xhigh"}, cfg))
		assert.Equal(t, "cfg-plan:medium", resolvePlanSpec(opts{TaskModel: "cli-task:xhigh"}, cfg))
		assert.Equal(t, "cli-task:xhigh", resolvePlanSpec(opts{TaskModel: "cli-task:xhigh"}, &config.Config{TaskModel: "cfg-task:low"}))
		assert.Equal(t, "cfg-task:low", resolvePlanSpec(opts{}, &config.Config{TaskModel: "cfg-task:low"}))
	})

	t.Run("review_spec_precedence", func(t *testing.T) {
		cfg := &config.Config{ReviewModel: "cfg-review:medium", TaskModel: "cfg-task:low"}

		assert.Equal(t, "cli-review:high", resolveReviewSpec(opts{ReviewModel: "cli-review:high", TaskModel: "cli-task:xhigh"}, cfg))
		assert.Equal(t, "cfg-review:medium", resolveReviewSpec(opts{TaskModel: "cli-task:xhigh"}, cfg))
		assert.Equal(t, "cli-task:xhigh", resolveReviewSpec(opts{TaskModel: "cli-task:xhigh"}, &config.Config{TaskModel: "cfg-task:low"}))
		assert.Equal(t, "cfg-task:low", resolveReviewSpec(opts{}, &config.Config{TaskModel: "cfg-task:low"}))
	})
}

func TestExternalReviewChainLabel(t *testing.T) {
	tests := []struct {
		name      string
		selection externalReviewSelection
		want      string
	}{
		{
			name: "single reviewer",
			selection: externalReviewSelection{Reviewers: []resolvedReviewer{
				{Provider: config.ExternalReviewToolCodex, Model: "gpt-5.5", Effort: "xhigh"},
			}},
			want: "codex (gpt-5.5:xhigh)",
		},
		{
			name: "reviewer chain",
			selection: externalReviewSelection{Reviewers: []resolvedReviewer{
				{Provider: config.ExternalReviewToolCodex, Model: "gpt-5.5", Effort: "xhigh"},
				{Provider: config.ExternalReviewToolClaude, Model: "fable", Effort: "max", Spec: "fable:max"},
			}},
			want: "codex (gpt-5.5:xhigh) → claude (fable:max)",
		},
		{
			name: "custom reviewer",
			selection: externalReviewSelection{Reviewers: []resolvedReviewer{
				{Provider: config.ExternalReviewToolCodex, Model: "gpt-5.5", Effort: "high"},
				{Provider: config.ExternalReviewToolCustom},
			}},
			want: "codex (gpt-5.5:high) → custom",
		},
		{name: "none", want: config.ExternalReviewToolNone},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.selection.chainLabel())
		})
	}
}

func TestExternalReviewSelectionFlagValue(t *testing.T) {
	tests := []struct {
		name      string
		selection externalReviewSelection
		want      string
	}{
		{name: "empty", want: ""},
		{
			name: "chain with efforts",
			selection: externalReviewSelection{Reviewers: []resolvedReviewer{
				{Provider: config.ExternalReviewToolClaude, Model: "opus", Effort: "high", Spec: "opus:high"},
				{Provider: config.ExternalReviewToolCodex, Model: "gpt-6.2-astra", Effort: "high", Spec: "gpt-6.2-astra:high"},
			}},
			want: "claude:opus:high,codex:gpt-6.2-astra:high",
		},
		{
			name: "provider defaults not rendered",
			selection: externalReviewSelection{Reviewers: []resolvedReviewer{
				{Provider: config.ExternalReviewToolCodex},
				{Provider: config.ExternalReviewToolCodex, Effort: "low", Spec: ":low"},
				{Provider: config.ExternalReviewToolClaude, Model: "sonnet", Effort: "xhigh", Spec: "sonnet"},
			}},
			want: "codex,codex::low,claude:sonnet",
		},
		{
			name: "custom reviewer",
			selection: externalReviewSelection{Reviewers: []resolvedReviewer{
				{Provider: config.ExternalReviewToolCodex, Model: "gpt-5.5"},
				{Provider: config.ExternalReviewToolCustom},
			}},
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.selection.flagValue())
		})
	}
}

func TestExternalReviewSelectionProcessorTool(t *testing.T) {
	tests := []struct {
		name      string
		selection externalReviewSelection
		want      string
	}{
		{name: "explicitly emptied chain", selection: externalReviewSelection{Resolved: true, Explicit: true},
			want: config.ExternalReviewToolNone},
		{name: "missing automatic reviewer", selection: externalReviewSelection{Resolved: true, AutoSelected: true, DisabledByMissing: true},
			want: config.ExternalReviewToolNone},
		{name: "first reviewer of a chain", selection: externalReviewSelection{Reviewers: []resolvedReviewer{
			{Provider: config.ExternalReviewToolClaude}, {Provider: config.ExternalReviewToolCodex},
		}}, want: config.ExternalReviewToolClaude},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.selection.processorTool())
		})
	}
}

func TestCmuxRunModels(t *testing.T) {
	t.Run("nil config", func(t *testing.T) {
		assert.Equal(t, cmux.Models{}, cmuxRunModels(opts{}, nil, externalReviewSelection{}))
	})

	t.Run("claude models use configured review and resolved external model", func(t *testing.T) {
		cfg := &config.Config{ReviewModel: "claude:sonnet:high"}
		externalReview := externalReviewSelection{
			Reviewers: []resolvedReviewer{{Provider: config.ExternalReviewToolCodex, Model: "gpt-5.6", Effort: "xhigh"}},
		}

		assert.Equal(t, cmux.Models{
			Plan:           "opus:medium",
			Task:           "opus:medium",
			Review:         "sonnet:high",
			ExternalReview: "gpt-5.6:xhigh",
		}, cmuxRunModels(opts{TaskModel: "claude:opus:medium"}, cfg, externalReview))
	})

	t.Run("external reviewer chain uses joined provider and model labels", func(t *testing.T) {
		externalReview := externalReviewSelection{Reviewers: []resolvedReviewer{
			{Provider: config.ExternalReviewToolCodex, Model: "gpt-5.5", Effort: "xhigh"},
			{Provider: config.ExternalReviewToolClaude, Model: "fable", Effort: "max", Spec: "fable:max"},
		}}

		got := cmuxRunModels(opts{}, &config.Config{}, externalReview)
		assert.Equal(t, "codex (gpt-5.5:xhigh) → claude (fable:max)", got.ExternalReview)
	})

	t.Run("claude defaults are explicit when no model is configured", func(t *testing.T) {
		assert.Equal(t, cmux.Models{
			Plan:   "claude default",
			Task:   "claude default",
			Review: "claude default",
		}, cmuxRunModels(opts{}, &config.Config{}, externalReviewSelection{}))
	})

	t.Run("codex models match effective executor resolution", func(t *testing.T) {
		cfg := &config.Config{TaskModel: "codex:gpt-5.5:xhigh", ReviewModel: "codex:gpt-5.6:max"}

		assert.Equal(t, cmux.Models{
			Plan:   "gpt-5.5:xhigh",
			Task:   "gpt-5.5:xhigh",
			Review: "gpt-5.6",
		}, cmuxRunModels(opts{}, cfg, externalReviewSelection{}))
	})

	t.Run("each phase is labeled under its own provider", func(t *testing.T) {
		cfg := &config.Config{TaskModel: "codex::medium", ReviewModel: "claude::high"}

		assert.Equal(t, cmux.Models{
			Plan:   "codex default:medium",
			Task:   "codex default:medium",
			Review: "claude default:high",
		}, cmuxRunModels(opts{}, cfg, externalReviewSelection{}))
	})

	t.Run("cross-provider run names the provider of every phase", func(t *testing.T) {
		cfg := &config.Config{TaskModel: "codex:gpt-6.2-astra:medium", ReviewModel: "claude:opus:high"}

		assert.Equal(t, cmux.Models{
			Plan:   "codex gpt-6.2-astra:medium",
			Task:   "codex gpt-6.2-astra:medium",
			Review: "claude opus:high",
		}, cmuxRunModels(opts{}, cfg, externalReviewSelection{}))
	})

	t.Run("claude plan under a codex run names both providers", func(t *testing.T) {
		cfg := &config.Config{PlanModel: "claude:opus", TaskModel: "codex:gpt-6.2-astra", ReviewModel: "codex:gpt-6.2-astra:high"}

		assert.Equal(t, cmux.Models{
			Plan:   "claude opus",
			Task:   "codex gpt-6.2-astra",
			Review: "codex gpt-6.2-astra:high",
		}, cmuxRunModels(opts{}, cfg, externalReviewSelection{}))
	})

	t.Run("plan model is resolved independently", func(t *testing.T) {
		cfg := &config.Config{
			PlanModel:   "claude:haiku:low",
			TaskModel:   "claude:opus:high",
			ReviewModel: "claude:sonnet:medium",
		}
		assert.Equal(t, "haiku:low", cmuxRunModels(opts{}, cfg, externalReviewSelection{}).Plan)
	})
}

func TestRunHeaderParams(t *testing.T) {
	t.Run("nil config returns empty params", func(t *testing.T) {
		got := runHeaderParams(opts{}, nil, processor.ModeFull)
		assert.Equal(t, progress.RunParams{}, got)
	})

	t.Run("nothing set returns empty params", func(t *testing.T) {
		got := runHeaderParams(parseTestOpts(t), &config.Config{}, processor.ModeFull)
		assert.Equal(t, progress.RunParams{}, got)
	})

	t.Run("cli task and review models", func(t *testing.T) {
		got := runHeaderParams(parseTestOpts(t, "--task-model", "claude:opus:high", "--review-model", "claude:sonnet:low"), &config.Config{}, processor.ModeFull)
		assert.Equal(t, progress.RunParams{TaskModel: "claude:opus:high", ReviewModel: "claude:sonnet:low"}, got)
	})

	t.Run("cli flags override config values", func(t *testing.T) {
		cfg := &config.Config{TaskModel: "claude:sonnet", ReviewModel: "claude:haiku"}
		got := runHeaderParams(parseTestOpts(t, "--task-model", "claude:opus"), cfg, processor.ModeFull)
		assert.Equal(t, progress.RunParams{TaskModel: "claude:opus", ReviewModel: "claude:haiku"}, got)
	})

	t.Run("review model fallback to task is not recorded", func(t *testing.T) {
		got := runHeaderParams(parseTestOpts(t, "--task-model", "claude:opus"), &config.Config{}, processor.ModeFull)
		assert.Equal(t, progress.RunParams{TaskModel: "claude:opus"}, got, "review inherits task implicitly, no separate header line")
	})

	t.Run("codex executor recorded", func(t *testing.T) {
		cfg := &config.Config{TaskProvider: config.ExecutorCodex, ReviewProvider: config.ExecutorCodex}
		got := runHeaderParams(parseTestOpts(t), cfg, processor.ModeFull)
		assert.Equal(t, progress.RunParams{Executor: "codex"}, got)
	})

	t.Run("executor follows the provider of the phase the mode runs first", func(t *testing.T) {
		split := &config.Config{PlanProvider: config.ExecutorCodex, TaskProvider: config.ExternalReviewToolClaude,
			ReviewProvider: config.ExecutorCodex}
		assert.Empty(t, runHeaderParams(opts{}, split, processor.ModeFull).Executor, "full mode starts with the claude task phase")
		assert.Equal(t, "codex", runHeaderParams(opts{}, split, processor.ModePlan).Executor, "plan mode runs the plan provider")
		assert.Equal(t, "codex", runHeaderParams(opts{}, split, processor.ModeReview).Executor, "review mode runs only the review block")
		assert.Equal(t, "codex", runHeaderParams(opts{}, split, processor.ModeCodexOnly).Executor)
	})

	t.Run("plan mode records effective plan model", func(t *testing.T) {
		got := runHeaderParams(parseTestOpts(t, "--plan-model", "claude:opus:high"), &config.Config{}, processor.ModePlan)
		assert.Equal(t, progress.RunParams{PlanModel: "claude:opus:high"}, got)
	})

	t.Run("plan mode falls back to task model", func(t *testing.T) {
		got := runHeaderParams(parseTestOpts(t, "--task-model", "claude:opus"), &config.Config{}, processor.ModePlan)
		assert.Equal(t, progress.RunParams{PlanModel: "claude:opus"}, got, "plan_model falls back to task_model by design")
	})

	t.Run("external model is distinct from the review block model", func(t *testing.T) {
		external := externalReviewSelection{Reviewers: []resolvedReviewer{{Provider: config.ExternalReviewToolClaude, Model: "opus", Effort: "xhigh"}}, AutoSelected: true}
		got := runHeaderParams(parseTestOpts(t, "--review-model", "codex:gpt-5.5:low"),
			&config.Config{TaskProvider: config.ExecutorCodex, ReviewProvider: config.ExecutorCodex}, processor.ModeFull, external)
		assert.Equal(t, "codex:gpt-5.5:low", got.ReviewModel)
		assert.Equal(t, "claude (auto-selected)", got.ExternalReview)
		assert.Equal(t, "opus:xhigh", got.ExternalReviewModel)
	})

	t.Run("external reviewer chain is recorded as one label", func(t *testing.T) {
		external := externalReviewSelection{Reviewers: []resolvedReviewer{
			{Provider: config.ExternalReviewToolCodex, Model: "gpt-5.5", Effort: "xhigh"},
			{Provider: config.ExternalReviewToolClaude, Model: "fable", Effort: "max", Spec: "fable:max"},
		}}

		got := runHeaderParams(opts{}, &config.Config{}, processor.ModeFull, external)
		assert.Equal(t, "codex (gpt-5.5:xhigh) → claude (fable:max)", got.ExternalReview)
		assert.Empty(t, got.ExternalReviewModel)
		assert.Equal(t,
			"external codex (gpt-5.5:xhigh) → claude (fable:max)",
			web.FormatRunParams(got.Executor, got.PlanModel, got.TaskModel, got.ReviewModel, got.ExternalReview, got.ExternalReviewModel),
		)
	})

	t.Run("resolved disabled review is recorded", func(t *testing.T) {
		selection, err := resolveExternalReviewSelection(&config.Config{ExternalReviewersSet: true}, processor.ModeFull)
		require.NoError(t, err)

		got := runHeaderParams(opts{}, &config.Config{}, processor.ModeFull, selection)
		assert.Equal(t, config.ExternalReviewToolNone, got.ExternalReview)
		assert.Empty(t, got.ExternalReviewModel)
	})

	t.Run("tasks only records disabled review", func(t *testing.T) {
		cfg := reviewerChainConfig("claude")
		selection, err := resolveExternalReviewSelection(&cfg, processor.ModeTasksOnly)
		require.NoError(t, err)

		got := runHeaderParams(opts{}, &config.Config{}, processor.ModeTasksOnly, selection)
		assert.Equal(t, config.ExternalReviewToolNone, got.ExternalReview)
	})
}

func TestResolvePhaseBanner(t *testing.T) {
	tests := []struct {
		name string
		spec string
		want phaseBanner
	}{
		{name: "unset spec is claude default", spec: "", want: phaseBanner{Name: "task", Provider: "claude"}},
		{name: "claude model and effort", spec: "claude:opus:high", want: phaseBanner{Name: "task", Provider: "claude", Model: "opus", Effort: "high"}},
		{name: "claude keeps max", spec: "claude:opus:max", want: phaseBanner{Name: "task", Provider: "claude", Model: "opus", Effort: "max"}},
		{name: "codex model only", spec: "codex:gpt-5.6", want: phaseBanner{Name: "task", Provider: "codex", Model: "gpt-5.6"}},
		{name: "codex effort only", spec: "codex::medium", want: phaseBanner{Name: "task", Provider: "codex", Effort: "medium"}},
		{name: "codex provider only", spec: "codex", want: phaseBanner{Name: "task", Provider: "codex"}},
		{name: "codex drops max", spec: "codex:gpt-5.6:max",
			want: phaseBanner{Name: "task", Provider: "codex", Model: "gpt-5.6", MaxDropped: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, resolvePhaseBanner("task", tt.spec))
		})
	}
}

func TestModePhaseBanners(t *testing.T) {
	names := func(phases []phaseBanner) []string {
		result := make([]string, 0, len(phases))
		for _, phase := range phases {
			result = append(result, phase.Name)
		}
		return result
	}

	t.Run("each mode lists the phases it runs", func(t *testing.T) {
		for mode, want := range map[processor.Mode][]string{
			processor.ModeFull:      {"task", "review"},
			processor.ModeTasksOnly: {"task"},
			processor.ModeGenAgents: {"task"},
			processor.ModeReview:    {"review"},
			processor.ModeCodexOnly: {"review"},
			processor.ModePlan:      {"plan"},
		} {
			assert.Equal(t, want, names(modePhaseBanners(opts{}, &config.Config{}, mode)), mode)
		}
	})

	t.Run("review and plan inherit the task spec whole", func(t *testing.T) {
		cfg := &config.Config{TaskModel: "codex:gpt-6.2-astra:medium"}
		want := phaseBanner{Provider: "codex", Model: "gpt-6.2-astra", Effort: "medium"}

		full := modePhaseBanners(opts{}, cfg, processor.ModeFull)
		require.Len(t, full, 2)
		for _, phase := range full {
			phase.Name = ""
			assert.Equal(t, want, phase)
		}
		planPhases := modePhaseBanners(opts{}, cfg, processor.ModePlan)
		require.Len(t, planPhases, 1)
		assert.Equal(t, phaseBanner{Name: "plan", Provider: "codex", Model: "gpt-6.2-astra", Effort: "medium"}, planPhases[0])
	})

	t.Run("each phase resolves its own provider", func(t *testing.T) {
		cfg := &config.Config{PlanModel: "claude:fable", TaskModel: "codex:gpt-6.2-astra:medium", ReviewModel: "claude:opus:xhigh"}

		assert.Equal(t, []phaseBanner{
			{Name: "task", Provider: "codex", Model: "gpt-6.2-astra", Effort: "medium"},
			{Name: "review", Provider: "claude", Model: "opus", Effort: "xhigh"},
		}, modePhaseBanners(opts{}, cfg, processor.ModeFull))
		assert.Equal(t, []phaseBanner{{Name: "plan", Provider: "claude", Model: "fable"}},
			modePhaseBanners(opts{}, cfg, processor.ModePlan))
	})

	t.Run("CLI specs override config", func(t *testing.T) {
		cfg := &config.Config{TaskModel: "claude:opus", ReviewModel: "claude:opus"}
		o := parseTestOpts(t, "--task-model", "codex:gpt-5.7:high", "--review-model", "codex:gpt-5.6:low")

		assert.Equal(t, []phaseBanner{
			{Name: "task", Provider: "codex", Model: "gpt-5.7", Effort: "high"},
			{Name: "review", Provider: "codex", Model: "gpt-5.6", Effort: "low"},
		}, modePhaseBanners(o, cfg, processor.ModeFull))
	})
}

func TestWarnCodexMaxDropped(t *testing.T) {
	t.Run("warns once when any phase dropped max", func(t *testing.T) {
		out := captureStdout(t, func() {
			warnCodexMaxDropped(color.Output, []phaseBanner{{MaxDropped: true}, {MaxDropped: true}}, testColors())
		})
		assert.Equal(t, 1, strings.Count(out, "codex does not support 'max' reasoning effort"))
	})

	t.Run("silent when nothing was dropped", func(t *testing.T) {
		out := captureStdout(t, func() {
			warnCodexMaxDropped(color.Output, []phaseBanner{{Provider: "claude", Effort: "max"}}, testColors())
		})
		assert.Empty(t, out)
	})
}

func TestPrintStartupInfo_PhaseLines(t *testing.T) {
	t.Run("same-provider run prints one line per phase", func(t *testing.T) {
		cfg := &config.Config{TaskModel: "claude:opus:high", ReviewModel: "claude:opus:xhigh"}
		info := startupInfo{
			Mode: processor.ModeFull, ProgressPath: "progress.txt",
			Phases: modePhaseBanners(opts{}, cfg, processor.ModeFull),
			ExternalReview: externalReviewSelection{Resolved: true, Explicit: true,
				Reviewers: []resolvedReviewer{{Provider: "codex", Model: "gpt-6.2-astra", Effort: "high"}}},
		}
		out := captureStdout(t, func() { printStartupInfo(info, testColors()) })
		assert.Contains(t, out, ""+
			"task:            claude opus:high\n"+
			"review:          claude opus:xhigh\n"+
			"external review: codex gpt-6.2-astra:high\n")
		assert.NotContains(t, out, "sandbox:")
		assert.NotContains(t, out, "executor:")
	})

	t.Run("cross-provider run nests codex settings under the codex phase", func(t *testing.T) {
		cfg := &config.Config{TaskModel: "codex:gpt-6.2-astra:medium", ReviewModel: "claude:opus:xhigh"}
		info := startupInfo{
			Mode: processor.ModeFull, ProgressPath: "progress.txt",
			Phases: modePhaseBanners(opts{}, cfg, processor.ModeFull), CodexSandbox: "danger-full-access", PassClaudeMd: true,
			ExternalReview: externalReviewSelection{Resolved: true, Explicit: true, Reviewers: []resolvedReviewer{
				{Provider: "claude", Model: "opus", Effort: "high"}, {Provider: "codex", Model: "gpt-6.2-astra", Effort: "high"},
			}},
		}
		out := captureStdout(t, func() { printStartupInfo(info, testColors()) })
		assert.Contains(t, out, ""+
			"task:            codex gpt-6.2-astra:medium\n"+
			"  sandbox:       danger-full-access\n"+
			"  claude.md:     project CLAUDE.md passthrough enabled\n"+
			"review:          claude opus:xhigh\n"+
			"external review: claude opus:high, codex gpt-6.2-astra:high\n")
	})

	t.Run("codex settings print once when both phases run codex", func(t *testing.T) {
		cfg := &config.Config{TaskModel: "codex:gpt-6.2-astra:medium", ReviewModel: "codex:gpt-6.2-astra:high"}
		info := startupInfo{Mode: processor.ModeFull, Phases: modePhaseBanners(opts{}, cfg, processor.ModeFull), CodexSandbox: "read-only"}
		out := captureStdout(t, func() { printStartupInfo(info, testColors()) })
		assert.Contains(t, out, ""+
			"task:            codex gpt-6.2-astra:medium\n"+
			"  sandbox:       read-only\n"+
			"review:          codex gpt-6.2-astra:high\n")
		assert.Equal(t, 1, strings.Count(out, "sandbox:"))
	})

	t.Run("codex settings follow a codex review under a claude task", func(t *testing.T) {
		cfg := &config.Config{TaskModel: "claude:opus", ReviewModel: "codex:gpt-6.2-astra"}
		info := startupInfo{Mode: processor.ModeFull, Phases: modePhaseBanners(opts{}, cfg, processor.ModeFull), CodexSandbox: "danger-full-access"}
		out := captureStdout(t, func() { printStartupInfo(info, testColors()) })
		assert.Contains(t, out, ""+
			"task:            claude opus\n"+
			"review:          codex gpt-6.2-astra\n"+
			"  sandbox:       danger-full-access\n")
	})

	t.Run("claude run prints its task and review models", func(t *testing.T) {
		cfg := &config.Config{TaskModel: "claude:fable:high"}
		info := startupInfo{Mode: processor.ModeFull, Phases: modePhaseBanners(opts{}, cfg, processor.ModeFull)}
		out := captureStdout(t, func() { printStartupInfo(info, testColors()) })
		assert.Contains(t, out, "task:            claude fable:high\n")
		assert.Contains(t, out, "review:          claude fable:high\n", "an inherited review spec still gets its own line")
	})

	t.Run("unset specs print the provider default", func(t *testing.T) {
		info := startupInfo{Mode: processor.ModeFull, Phases: modePhaseBanners(opts{}, &config.Config{}, processor.ModeFull)}
		out := captureStdout(t, func() { printStartupInfo(info, testColors()) })
		assert.Contains(t, out, "task:            claude default\n")
		assert.Contains(t, out, "review:          claude default\n")
	})

	t.Run("task review cadence prints under the external review line", func(t *testing.T) {
		info := startupInfo{Mode: processor.ModeFull, Phases: modePhaseBanners(opts{}, &config.Config{}, processor.ModeFull),
			ExternalReview: externalReviewSelection{Resolved: true, Explicit: true,
				Reviewers: []resolvedReviewer{{Provider: "codex", Model: "gpt-6.2-astra"}}},
			ReviewCadence: config.ReviewCadenceTask}
		out := captureStdout(t, func() { printStartupInfo(info, testColors()) })
		assert.Contains(t, out, ""+
			"external review: codex gpt-6.2-astra\n"+
			"review cadence:  external review after every task\n")
	})

	t.Run("end review cadence prints nothing", func(t *testing.T) {
		for _, cadence := range []string{"", config.ReviewCadenceEnd} {
			info := startupInfo{Mode: processor.ModeFull, Phases: modePhaseBanners(opts{}, &config.Config{}, processor.ModeFull),
				ExternalReview: externalReviewSelection{Resolved: true, Explicit: true,
					Reviewers: []resolvedReviewer{{Provider: "codex", Model: "gpt-6.2-astra"}}},
				ReviewCadence: cadence}
			out := captureStdout(t, func() { printStartupInfo(info, testColors()) })
			assert.NotContains(t, out, "review cadence")
		}
	})

	t.Run("plan mode prints the plan phase", func(t *testing.T) {
		cfg := &config.Config{PlanModel: "claude:opus:high", TaskModel: "codex:gpt-6.2-astra"}
		info := startupInfo{Mode: processor.ModePlan, PlanDescription: "add endpoint", Phases: modePhaseBanners(opts{}, cfg, processor.ModePlan)}
		out := captureStdout(t, func() { printStartupInfo(info, testColors()) })
		assert.Contains(t, out, "plan:            claude opus:high\n")
		assert.NotContains(t, out, "task:")
	})
}

func TestPrintStartupInfo(t *testing.T) {
	colors := testColors()

	t.Run("prints_plan_info_for_full_mode", func(t *testing.T) {
		info := startupInfo{
			PlanFile:      "/path/to/plan.md",
			Branch:        "feature-branch",
			Mode:          processor.ModeFull,
			MaxIterations: 50,
			ProgressPath:  "progress.txt",
		}
		out := captureStdout(t, func() { printStartupInfo(info, colors) })
		assert.Contains(t, out, "starting loopai loop")
		assert.NotContains(t, out, "starting ralphex loop")
	})

	t.Run("prints_no_plan_for_review_mode", func(t *testing.T) {
		info := startupInfo{
			PlanFile:      "",
			Branch:        "test-branch",
			Mode:          processor.ModeReview,
			MaxIterations: 50,
			ProgressPath:  "progress-review.txt",
		}
		// verify it doesn't panic with empty plan
		printStartupInfo(info, colors)
	})

	t.Run("shows auth passthrough line when preserve enabled", func(t *testing.T) {
		info := startupInfo{
			PlanFile:                "/path/to/plan.md",
			Branch:                  "feature-branch",
			Mode:                    processor.ModeFull,
			MaxIterations:           50,
			ProgressPath:            "progress.txt",
			PreserveAnthropicAPIKey: true,
		}
		out := captureStdout(t, func() {
			printStartupInfo(info, colors)
		})
		assert.Contains(t, out, "ANTHROPIC_API_KEY passthrough enabled",
			"banner must surface API key passthrough so users notice wrong-context runs")
	})

	t.Run("hides auth line when preserve disabled", func(t *testing.T) {
		info := startupInfo{
			PlanFile:                "/path/to/plan.md",
			Branch:                  "feature-branch",
			Mode:                    processor.ModeFull,
			MaxIterations:           50,
			ProgressPath:            "progress.txt",
			PreserveAnthropicAPIKey: false,
		}
		out := captureStdout(t, func() {
			printStartupInfo(info, colors)
		})
		assert.NotContains(t, out, "passthrough", "no auth line when default-strip behavior")
	})

	t.Run("shows auth passthrough line in plan mode when preserve enabled", func(t *testing.T) {
		// plan mode has its own early-return branch in printStartupInfo; the auth
		// line must surface there too because passthrough is the only safety
		// signal once the run is on the wrong account.
		info := startupInfo{
			PlanDescription:         "add health endpoint",
			Branch:                  "plan-branch",
			Mode:                    processor.ModePlan,
			MaxIterations:           50,
			ProgressPath:            "progress.txt",
			PreserveAnthropicAPIKey: true,
		}
		out := captureStdout(t, func() {
			printStartupInfo(info, colors)
		})
		assert.Contains(t, out, "ANTHROPIC_API_KEY passthrough enabled",
			"plan mode banner must surface API key passthrough")
	})

	t.Run("shows effective auto-selected external provider and model", func(t *testing.T) {
		info := startupInfo{
			PlanFile:      "/path/to/plan.md",
			Branch:        "feature-branch",
			Mode:          processor.ModeFull,
			MaxIterations: 50,
			ProgressPath:  "progress.txt",
			ExternalReview: externalReviewSelection{
				Reviewers: []resolvedReviewer{{Provider: config.ExternalReviewToolClaude, Model: "opus", Effort: "xhigh"}}, AutoSelected: true,
			},
		}
		out := captureStdout(t, func() { printStartupInfo(info, colors) })
		assert.Contains(t, out, "external review: claude opus:xhigh (auto-selected)\n")
		assert.NotContains(t, out, "\n  model:")
	})

	t.Run("shows a codex reviewer without a model as its default", func(t *testing.T) {
		info := startupInfo{Mode: processor.ModeFull, ExternalReview: externalReviewSelection{
			Resolved: true, AutoSelected: true, Reviewers: []resolvedReviewer{{Provider: config.ExternalReviewToolCodex}},
		}}
		out := captureStdout(t, func() { printStartupInfo(info, colors) })
		assert.Contains(t, out, "external review: codex default (auto-selected)\n")
	})

	t.Run("shows external reviewer chain as one line", func(t *testing.T) {
		info := startupInfo{
			PlanFile:      "/path/to/plan.md",
			Branch:        "feature-branch",
			Mode:          processor.ModeFull,
			MaxIterations: 50,
			ProgressPath:  "progress.txt",
			ExternalReview: externalReviewSelection{Reviewers: []resolvedReviewer{
				{Provider: config.ExternalReviewToolCodex, Model: "gpt-5.5", Effort: "xhigh"},
				{Provider: config.ExternalReviewToolClaude, Model: "fable", Effort: "max", Spec: "fable:max"},
				{Provider: config.ExternalReviewToolCustom},
			}},
		}
		out := captureStdout(t, func() { printStartupInfo(info, colors) })
		assert.Contains(t, out, "external review: codex gpt-5.5:xhigh, claude fable:max, custom\n")
		assert.NotContains(t, out, "\n  model:")
		assert.NotContains(t, out, "\n  reasoning effort:")
	})

	t.Run("shows resolved disabled external review", func(t *testing.T) {
		info := startupInfo{
			Mode:           processor.ModeTasksOnly,
			MaxIterations:  50,
			ExternalReview: externalReviewSelection{Resolved: true},
		}

		out := captureStdout(t, func() { printStartupInfo(info, colors) })
		assert.Contains(t, out, "external review: none\n")
	})

	t.Run("shows why automatic external review is disabled", func(t *testing.T) {
		info := startupInfo{Mode: processor.ModeFull, ExternalReview: externalReviewSelection{Resolved: true, DisabledByMissing: true}}
		out := captureStdout(t, func() { printStartupInfo(info, colors) })
		assert.Contains(t, out, "external review: none (auto-selected reviewer unavailable)\n")
	})

	t.Run("omits external review when unresolved", func(t *testing.T) {
		out := captureStdout(t, func() { printStartupInfo(startupInfo{Mode: processor.ModeFull}, colors) })
		assert.NotContains(t, out, "external review:")
	})
}

func TestToRelPath(t *testing.T) {
	// toRelPath uses filepath.Rel with resolved symlinks, so we need real paths.
	// use t.TempDir, chdir into it, then build absolute paths using Getwd
	// (same way plan.Select uses filepath.Abs which calls Getwd).
	tmpDir := t.TempDir()
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(tmpDir))
	t.Cleanup(func() { require.NoError(t, os.Chdir(origDir)) })

	// use Getwd to get the resolved cwd (same as filepath.Abs would)
	cwd, err := os.Getwd()
	require.NoError(t, err)

	t.Run("converts_absolute_to_relative", func(t *testing.T) {
		absPath := filepath.Join(cwd, "docs", "plans", "feature.md")
		result := toRelPath(absPath)
		assert.Equal(t, filepath.Join("docs", "plans", "feature.md"), result)
		assert.False(t, filepath.IsAbs(result), "path should be relative, got: %s", result)
	})

	t.Run("converts_absolute_completed_path", func(t *testing.T) {
		absPath := filepath.Join(cwd, "docs", "plans", "completed", "feature.md")
		result := toRelPath(absPath)
		assert.Equal(t, filepath.Join("docs", "plans", "completed", "feature.md"), result)
		assert.False(t, filepath.IsAbs(result), "path should be relative, got: %s", result)
	})

	t.Run("keeps_relative_path_as_is", func(t *testing.T) {
		result := toRelPath("docs/plans/feature.md")
		assert.Equal(t, "docs/plans/feature.md", result)
	})

	t.Run("handles_path_outside_cwd", func(t *testing.T) {
		result := toRelPath("/some/other/project/plan.md")
		assert.NotEmpty(t, result)
	})
}

// noopLogger returns a no-op git.Logger for tests using moq-generated mock.
func noopLogger() *gitmocks.LoggerMock {
	return &gitmocks.LoggerMock{
		PrintfFunc: func(string, ...any) (int, error) { return 0, nil },
	}
}

func TestEnsureRepoHasCommits(t *testing.T) {
	t.Run("returns nil for repo with commits", func(t *testing.T) {
		dir := setupTestRepo(t)
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		var stdout bytes.Buffer
		err = ensureRepoHasCommits(t.Context(), gitSvc, strings.NewReader(""), &stdout, nil)
		assert.NoError(t, err)
	})

	t.Run("creates commit when user answers yes", func(t *testing.T) {
		dir := initEmptyRepo(t)

		// create a file so there's something to commit
		err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test\n"), 0o600)
		require.NoError(t, err)

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		// verify no commits before
		hasCommits, err := gitSvc.HasCommits()
		require.NoError(t, err)
		assert.False(t, hasCommits)

		var stdout bytes.Buffer
		err = ensureRepoHasCommits(t.Context(), gitSvc, strings.NewReader("y\n"), &stdout, nil)
		require.NoError(t, err)

		// verify commit was created
		hasCommits, err = gitSvc.HasCommits()
		require.NoError(t, err)
		assert.True(t, hasCommits)

		// verify output
		assert.Contains(t, stdout.String(), "repository has no commits")
		assert.Contains(t, stdout.String(), "loopai needs at least one commit")
		assert.Contains(t, stdout.String(), "created initial commit")
	})

	t.Run("returns error when user answers no", func(t *testing.T) {
		dir := initEmptyRepo(t)

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		var stdout bytes.Buffer
		err = ensureRepoHasCommits(t.Context(), gitSvc, strings.NewReader("n\n"), &stdout, nil)
		require.Error(t, err)
		require.ErrorIs(t, err, git.ErrInitialCommitDeclined)
		assert.Contains(t, err.Error(), "no commits - please create initial commit manually")
	})

	t.Run("initial commit prompt reports input wait", func(t *testing.T) {
		dir := initEmptyRepo(t)
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		var stdout, titleOut bytes.Buffer
		titles := orca.NewWithOutput(true, "", config.ExecutorCodex, &titleOut, func() bool { return true })
		titles.OnPhase("", status.PhaseTask)
		titleOut.Reset()

		err = ensureRepoHasCommits(t.Context(), gitSvc, strings.NewReader("n\n"), &stdout, titles)

		require.Error(t, err)
		assert.Equal(t, "\x1b]0;loopai · waiting for input · codex\a"+
			"\x1b]0;◐ loopai · task · codex\a", titleOut.String())
	})

	t.Run("returns error on EOF", func(t *testing.T) {
		dir := initEmptyRepo(t)

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		var stdout bytes.Buffer
		err = ensureRepoHasCommits(t.Context(), gitSvc, strings.NewReader(""), &stdout, nil)
		require.Error(t, err)
		require.ErrorIs(t, err, git.ErrInitialCommitDeclined)
		assert.Contains(t, err.Error(), "no commits - please create initial commit manually")
	})

	t.Run("returns error when no files to commit", func(t *testing.T) {
		dir := initEmptyRepo(t)

		// no files created - empty repo

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		var stdout bytes.Buffer
		err = ensureRepoHasCommits(t.Context(), gitSvc, strings.NewReader("y\n"), &stdout, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "create initial commit")
	})

	t.Run("returns error when context canceled", func(t *testing.T) {
		dir := initEmptyRepo(t)

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		cancel() // cancel immediately

		var stdout bytes.Buffer
		err = ensureRepoHasCommits(ctx, gitSvc, strings.NewReader("y\n"), &stdout, nil)
		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestTasksOnlyModeBranchCreation(t *testing.T) {
	t.Run("tasks_only_creates_branch_for_plan", func(t *testing.T) {
		skipIfClaudeNotAvailable(t)
		configDir := t.TempDir() // isolate from global config

		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		err = os.Chdir(dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		// create plans dir and plan file, then commit them
		require.NoError(t, os.MkdirAll("docs/plans", 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "test-plan.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Test Plan\n\n## Tasks\n\n- [ ] task 1\n"), 0o600))

		// commit the plan file so branch creation doesn't fail due to uncommitted changes
		runGit(t, dir, "add", "docs/plans/test-plan.md")
		runGit(t, dir, "commit", "-m", "add test plan")

		// run with tasks-only mode in background
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		done := make(chan struct{})
		go func() {
			defer close(done)
			o := opts{TasksOnly: true, PlanFile: planPath, MaxIterations: 1, ConfigDir: configDir}
			_ = run(ctx, o)
		}()

		// verify branch was created (branch name derived from plan filename)
		require.Eventually(t, func() bool {
			gitSvc, err := git.NewService(dir, testColors().Info())
			if err != nil {
				return false
			}
			branch, err := gitSvc.CurrentBranch()
			return err == nil && branch == "test-plan"
		}, 3*time.Second, 100*time.Millisecond, "tasks-only mode should create branch for plan")

		cancel()
		<-done
	})

	t.Run("review_mode_does_not_create_branch", func(t *testing.T) {
		skipIfClaudeNotAvailable(t)
		configDir := t.TempDir() // isolate from global config

		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		err = os.Chdir(dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		// create plans dir and plan file, then commit them
		require.NoError(t, os.MkdirAll("docs/plans", 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "review-plan.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Review Plan\n"), 0o600))

		runGit(t, dir, "add", "docs/plans/review-plan.md")
		runGit(t, dir, "commit", "-m", "add review plan")

		// run with review mode, cancel immediately and wait for exit
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		o := opts{Review: true, PlanFile: planPath, MaxIterations: 1, ConfigDir: configDir}
		_ = run(ctx, o)

		// verify branch was NOT created (still on master) 24d70519 (fix: isolate TestTasksOnlyModeBranchCreation from global config)
		gitSvc, err := git.NewService(dir, testColors().Info())
		require.NoError(t, err)
		branch, err := gitSvc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "master", branch, "review mode should not create branch")
	})

	t.Run("external_only_mode_does_not_create_branch", func(t *testing.T) {
		skipIfClaudeNotAvailable(t)
		configDir := t.TempDir() // isolate from global config

		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		err = os.Chdir(dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		// create plans dir and plan file, then commit them
		require.NoError(t, os.MkdirAll("docs/plans", 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "external-plan.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# External Plan\n"), 0o600))

		runGit(t, dir, "add", "docs/plans/external-plan.md")
		runGit(t, dir, "commit", "-m", "add external plan")

		// run with external-only mode, cancel immediately and wait for exit
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		o := opts{ExternalOnly: true, PlanFile: planPath, MaxIterations: 1, ConfigDir: configDir}
		_ = run(ctx, o)

		// verify branch was NOT created (still on master) 24d70519 (fix: isolate TestTasksOnlyModeBranchCreation from global config)
		gitSvc, err := git.NewService(dir, testColors().Info())
		require.NoError(t, err)
		branch, err := gitSvc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "master", branch, "external-only mode should not create branch")
	})
}

func TestModeRequiresBranch(t *testing.T) {
	// tests the modeRequiresBranch helper function used for both branch creation and plan-move
	tests := []struct {
		mode     processor.Mode
		expected bool
	}{
		{processor.ModeFull, true},
		{processor.ModeTasksOnly, true},
		{processor.ModeReview, false},
		{processor.ModeCodexOnly, false},
		{processor.ModePlan, false},
	}

	for _, tc := range tests {
		t.Run(string(tc.mode), func(t *testing.T) {
			result := modeRequiresBranch(tc.mode)
			assert.Equal(t, tc.expected, result, "mode %s should return %v", tc.mode, tc.expected)
		})
	}
}

func TestModeCreatesBranch(t *testing.T) {
	// modeCreatesBranch gates whether --base-ref is validated as a branch base. it differs from
	// modeRequiresBranch on plan mode only, which is the whole point: plan creation runs in place
	// but hands off to an implementation run that does create a branch.
	tests := []struct {
		mode     processor.Mode
		expected bool
	}{
		{processor.ModeFull, true},
		{processor.ModeTasksOnly, true},
		{processor.ModePlan, true},
		{processor.ModeReview, false},
		{processor.ModeCodexOnly, false},
	}

	for _, tc := range tests {
		t.Run(string(tc.mode), func(t *testing.T) {
			assert.Equal(t, tc.expected, modeCreatesBranch(tc.mode), "mode %s should return %v", tc.mode, tc.expected)
		})
	}

	assert.True(t, modeCreatesBranch(processor.ModePlan) && !modeRequiresBranch(processor.ModePlan),
		"plan mode is the case that separates the two predicates")
}

func TestShouldMovePlan(t *testing.T) {
	// tests the shouldMovePlan predicate used to guard the plan move call.
	// all three conditions must be true: non-empty plan file, mode requires branch, and config opts in.
	tests := []struct {
		name     string
		req      executePlanRequest
		expected bool
	}{
		{
			name: "empty_plan_file",
			req: executePlanRequest{
				PlanFile: "",
				Mode:     processor.ModeFull,
				Config:   &config.Config{MovePlanOnCompletion: true},
			},
			expected: false,
		},
		{
			name: "mode_does_not_require_branch",
			req: executePlanRequest{
				PlanFile: "docs/plans/x.md",
				Mode:     processor.ModeReview,
				Config:   &config.Config{MovePlanOnCompletion: true},
			},
			expected: false,
		},
		{
			name: "move_plan_on_completion_false",
			req: executePlanRequest{
				PlanFile: "docs/plans/x.md",
				Mode:     processor.ModeFull,
				Config:   &config.Config{MovePlanOnCompletion: false},
			},
			expected: false,
		},
		{
			name: "all_conditions_true_full_mode",
			req: executePlanRequest{
				PlanFile: "docs/plans/x.md",
				Mode:     processor.ModeFull,
				Config:   &config.Config{MovePlanOnCompletion: true},
			},
			expected: true,
		},
		{
			name: "all_conditions_true_tasks_only",
			req: executePlanRequest{
				PlanFile: "docs/plans/x.md",
				Mode:     processor.ModeTasksOnly,
				Config:   &config.Config{MovePlanOnCompletion: true},
			},
			expected: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := shouldMovePlan(tc.req)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestStderrLog(t *testing.T) {
	// verify stderrLog has Print method with correct signature
	var log stderrLog
	log.Print("test %s %d", "message", 42)
}

func TestNotificationServiceCreation(t *testing.T) {
	t.Run("nil_service_when_no_channels", func(t *testing.T) {
		// run() creates notify service from config.NotifyParams.
		// with default config (no channels), notifySvc should be nil.
		// this is tested indirectly - existing tests call run() which now creates notifySvc.
		// nil service is nil-safe on Send(), so existing tests pass without changes.
		svc, err := notify.New(notify.Params{}, stderrLog{})
		require.NoError(t, err)
		assert.Nil(t, svc)
	})

	t.Run("error_on_misconfigured_channel", func(t *testing.T) {
		// missing required fields should return error (fail fast at startup)
		svc, err := notify.New(notify.Params{
			Channels: []string{"telegram"},
			// missing TelegramToken and TelegramChat
		}, stderrLog{})
		require.Error(t, err)
		assert.Nil(t, svc)
		assert.Contains(t, err.Error(), "telegram")
	})

	t.Run("nil_service_send_is_noop", func(t *testing.T) {
		// verify nil-safe Send doesn't panic
		var svc *notify.Service
		svc.Send(t.Context(), notify.Result{Status: "success"})
	})
}

func TestExecutePlanRequestHasNotifySvc(t *testing.T) {
	// verify the struct has NotifySvc field and it works with nil
	req := executePlanRequest{
		NotifySvc: nil,
	}
	assert.Nil(t, req.NotifySvc)

	// verify nil-safe call through the struct
	req.NotifySvc.Send(t.Context(), notify.Result{Status: "success"})
}

// writeExecutable writes content to path and makes it executable.
func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	err := os.WriteFile(path, []byte(content), 0o700) //nolint:gosec // test helper needs executable scripts
	require.NoError(t, err)
}

func cancelWhenPathExists(cancel context.CancelFunc, path string) {
	go func() {
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for {
			if _, err := os.Stat(path); err == nil {
				time.Sleep(20 * time.Millisecond)
				cancel()
				return
			}
			select {
			case <-ticker.C:
			case <-timer.C:
				cancel()
				return
			}
		}
	}()
}

func cancelWhenFileContains(cancel context.CancelFunc, path, marker string) {
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for {
			contents, err := os.ReadFile(path) //nolint:gosec // test-controlled temporary path
			if err == nil && strings.Contains(string(contents), marker) {
				cancel()
				return
			}
			select {
			case <-ticker.C:
			case <-timer.C:
				cancel()
				return
			}
		}
	}()
}

// runGit executes a git command in the given directory and fails the test on error.
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, out)
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v failed: %s", args, out)
	return string(out)
}

// setupTestRepo creates a test git repository with an initial commit.
func setupTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	runGit(t, dir, "init")
	runGit(t, dir, "checkout", "-B", "master")
	runGit(t, dir, "config", "user.email", "test@test.com")
	runGit(t, dir, "config", "user.name", "test")
	runGit(t, dir, "config", "commit.gpgsign", "false")

	readme := filepath.Join(dir, "README.md")
	err := os.WriteFile(readme, []byte("# Test\n"), 0o600)
	require.NoError(t, err)

	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "commit", "-m", "initial commit")

	return dir
}

// initEmptyRepo creates a git repo with no commits (for testing ensureRepoHasCommits).
func initEmptyRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init")
	runGit(t, dir, "checkout", "-B", "master")
	runGit(t, dir, "config", "user.email", "test@test.com")
	runGit(t, dir, "config", "user.name", "test")
	runGit(t, dir, "config", "commit.gpgsign", "false")
	return dir
}

func TestConfigDirCustomPath(t *testing.T) {
	t.Run("custom_config_dir_installs_defaults", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfgDir := filepath.Join(tmpDir, "custom-config")

		cfg, err := config.Load(cfgDir)
		require.NoError(t, err)
		assert.NotNil(t, cfg)

		// verify defaults were installed to the custom directory
		assert.FileExists(t, filepath.Join(cfgDir, "config"))
		assert.DirExists(t, filepath.Join(cfgDir, "prompts"))
		assert.DirExists(t, filepath.Join(cfgDir, "agents"))
	})

	t.Run("reset_with_custom_dir", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfgDir := filepath.Join(tmpDir, "reset-config")

		// first load to install defaults
		_, err := config.Load(cfgDir)
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(cfgDir, "config"))

		// reset with "y" answers to all prompts
		stdin := strings.NewReader("y\ny\ny\n")
		var stdout bytes.Buffer
		_, err = config.Reset(cfgDir, stdin, &stdout)
		require.NoError(t, err)
		// freshly installed defaults are skipped (already match), verify reset ran against custom dir
		assert.Contains(t, stdout.String(), cfgDir)
		assert.FileExists(t, filepath.Join(cfgDir, "config"))
		assert.DirExists(t, filepath.Join(cfgDir, "prompts"))
		assert.DirExists(t, filepath.Join(cfgDir, "agents"))
	})

	t.Run("run_reset_with_custom_dir", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfgDir := filepath.Join(tmpDir, "run-reset-config")

		// first load to install defaults
		_, err := config.Load(cfgDir)
		require.NoError(t, err)

		// exercise runReset directly with mock stdin/stdout
		stdin := strings.NewReader("y\ny\ny\n")
		var stdout bytes.Buffer
		err = runReset(cfgDir, stdin, &stdout)
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(cfgDir, "config"))
		assert.DirExists(t, filepath.Join(cfgDir, "prompts"))
		assert.DirExists(t, filepath.Join(cfgDir, "agents"))
	})
}

func TestDumpDefaults(t *testing.T) {
	t.Run("extracts_files_to_target_dir", func(t *testing.T) {
		tmpDir := filepath.Join(t.TempDir(), "defaults")
		err := dumpDefaults(tmpDir)
		require.NoError(t, err)

		// verify config exists
		assert.FileExists(t, filepath.Join(tmpDir, "config"))

		// verify specific prompt file exists
		assert.FileExists(t, filepath.Join(tmpDir, "prompts", "task.txt"))
		assert.FileExists(t, filepath.Join(tmpDir, "prompts", "external_claude_review.txt"))
		assert.FileExists(t, filepath.Join(tmpDir, "prompts", "external_claude_eval.txt"))
		assert.NoFileExists(t, filepath.Join(tmpDir, "prompts", "acp_chat.txt"), "the ACP chat prompt was removed")

		// verify specific agent file exists
		assert.FileExists(t, filepath.Join(tmpDir, "agents", "quality.txt"))
	})

	t.Run("config_has_raw_content", func(t *testing.T) {
		tmpDir := filepath.Join(t.TempDir(), "defaults")
		require.NoError(t, dumpDefaults(tmpDir))

		data, err := os.ReadFile(filepath.Join(tmpDir, "config")) //nolint:gosec // test
		require.NoError(t, err)
		assert.Contains(t, string(data), "claude_command")
		// raw content should have uncommented lines
		hasUncommented := false
		for line := range strings.SplitSeq(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
				hasUncommented = true
				break
			}
		}
		assert.True(t, hasUncommented, "config should have raw (uncommented) content")
	})

	t.Run("error_on_invalid_path", func(t *testing.T) {
		tmpDir := t.TempDir()
		blockingFile := filepath.Join(tmpDir, "blocker")
		require.NoError(t, os.WriteFile(blockingFile, []byte("file"), 0o600))

		err := dumpDefaults(filepath.Join(blockingFile, "sub"))
		require.Error(t, err)
	})
}

type recordingStatusClearer struct{ calls int }

func (r *recordingStatusClearer) Clear() { r.calls++ }

func TestRunMergeCommand(t *testing.T) {
	makeFeature := func(t *testing.T, dir string) *git.Service {
		t.Helper()
		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "feature")
		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		return svc
	}

	t.Run("happy path without worktree", func(t *testing.T) {
		dir := setupTestRepo(t)
		svc := makeFeature(t, dir)
		clearer := &recordingStatusClearer{}
		var output bytes.Buffer

		require.NoError(t, runMergeCommand(t.Context(), svc, "", closeoutTarget{}, clearer, &output))
		assert.Equal(t, "master", currentGitBranch(t, dir))
		assert.False(t, branchExists(t, dir, "feature"))
		assert.FileExists(t, filepath.Join(dir, "feature.txt"))
		assert.Equal(t, 1, clearer.calls)
		assert.Contains(t, output.String(), "feature into master (fast-forward)")
	})

	t.Run("command overrides configured squash and no-commit merge options", func(t *testing.T) {
		dir := setupTestRepo(t)
		svc := makeFeature(t, dir)
		runGit(t, dir, "checkout", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o600))
		runGit(t, dir, "add", "base.txt")
		runGit(t, dir, "commit", "-m", "advance base")
		runGit(t, dir, "config", "branch.master.mergeOptions", "--squash --no-commit")
		runGit(t, dir, "checkout", "feature")

		require.NoError(t, runMergeCommand(t.Context(), svc, "master", closeoutTarget{}, &recordingStatusClearer{}, io.Discard))
		assert.Equal(t, "feature\n", gitOutput(t, dir, "show", "master:feature.txt"))
		assert.Empty(t, strings.TrimSpace(gitOutput(t, dir, "status", "--porcelain")))
		assert.False(t, branchExists(t, dir, "feature"))
	})

	t.Run("happy path removes actual feature worktree", func(t *testing.T) {
		dir := setupTestRepo(t)
		mainSvc := makeFeature(t, dir)
		require.NoError(t, mainSvc.EnsureLocalGitignore())
		runGit(t, dir, "checkout", "master")
		worktreePath := filepath.Join(dir, ".loopai", "worktrees", "feature")
		runGit(t, dir, "worktree", "add", worktreePath, "feature")
		svc, err := git.NewService(worktreePath, noopLogger())
		require.NoError(t, err)
		clearer := &recordingStatusClearer{}

		require.NoError(t, runMergeCommand(t.Context(), svc, "master", closeoutTarget{}, clearer, io.Discard))
		assert.NoDirExists(t, worktreePath)
		assert.False(t, branchExists(t, dir, "feature"))
		assert.FileExists(t, filepath.Join(dir, "feature.txt"))
		assert.Equal(t, 1, clearer.calls)
	})

	t.Run("ignored files do not block linked worktree cleanup", func(t *testing.T) {
		dir := setupTestRepo(t)
		makeFeature(t, dir)
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".git", "info", "exclude"), []byte("artifact.tmp\n"), 0o600))
		runGit(t, dir, "checkout", "master")
		worktreePath := filepath.Join(t.TempDir(), "feature")
		runGit(t, dir, "worktree", "add", worktreePath, "feature")
		require.NoError(t, os.WriteFile(filepath.Join(worktreePath, "artifact.tmp"), []byte("generated\n"), 0o600))
		featureSvc, err := git.NewService(worktreePath, noopLogger())
		require.NoError(t, err)
		clearer := &recordingStatusClearer{}

		require.NoError(t, runMergeCommand(t.Context(), featureSvc, "master", closeoutTarget{}, clearer, io.Discard))
		assert.NoDirExists(t, worktreePath)
		assert.False(t, branchExists(t, dir, "feature"))
		assert.Equal(t, 1, clearer.calls)
	})

	t.Run("restores a third branch borrowed for linked worktree merge", func(t *testing.T) {
		dir := setupTestRepo(t)
		makeFeature(t, dir)
		runGit(t, dir, "checkout", "master")
		runGit(t, dir, "checkout", "-b", "develop")
		worktreePath := filepath.Join(t.TempDir(), "feature")
		runGit(t, dir, "worktree", "add", worktreePath, "feature")
		featureSvc, err := git.NewService(worktreePath, noopLogger())
		require.NoError(t, err)

		require.NoError(t, runMergeCommand(t.Context(), featureSvc, "master", closeoutTarget{}, &recordingStatusClearer{}, io.Discard))
		assert.Equal(t, "develop", currentGitBranch(t, dir))
		assert.NoDirExists(t, worktreePath)
		assert.False(t, branchExists(t, dir, "feature"))
		assert.Equal(t, "feature\n", gitOutput(t, dir, "show", "master:feature.txt"))
	})

	t.Run("restores detached HEAD borrowed for linked worktree merge", func(t *testing.T) {
		dir := setupTestRepo(t)
		makeFeature(t, dir)
		runGit(t, dir, "checkout", "--detach", "master")
		originalHead := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		worktreePath := filepath.Join(t.TempDir(), "feature")
		runGit(t, dir, "worktree", "add", worktreePath, "feature")
		featureSvc, err := git.NewService(worktreePath, noopLogger())
		require.NoError(t, err)

		require.NoError(t, runMergeCommand(t.Context(), featureSvc, "master", closeoutTarget{}, &recordingStatusClearer{}, io.Discard))
		assert.Empty(t, currentGitBranch(t, dir))
		assert.Equal(t, originalHead, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.NoDirExists(t, worktreePath)
		assert.False(t, branchExists(t, dir, "feature"))
		assert.Equal(t, "feature\n", gitOutput(t, dir, "show", "master:feature.txt"))
	})

	t.Run("reports an already merged branch accurately", func(t *testing.T) {
		dir := setupTestRepo(t)
		svc := makeFeature(t, dir)
		runGit(t, dir, "checkout", "master")
		runGit(t, dir, "merge", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o600))
		runGit(t, dir, "add", "base.txt")
		runGit(t, dir, "commit", "-m", "advance base")
		runGit(t, dir, "checkout", "feature")
		var output bytes.Buffer

		require.NoError(t, runMergeCommand(t.Context(), svc, "master", closeoutTarget{}, &recordingStatusClearer{}, &output))
		assert.Contains(t, output.String(), "feature into master (already up to date)")
		assert.False(t, branchExists(t, dir, "feature"))
	})

	t.Run("unrelated worktree at conventional path is preserved", func(t *testing.T) {
		dir := setupTestRepo(t)
		svc := makeFeature(t, dir)
		require.NoError(t, svc.EnsureLocalGitignore())
		worktreePath := filepath.Join(dir, ".loopai", "worktrees", "feature")
		runGit(t, dir, "branch", "unrelated", "master")
		runGit(t, dir, "worktree", "add", worktreePath, "unrelated")
		t.Cleanup(func() { _ = svc.RemoveWorktree(worktreePath) })

		require.NoError(t, runMergeCommand(t.Context(), svc, "master", closeoutTarget{}, &recordingStatusClearer{}, io.Discard))
		assert.DirExists(t, worktreePath)
		assert.Equal(t, "unrelated", currentGitBranch(t, worktreePath))
	})

	t.Run("dirty base worktree is refused before merge", func(t *testing.T) {
		dir := setupTestRepo(t)
		mainSvc := makeFeature(t, dir)
		require.NoError(t, mainSvc.EnsureLocalGitignore())
		runGit(t, dir, "checkout", "master")
		worktreePath := filepath.Join(dir, ".loopai", "worktrees", "feature")
		runGit(t, dir, "worktree", "add", worktreePath, "feature")
		t.Cleanup(func() { _ = mainSvc.RemoveWorktree(worktreePath) })
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("dirty base\n"), 0o600))
		featureSvc, err := git.NewService(worktreePath, noopLogger())
		require.NoError(t, err)
		clearer := &recordingStatusClearer{}

		err = runMergeCommand(t.Context(), featureSvc, "master", closeoutTarget{}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "clean base worktree")
		assert.Equal(t, "master", currentGitBranch(t, dir))
		assert.Equal(t, "feature", currentGitBranch(t, worktreePath))
		assert.True(t, branchExists(t, dir, "feature"))
		assert.Zero(t, clearer.calls)
	})

	t.Run("ignored base file that merge would overwrite is preserved", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("secret.env\n"), 0o600))
		runGit(t, dir, "add", ".gitignore")
		runGit(t, dir, "commit", "-m", "ignore local secret")
		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "secret.env"), []byte("feature version\n"), 0o600))
		runGit(t, dir, "add", "-f", "secret.env")
		runGit(t, dir, "commit", "-m", "feature adds secret path")
		mainSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		require.NoError(t, mainSvc.EnsureLocalGitignore())
		runGit(t, dir, "checkout", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "secret.env"), []byte("local ignored data\n"), 0o600))
		worktreePath := filepath.Join(dir, ".loopai", "worktrees", "feature")
		runGit(t, dir, "worktree", "add", worktreePath, "feature")
		t.Cleanup(func() { _ = mainSvc.RemoveWorktree(worktreePath) })
		featureSvc, err := git.NewService(worktreePath, noopLogger())
		require.NoError(t, err)
		clearer := &recordingStatusClearer{}

		err = runMergeCommand(t.Context(), featureSvc, "master", closeoutTarget{}, clearer, io.Discard)
		require.ErrorContains(t, err, "merge \"feature\" into \"master\" failed")
		content, readErr := os.ReadFile(filepath.Join(dir, "secret.env")) //nolint:gosec // test fixture
		require.NoError(t, readErr)
		assert.Equal(t, "local ignored data\n", string(content))
		assert.Equal(t, "master", currentGitBranch(t, dir))
		assert.Equal(t, "feature", currentGitBranch(t, worktreePath))
		assert.True(t, branchExists(t, dir, "feature"))
		assert.Zero(t, clearer.calls)
	})

	t.Run("dirty tree is refused", func(t *testing.T) {
		dir := setupTestRepo(t)
		svc := makeFeature(t, dir)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("dirty\n"), 0o600))
		clearer := &recordingStatusClearer{}

		err := runMergeCommand(t.Context(), svc, "master", closeoutTarget{}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "clean working tree")
		assert.Equal(t, "feature", currentGitBranch(t, dir))
		assert.True(t, branchExists(t, dir, "feature"))
		assert.Zero(t, clearer.calls)
	})

	t.Run("untracked files make tree dirty", func(t *testing.T) {
		dir := setupTestRepo(t)
		svc := makeFeature(t, dir)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "untracked.txt"), []byte("keep\n"), 0o600))
		clearer := &recordingStatusClearer{}

		err := runMergeCommand(t.Context(), svc, "master", closeoutTarget{}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "clean working tree")
		assert.Equal(t, "feature", currentGitBranch(t, dir))
		assert.True(t, branchExists(t, dir, "feature"))
		assert.Zero(t, clearer.calls)
	})

	t.Run("ignored file that checkout would overwrite is refused", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("secret.env\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "secret.env"), []byte("base version\n"), 0o600))
		runGit(t, dir, "add", ".gitignore")
		runGit(t, dir, "add", "-f", "secret.env")
		runGit(t, dir, "commit", "-m", "base secret fixture")
		runGit(t, dir, "checkout", "-b", "feature")
		runGit(t, dir, "rm", "secret.env")
		runGit(t, dir, "commit", "-m", "remove secret from feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "secret.env"), []byte("local ignored data\n"), 0o600))
		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		clearer := &recordingStatusClearer{}

		err = runMergeCommand(t.Context(), svc, "master", closeoutTarget{}, clearer, io.Discard)
		require.ErrorContains(t, err, "check out base branch")
		assert.Equal(t, "feature", currentGitBranch(t, dir))
		content, readErr := os.ReadFile(filepath.Join(dir, "secret.env")) //nolint:gosec // test fixture
		require.NoError(t, readErr)
		assert.Equal(t, "local ignored data\n", string(content))
		assert.True(t, branchExists(t, dir, "feature"))
		assert.Zero(t, clearer.calls)
	})

	t.Run("current branch equal to base is refused", func(t *testing.T) {
		dir := setupTestRepo(t)
		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		clearer := &recordingStatusClearer{}

		err = runMergeCommand(t.Context(), svc, "master", closeoutTarget{}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already the base branch")
		assert.Equal(t, "master", currentGitBranch(t, dir))
		assert.Zero(t, clearer.calls)
	})

	t.Run("conflict restores feature and keeps pill", func(t *testing.T) {
		dir := setupTestRepo(t)
		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("feature\n"), 0o600))
		runGit(t, dir, "commit", "-am", "feature change")
		runGit(t, dir, "checkout", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("base\n"), 0o600))
		runGit(t, dir, "commit", "-am", "base change")
		runGit(t, dir, "checkout", "feature")
		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		clearer := &recordingStatusClearer{}

		err = runMergeCommand(t.Context(), svc, "master", closeoutTarget{}, clearer, io.Discard)
		require.Error(t, err)
		require.ErrorIs(t, err, git.ErrMergeConflict)
		assert.Contains(t, err.Error(), "conflicted and was aborted")
		assert.Equal(t, "feature", currentGitBranch(t, dir))
		assert.True(t, branchExists(t, dir, "feature"))
		assert.Zero(t, clearer.calls)
		cmd := exec.Command("git", "status", "--porcelain")
		cmd.Dir = dir
		statusOutput, statusErr := cmd.Output()
		require.NoError(t, statusErr)
		assert.Empty(t, strings.TrimSpace(string(statusOutput)))
	})
}

func TestBuildPRTitleBody(t *testing.T) {
	writePlan := func(t *testing.T, root, name, content string) string {
		t.Helper()
		dir := filepath.Join(root, "docs", "plans", "completed")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}

	t.Run("plan found", func(t *testing.T) {
		root := t.TempDir()
		writePlan(t, root, "20260802-feature.md", "# A useful feature\n\n## Overview\n\nAdds the useful behavior.\n\n## Context\n\nDetails.\n")

		title, body, err := buildPRTitleBody(root, "docs/plans", "feature", git.DiffStats{Files: 3, Additions: 12, Deletions: 4})
		require.NoError(t, err)
		assert.Equal(t, "A useful feature", title)
		assert.Contains(t, body, "Adds the useful behavior.")
		assert.Contains(t, body, "- Files changed: 3")
		assert.Contains(t, body, "- Additions: 12")
		assert.Contains(t, body, "- Deletions: 4")
		assert.NotContains(t, body, "Details.")
	})

	t.Run("configured plans dir is used", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "plans", "completed")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "20260802-feature.md"),
			[]byte("# Custom dir feature\n\n## Overview\n\nLives outside docs/plans.\n"), 0o600))

		title, body, err := buildPRTitleBody(root, "plans", "feature", git.DiffStats{Files: 2})
		require.NoError(t, err)
		assert.Equal(t, "Custom dir feature", title)
		assert.Contains(t, body, "Lives outside docs/plans.")
	})

	t.Run("empty plans dir falls back to the default", func(t *testing.T) {
		root := t.TempDir()
		writePlan(t, root, "20260802-feature.md", "# Default dir feature\n\n## Overview\n\nStill found.\n")

		title, body, err := buildPRTitleBody(root, "", "feature", git.DiffStats{})
		require.NoError(t, err)
		assert.Equal(t, "Default dir feature", title)
		assert.Contains(t, body, "Still found.")
	})

	t.Run("plan missing", func(t *testing.T) {
		title, body, err := buildPRTitleBody(t.TempDir(), "docs/plans", "feature/missing", git.DiffStats{})
		require.NoError(t, err)
		assert.Equal(t, "feature/missing", title)
		assert.Equal(t, "## Changes\n\n- Files changed: 0\n- Additions: 0\n- Deletions: 0", body)
	})

	t.Run("plans dir outside the repository degrades to stats only", func(t *testing.T) {
		parent := t.TempDir()
		root := filepath.Join(parent, "repo")
		require.NoError(t, os.MkdirAll(root, 0o750))
		outside := filepath.Join(parent, "shared-plans", "completed")
		require.NoError(t, os.MkdirAll(outside, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(outside, "20260802-feature.md"),
			[]byte("# Out of tree feature\n\n## Overview\n\nUnreadable from the repository.\n"), 0o600))

		for _, plansDir := range []string{filepath.Join("..", "shared-plans"), filepath.Join(parent, "shared-plans")} {
			title, body, err := buildPRTitleBody(root, plansDir, "feature", git.DiffStats{Files: 2})
			require.NoError(t, err, plansDir)
			assert.Equal(t, "feature", title, plansDir)
			assert.Equal(t, "## Changes\n\n- Files changed: 2\n- Additions: 0\n- Deletions: 0", body, plansDir)
		}
	})

	t.Run("no Overview section", func(t *testing.T) {
		root := t.TempDir()
		writePlan(t, root, "feature.md", "# Feature without overview\n\n## Context\n\nOnly context.\n")

		title, body, err := buildPRTitleBody(root, "docs/plans", "feature", git.DiffStats{Files: 1})
		require.NoError(t, err)
		assert.Equal(t, "Feature without overview", title)
		assert.NotContains(t, body, "Only context.")
		assert.Contains(t, body, "- Files changed: 1")
	})

	t.Run("newest plan mentioning branch is fallback", func(t *testing.T) {
		root := t.TempDir()
		oldPath := writePlan(t, root, "old.md", "# Old plan\n\nReferences special-branch.\n")
		newPath := writePlan(t, root, "new.md", "# New plan\n\nReferences special-branch.\n")
		oldTime := time.Now().Add(-time.Hour)
		require.NoError(t, os.Chtimes(oldPath, oldTime, oldTime))
		newTime := time.Now()
		require.NoError(t, os.Chtimes(newPath, newTime, newTime))

		title, _, err := buildPRTitleBody(root, "docs/plans", "special-branch", git.DiffStats{})
		require.NoError(t, err)
		assert.Equal(t, "New plan", title)
	})

	t.Run("fallback requires a delimited branch name", func(t *testing.T) {
		root := t.TempDir()
		writePlan(t, root, "unrelated.md", "# Unrelated plan\n\nReferences prefix behavior, fix.release, fixfix, and authentication.\n")

		title, _, err := buildPRTitleBody(root, "docs/plans", "fix", git.DiffStats{})
		require.NoError(t, err)
		assert.Equal(t, "fix", title)
	})

	t.Run("associated symlinked plan is rejected without reading its target", func(t *testing.T) {
		root := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside.md")
		require.NoError(t, os.WriteFile(outside, []byte("# Secret title\n\n## Overview\n\nSecret body.\n"), 0o600))
		plansDir := filepath.Join(root, "docs", "plans", "completed")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		require.NoError(t, os.Symlink(outside, filepath.Join(plansDir, "20260802-feature.md")))

		title, body, err := buildPRTitleBody(root, "docs/plans", "feature", git.DiffStats{})
		require.ErrorContains(t, err, "symlink")
		assert.Empty(t, title)
		assert.Empty(t, body)
	})

	t.Run("oversized plan is rejected", func(t *testing.T) {
		root := t.TempDir()
		writePlan(t, root, "20260802-feature.md", strings.Repeat("x", int(maxPRPlanSize)+1))

		_, _, err := buildPRTitleBody(root, "docs/plans", "feature", git.DiffStats{})
		require.ErrorContains(t, err, "size limit")
	})

	t.Run("active exact plan beats completed textual fallback", func(t *testing.T) {
		root := t.TempDir()
		exactDir := filepath.Join(root, "docs", "plans")
		require.NoError(t, os.MkdirAll(exactDir, 0o750))
		exactPath := filepath.Join(exactDir, "20260802-special-branch.md")
		require.NoError(t, os.WriteFile(exactPath, []byte("# Exact active plan\n\n## Overview\n\nExact.\n"), 0o600))
		fallbackPath := writePlan(t, root, "newer.md", "# Newer fallback\n\nReferences special-branch.\n")
		oldTime := time.Now().Add(-time.Hour)
		require.NoError(t, os.Chtimes(exactPath, oldTime, oldTime))
		newTime := time.Now()
		require.NoError(t, os.Chtimes(fallbackPath, newTime, newTime))

		title, body, err := buildPRTitleBody(root, "docs/plans", "special-branch", git.DiffStats{})
		require.NoError(t, err)
		assert.Equal(t, "Exact active plan", title)
		assert.Contains(t, body, "Exact.")
	})

	t.Run("directory matching exact plan name is ignored", func(t *testing.T) {
		root := t.TempDir()
		completedDir := filepath.Join(root, "docs", "plans", "completed")
		require.NoError(t, os.MkdirAll(filepath.Join(completedDir, "20260802-feature.md"), 0o750))
		activeDir := filepath.Join(root, "docs", "plans")
		require.NoError(t, os.WriteFile(filepath.Join(activeDir, "20260802-feature.md"),
			[]byte("# Active feature plan\n\n## Overview\n\nSelected.\n"), 0o600))

		title, body, err := buildPRTitleBody(root, "docs/plans", "feature", git.DiffStats{})
		require.NoError(t, err)
		assert.Equal(t, "Active feature plan", title)
		assert.Contains(t, body, "Selected.")
	})

	t.Run("unrelated invalid plans do not block exact association", func(t *testing.T) {
		root := t.TempDir()
		writePlan(t, root, "20260802-feature.md", "# Feature plan\n\n## Overview\n\nSelected.\n")
		outside := filepath.Join(t.TempDir(), "outside.md")
		require.NoError(t, os.WriteFile(outside, []byte("# Secret\n"), 0o600))
		require.NoError(t, os.Symlink(outside,
			filepath.Join(root, "docs", "plans", "completed", "unrelated.md")))

		title, body, err := buildPRTitleBody(root, "docs/plans", "feature", git.DiffStats{})
		require.NoError(t, err)
		assert.Equal(t, "Feature plan", title)
		assert.Contains(t, body, "Selected.")
	})

	t.Run("unrelated invalid plans are skipped during textual fallback", func(t *testing.T) {
		root := t.TempDir()
		writePlan(t, root, "valid.md", "# Valid fallback\n\nReferences special-branch.\n")
		outside := filepath.Join(t.TempDir(), "outside.md")
		require.NoError(t, os.WriteFile(outside, []byte("# Secret\n"), 0o600))
		require.NoError(t, os.Symlink(outside,
			filepath.Join(root, "docs", "plans", "completed", "unrelated.md")))

		title, _, err := buildPRTitleBody(root, "docs/plans", "special-branch", git.DiffStats{})
		require.NoError(t, err)
		assert.Equal(t, "Valid fallback", title)
	})

	t.Run("newest exact plan wins", func(t *testing.T) {
		root := t.TempDir()
		oldPath := writePlan(t, root, "20260801-special-branch.md", "# Old exact\n")
		newPath := writePlan(t, root, "20260802-special-branch.md", "# New exact\n")
		oldTime := time.Now().Add(-time.Hour)
		require.NoError(t, os.Chtimes(oldPath, oldTime, oldTime))
		newTime := time.Now()
		require.NoError(t, os.Chtimes(newPath, newTime, newTime))

		title, _, err := buildPRTitleBody(root, "docs/plans", "special-branch", git.DiffStats{})
		require.NoError(t, err)
		assert.Equal(t, "New exact", title)
	})

	t.Run("progress header associates arbitrary branch override", func(t *testing.T) {
		root := t.TempDir()
		writePlan(t, root, "20260802-original-plan.md", "# Override plan\n\n## Overview\n\nExact association.\n")
		progressDir := filepath.Join(root, ".loopai", "progress")
		require.NoError(t, os.MkdirAll(progressDir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(progressDir, "progress-team-custom.txt"), []byte(
			"# Loopai Progress Log\nPlan: docs/plans/completed/20260802-original-plan.md\nBranch: team/custom\nMode: full\n"), 0o600))

		title, body, err := buildPRTitleBody(root, "docs/plans", "team/custom", git.DiffStats{})
		require.NoError(t, err)
		assert.Equal(t, "Override plan", title)
		assert.Contains(t, body, "Exact association.")
	})

	t.Run("progress association prefers completed copy over active copy", func(t *testing.T) {
		root := t.TempDir()
		activeDir := filepath.Join(root, "docs", "plans")
		require.NoError(t, os.MkdirAll(activeDir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(activeDir, "original-plan.md"),
			[]byte("# Active copy\n"), 0o600))
		writePlan(t, root, "original-plan.md", "# Completed copy\n\n## Overview\n\nFinished.\n")
		progressDir := filepath.Join(root, ".loopai", "progress")
		require.NoError(t, os.MkdirAll(progressDir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(progressDir, "progress-team-custom.txt"), []byte(
			"# Loopai Progress Log\nPlan: docs/plans/original-plan.md\nBranch: team/custom\nMode: full\n"), 0o600))

		title, body, err := buildPRTitleBody(root, "docs/plans", "team/custom", git.DiffStats{})
		require.NoError(t, err)
		assert.Equal(t, "Completed copy", title)
		assert.Contains(t, body, "Finished.")
	})

	t.Run("progress association outside the repository degrades to stats only", func(t *testing.T) {
		parent := t.TempDir()
		root := filepath.Join(parent, "repo")
		require.NoError(t, os.MkdirAll(root, 0o750))
		outside := filepath.Join(parent, "shared-plans")
		require.NoError(t, os.MkdirAll(outside, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(outside, "20260802-original-plan.md"),
			[]byte("# Out of tree feature\n\n## Overview\n\nUnreadable from the repository.\n"), 0o600))
		progressDir := filepath.Join(root, ".loopai", "progress")
		require.NoError(t, os.MkdirAll(progressDir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(progressDir, "progress-team-custom.txt"), []byte(
			"# Loopai Progress Log\nPlan: "+filepath.Join(outside, "20260802-original-plan.md")+
				"\nBranch: team/custom\nMode: full\n"), 0o600))

		// the branch lookup accepts this record, but PR metadata must still not read outside the repo
		title, body, err := buildPRTitleBody(root, "docs/plans", "team/custom", git.DiffStats{Files: 2})
		require.NoError(t, err)
		assert.Equal(t, "team/custom", title)
		assert.Equal(t, "## Changes\n\n- Files changed: 2\n- Additions: 0\n- Deletions: 0", body)
	})

	t.Run("branch basename does not select unrelated plan", func(t *testing.T) {
		root := t.TempDir()
		writePlan(t, root, "20260802-foo.md", "# Unrelated foo plan\n\n## Overview\n\nWrong plan.\n")

		title, body, err := buildPRTitleBody(root, "docs/plans", "feature/foo", git.DiffStats{})
		require.NoError(t, err)
		assert.Equal(t, "feature/foo", title)
		assert.NotContains(t, body, "Wrong plan.")
	})
}

func TestExecutePlan_DashboardStartupFailureDoesNotPersistPill(t *testing.T) {
	dir := setupTestRepo(t)
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	planPath := filepath.Join(dir, "docs", "plans", "dashboard-startup.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(planPath), 0o750))
	require.NoError(t, os.WriteFile(planPath, []byte("# Dashboard startup\n\n### Task 1: test\n\n- [ ] test\n"), 0o600))
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	port := listener.Addr().(*net.TCPAddr).Port

	binDir := t.TempDir()
	argvLog := filepath.Join(binDir, "argv.log")
	writeExecutable(t, filepath.Join(binDir, "cmux"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CMUX_ARGV_LOG\"\n")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	t.Setenv("CMUX_ARGV_LOG", argvLog)

	err = executePlan(t.Context(), opts{Serve: true, Host: "127.0.0.1", Port: port, NoColor: true}, executePlanRequest{
		PlanFile: planPath, Mode: processor.ModeFull, GitSvc: gitSvc,
		Config: &config.Config{}, Colors: testColors(), BaseRef: "master",
	})
	require.ErrorContains(t, err, "start dashboard")

	recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
	require.NoError(t, readErr)
	assert.Contains(t, string(recorded), "notify --title loopai")
	assert.NotContains(t, string(recorded), "set-status loopai failed")
	assert.Contains(t, string(recorded), "clear-status loopai")
}

// setupPRFeatureWithRemote returns a repository on branch feature with a GitHub origin whose pushes a
// git wrapper redirects to a local bare remote, the remote, and a service using that wrapper.
func setupPRFeatureWithRemote(t *testing.T) (string, string, *git.Service) {
	t.Helper()
	dir := setupTestRepo(t)
	remote := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, filepath.Dir(remote), "init", "--bare", remote)
	originURL := "https://github.com/acme/repo.git"
	runGit(t, dir, "remote", "add", "origin", originURL)
	runGit(t, dir, "checkout", "-b", "feature")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
	runGit(t, dir, "add", "feature.txt")
	runGit(t, dir, "commit", "-m", "feature")
	plansDir := filepath.Join(dir, "docs", "plans", "completed")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(plansDir, "20260802-feature.md"), []byte("# Feature PR\n\n## Overview\n\nImplements feature.\n"), 0o600))
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	t.Setenv("PR_TEST_REAL_GIT", realGit)
	t.Setenv("PR_TEST_REMOTE", remote)
	gitWrapper := filepath.Join(t.TempDir(), "git-wrapper")
	writeExecutable(t, gitWrapper, "#!/bin/sh\nif [ \"$1\" = push ]; then\n  refspec=$4\n  \"$PR_TEST_REAL_GIT\" push \"$PR_TEST_REMOTE\" \"$refspec\" || exit $?\n  branch=${refspec#refs/heads/}\n  branch=${branch%%:*}\n  \"$PR_TEST_REAL_GIT\" update-ref \"refs/remotes/origin/$branch\" \"$branch\" || exit $?\n  \"$PR_TEST_REAL_GIT\" config \"branch.$branch.remote\" origin || exit $?\n  \"$PR_TEST_REAL_GIT\" config \"branch.$branch.merge\" \"refs/heads/$branch\" || exit $?\n  exit 0\nfi\nexec \"$PR_TEST_REAL_GIT\" \"$@\"\n")
	svc, err := git.NewService(dir, noopLogger(), gitWrapper)
	require.NoError(t, err)
	return dir, remote, svc
}

func TestRunPRCommand(t *testing.T) {
	setupFeatureWithRemote := setupPRFeatureWithRemote

	t.Run("success prints only URL and clears pill", func(t *testing.T) {
		dir, remote, svc := setupFeatureWithRemote(t)
		writePRReport(t, dir, "20260802-feature.report.md", prReportFixture)
		runGit(t, dir, "add", "docs/plans/completed/20260802-feature.report.md")
		runGit(t, dir, "commit", "-m", "completion report")
		binDir := t.TempDir()
		argsLog := filepath.Join(binDir, "gh-args.log")
		bodyLog := filepath.Join(binDir, "gh-body.log")
		writeExecutable(t, filepath.Join(binDir, "gh"), "#!/bin/sh\nif [ \"$1\" = repo ]; then\n  printf '%s\\n' 'acme/repo'\n  exit 0\nfi\nprintf '%s\\n' \"$@\" > \"$GH_ARGS_LOG\"\ncat > \"$GH_BODY_LOG\"\nprintf '%s\\n' 'warning: 1 uncommitted change' >&2\nprintf '%s\\n' 'https://github.com/acme/repo/pull/42'\n")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("GH_ARGS_LOG", argsLog)
		t.Setenv("GH_BODY_LOG", bodyLog)
		clearer := &recordingStatusClearer{}
		var output bytes.Buffer

		require.NoError(t, runPRCommand(t.Context(), svc, "master", closeoutTarget{}, clearer, &output))
		assert.Equal(t, "https://github.com/acme/repo/pull/42\n", output.String())
		assert.Equal(t, 1, clearer.calls)
		assert.Equal(t, "feature", currentGitBranch(t, dir))
		assert.True(t, branchExists(t, dir, "feature"))
		args, err := os.ReadFile(argsLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, err)
		assert.Contains(t, string(args), "pr\ncreate\n--repo\nacme/repo\n--base\nmaster\n--head\nfeature\n--title\nFeature PR\n--body-file\n-\n")
		assert.NotContains(t, string(args), "Implements feature.", "the body must not be exposed in argv")
		body, readBodyErr := os.ReadFile(bodyLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readBodyErr)
		assert.Contains(t, string(body), "Delivered report-backed PRs.")
		assert.NotContains(t, string(body), "Implements feature.")
		assert.Contains(t, string(body), "## Merge danger")
		assert.Contains(t, string(body), "<details><summary>External review</summary>")
		assert.Contains(t, string(body), "<details><summary>Validation</summary>")
		localHead := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "feature"))
		assert.Equal(t, localHead, strings.TrimSpace(gitOutput(t, remote, "rev-parse", "refs/heads/feature")))
		assert.Equal(t, "origin/feature", strings.TrimSpace(gitOutput(t, dir, "rev-parse", "--abbrev-ref", "feature@{upstream}")))
	})

	t.Run("gh failure keeps pill", func(t *testing.T) {
		_, _, svc := setupFeatureWithRemote(t)
		binDir := t.TempDir()
		writeExecutable(t, filepath.Join(binDir, "gh"), "#!/bin/sh\nprintf '%s\\n' 'authentication required'\nexit 1\n")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		clearer := &recordingStatusClearer{}

		err := runPRCommand(t.Context(), svc, "master", closeoutTarget{}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "authentication required")
		assert.Zero(t, clearer.calls)
	})

	t.Run("oversized metadata fails before push", func(t *testing.T) {
		dir, remote, svc := setupFeatureWithRemote(t)
		planPath := filepath.Join(dir, "docs", "plans", "completed", "20260802-feature.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Feature PR\n\n## Overview\n\n"+
			strings.Repeat("x", maxPRBodyRunes)), 0o600))
		binDir := t.TempDir()
		invoked := filepath.Join(binDir, "invoked")
		writeExecutable(t, filepath.Join(binDir, "gh"), "#!/bin/sh\ntouch \"$GH_INVOKED\"\n")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("GH_INVOKED", invoked)
		clearer := &recordingStatusClearer{}

		err := runPRCommand(t.Context(), svc, "master", closeoutTarget{}, clearer, io.Discard)
		require.ErrorContains(t, err, "PR body exceeds")
		assert.NoFileExists(t, invoked)
		cmd := exec.Command("git", "rev-parse", "--verify", "refs/heads/feature")
		cmd.Dir = remote
		require.Error(t, cmd.Run(), "validation must happen before the branch is pushed")
		assert.Zero(t, clearer.calls)
	})

	t.Run("push failure does not invoke gh and keeps pill", func(t *testing.T) {
		dir := setupTestRepo(t)
		runGit(t, dir, "checkout", "-b", "feature")
		originURL := "https://github.com/acme/repo.git"
		runGit(t, dir, "remote", "add", "origin", originURL)
		realGit, err := exec.LookPath("git")
		require.NoError(t, err)
		t.Setenv("PR_TEST_REAL_GIT", realGit)
		gitWrapper := filepath.Join(t.TempDir(), "git-wrapper")
		writeExecutable(t, gitWrapper, "#!/bin/sh\nif [ \"$1\" = push ]; then printf '%s\\n' 'simulated push failure' >&2; exit 1; fi\nexec \"$PR_TEST_REAL_GIT\" \"$@\"\n")
		svc, err := git.NewService(dir, noopLogger(), gitWrapper)
		require.NoError(t, err)
		binDir := t.TempDir()
		invoked := filepath.Join(binDir, "invoked")
		writeExecutable(t, filepath.Join(binDir, "gh"), "#!/bin/sh\nif [ \"$1\" = repo ]; then\n  printf '%s\\n' 'acme/repo'\n  exit 0\nfi\ntouch \"$GH_INVOKED\"\n")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("GH_INVOKED", invoked)
		clearer := &recordingStatusClearer{}

		err = runPRCommand(t.Context(), svc, "master", closeoutTarget{}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "push PR branch")
		assert.NoFileExists(t, invoked)
		assert.Zero(t, clearer.calls)
	})

	for _, tc := range []struct {
		name      string
		configure func(t *testing.T, dir string)
	}{
		{name: "different pushurl is rejected", configure: func(t *testing.T, dir string) {
			runGit(t, dir, "remote", "set-url", "--add", "--push", "origin", "https://github.com/other/repo.git")
		}},
		{name: "different pushInsteadOf destination is rejected", configure: func(t *testing.T, dir string) {
			runGit(t, dir, "config", "url.https://github.com/other/repo.git.pushInsteadOf", "https://github.com/acme/repo.git")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupTestRepo(t)
			runGit(t, dir, "remote", "add", "origin", "https://github.com/acme/repo.git")
			runGit(t, dir, "checkout", "-b", "feature")
			tc.configure(t, dir)
			svc, err := git.NewService(dir, noopLogger())
			require.NoError(t, err)
			binDir := t.TempDir()
			invoked := filepath.Join(binDir, "invoked")
			writeExecutable(t, filepath.Join(binDir, "gh"), "#!/bin/sh\ntouch \"$GH_INVOKED\"\n")
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("GH_INVOKED", invoked)

			err = runPRCommand(t.Context(), svc, "master", closeoutTarget{}, &recordingStatusClearer{}, io.Discard)
			require.ErrorContains(t, err, "does not match PR repository")
			assert.NoFileExists(t, invoked)
		})
	}

	t.Run("invalid credentialed push URL is redacted", func(t *testing.T) {
		const credential = "secret-access-token"
		dir := setupTestRepo(t)
		runGit(t, dir, "remote", "add", "origin", "https://github.com/acme/repo.git")
		runGit(t, dir, "remote", "set-url", "--add", "--push", "origin",
			"https://"+credential+"@github.com/owner")
		runGit(t, dir, "checkout", "-b", "feature")
		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		binDir := t.TempDir()
		invoked := filepath.Join(binDir, "invoked")
		writeExecutable(t, filepath.Join(binDir, "gh"), "#!/bin/sh\ntouch \"$GH_INVOKED\"\n")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("GH_INVOKED", invoked)

		err = runPRCommand(t.Context(), svc, "master", closeoutTarget{}, &recordingStatusClearer{}, io.Discard)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), credential)
		assert.NoFileExists(t, invoked)
	})

	t.Run("non-GitHub origin is rejected before gh or push", func(t *testing.T) {
		dir := setupTestRepo(t)
		remote := filepath.Join(t.TempDir(), "origin.git")
		runGit(t, filepath.Dir(remote), "init", "--bare", remote)
		runGit(t, dir, "remote", "add", "origin", remote)
		runGit(t, dir, "checkout", "-b", "feature")
		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		binDir := t.TempDir()
		invoked := filepath.Join(binDir, "invoked")
		writeExecutable(t, filepath.Join(binDir, "gh"), "#!/bin/sh\ntouch \"$GH_INVOKED\"\n")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("GH_INVOKED", invoked)

		err = runPRCommand(t.Context(), svc, "master", closeoutTarget{}, &recordingStatusClearer{}, io.Discard)
		require.ErrorContains(t, err, "not a GitHub repository URL")
		assert.NoFileExists(t, invoked)
		cmd := exec.Command("git", "rev-parse", "--verify", "refs/heads/feature")
		cmd.Dir = remote
		require.Error(t, cmd.Run(), "branch must not be pushed before origin validation")
	})

	t.Run("missing gh has install hint", func(t *testing.T) {
		_, _, svc := setupFeatureWithRemote(t)
		t.Setenv("PATH", t.TempDir())
		clearer := &recordingStatusClearer{}

		err := runPRCommand(t.Context(), svc, "master", closeoutTarget{}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "install")
		assert.Zero(t, clearer.calls)
	})
}

func TestGitHubRepoSpec(t *testing.T) {
	tests := []struct {
		name, remote, want string
		wantErr            bool
	}{
		{name: "https", remote: "https://github.com/acme/repo.git", want: "acme/repo"},
		{name: "ssh shorthand", remote: "git@github.com:acme/repo.git", want: "acme/repo"},
		{name: "enterprise ssh", remote: "ssh://git@git.example.com/acme/repo.git", want: "git.example.com/acme/repo"},
		{name: "local path", remote: "/tmp/repo.git", wantErr: true},
		{name: "missing owner", remote: "https://github.com/repo.git", wantErr: true},
		{name: "nested path", remote: "https://gitlab.com/group/subgroup/repo.git", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := githubRepoSpec(tc.remote)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestGitHubRepoSpecErrorsDoNotExposeCredentials(t *testing.T) {
	const credential = "secret-access-token"
	_, err := githubRepoSpec("https://" + credential + "@github.com/owner")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), credential)
}

func currentGitBranch(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command("git", "branch", "--show-current")
	cmd.Dir = dir
	out, err := cmd.Output()
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}

func TestRunDispatchesMergeCloseoutBeforeExecutionDependencies(t *testing.T) {
	dir := setupTestRepo(t)
	runGit(t, dir, "checkout", "-b", "feature")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
	runGit(t, dir, "add", "feature.txt")
	runGit(t, dir, "commit", "-m", "feature")
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })
	t.Setenv("CMUX_WORKSPACE_ID", "")

	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config"),
		[]byte("pass_claude_md = true\n"), 0o600))
	err = run(t.Context(), opts{mergeSet: true, ConfigDir: configDir, NoColor: true})
	require.NoError(t, err)
	assert.Equal(t, "master", currentGitBranch(t, dir))
	assert.False(t, branchExists(t, dir, "feature"))
	assert.FileExists(t, filepath.Join(dir, "feature.txt"))
}

func TestRunClearsStaleCmuxStatusBeforeConfigFailure(t *testing.T) {
	binDir := t.TempDir()
	argvLog := filepath.Join(binDir, "cmux-argv.log")
	writeExecutable(t, filepath.Join(binDir, "cmux"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CMUX_ARGV_LOG\"\n")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	t.Setenv("CMUX_ARGV_LOG", argvLog)
	badConfigDir := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(badConfigDir, []byte("x"), 0o600))

	err := run(t.Context(), opts{ConfigDir: badConfigDir})
	require.ErrorContains(t, err, "load config")
	recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
	require.NoError(t, readErr)
	assert.Equal(t, "clear-status loopai\n", string(recorded))
}

func TestRunClearsStaleCmuxStatusBeforeFlagValidationFailure(t *testing.T) {
	binDir := t.TempDir()
	argvLog := filepath.Join(binDir, "cmux-argv.log")
	writeExecutable(t, filepath.Join(binDir, "cmux"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CMUX_ARGV_LOG\"\n")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	t.Setenv("CMUX_ARGV_LOG", argvLog)

	err := run(t.Context(), opts{Wait: -time.Second})
	require.ErrorContains(t, err, "--wait must be non-negative")
	recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
	require.NoError(t, readErr)
	assert.Equal(t, "clear-status loopai\n", string(recorded))
}

func TestRunWatchOnlyPreservesStaleCmuxStatus(t *testing.T) {
	tests := []struct {
		name           string
		configureWatch bool
	}{
		{name: "CLI watch directory"},
		{name: "configured watch directory", configureWatch: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			binDir := t.TempDir()
			argvLog := filepath.Join(binDir, "cmux-argv.log")
			writeExecutable(t, filepath.Join(binDir, "cmux"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CMUX_ARGV_LOG\"\n")
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
			t.Setenv("CMUX_ARGV_LOG", argvLog)

			watchDir := t.TempDir()
			configDir := t.TempDir()
			o := opts{Serve: true, Port: 0, ConfigDir: configDir, NoColor: true}
			if tc.configureWatch {
				require.NoError(t, os.WriteFile(filepath.Join(configDir, "config"),
					[]byte("watch_dirs = "+watchDir+"\n"), 0o600))
			} else {
				o.Watch = []string{watchDir}
			}

			ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
			defer cancel()
			require.NoError(t, run(ctx, o))

			_, err := os.Stat(argvLog)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestClearStaleCmuxStatusSkipsConfigUtilities(t *testing.T) {
	binDir := t.TempDir()
	argvLog := filepath.Join(binDir, "cmux-argv.log")
	writeExecutable(t, filepath.Join(binDir, "cmux"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CMUX_ARGV_LOG\"\n")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	t.Setenv("CMUX_ARGV_LOG", argvLog)

	for _, o := range []opts{
		{Init: true},
		{Reset: true},
		{DumpDefaults: filepath.Join(t.TempDir(), "defaults")},
		{GenAgents: true},
		// a detached run's child has no card of its own; the invoking workspace's pill is not its own
		{DetachedRun: "plan-20261022-120000-abcd", PlanFile: "plan.md"},
		// nor has its launcher, which returns once the child started
		{Detach: true, PlanFile: "plan.md"},
		// a --journal-dir run reports to its host through the journal and builds no reporter
		{JournalDir: "/tmp/journal", PlanFile: "plan.md"},
	} {
		clearStaleCmuxStatus(o)
	}
	_, err := os.Stat(argvLog)
	require.ErrorIs(t, err, os.ErrNotExist)

	clearStaleCmuxStatus(opts{Reset: true, PlanFile: "plan.md"})
	recorded, err := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
	require.NoError(t, err)
	assert.Equal(t, "clear-status loopai\n", string(recorded))
}

func TestHandleEarlyFlags(t *testing.T) {
	t.Run("no_flags_continues", func(t *testing.T) {
		done, err := handleEarlyFlags(opts{})
		require.NoError(t, err)
		assert.False(t, done)
	})

	t.Run("clear_outside_cmux_is_successful_noop", func(t *testing.T) {
		t.Setenv("CMUX_WORKSPACE_ID", "")
		output := captureStdout(t, func() {
			done, err := handleEarlyFlags(opts{Clear: true})
			require.NoError(t, err)
			assert.True(t, done)
		})
		assert.Contains(t, output, "not running inside cmux")
	})

	t.Run("clear_inside_cmux_runs_expected_command", func(t *testing.T) {
		binDir := t.TempDir()
		argvLog := filepath.Join(binDir, "argv.log")
		writeExecutable(t, filepath.Join(binDir, "cmux"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CMUX_ARGV_LOG\"\n")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		t.Setenv("CMUX_ARGV_LOG", argvLog)

		done, err := handleEarlyFlags(opts{Clear: true})
		require.NoError(t, err)
		assert.True(t, done)
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.Equal(t, "clear-status loopai\n", string(recorded))
	})

	t.Run("dump_defaults_exits", func(t *testing.T) {
		tmpDir := filepath.Join(t.TempDir(), "defaults")
		done, err := handleEarlyFlags(opts{DumpDefaults: tmpDir})
		require.NoError(t, err)
		assert.True(t, done)
		assert.FileExists(t, filepath.Join(tmpDir, "config"))
	})

	t.Run("dump_defaults_error", func(t *testing.T) {
		tmpDir := t.TempDir()
		blocker := filepath.Join(tmpDir, "blocker")
		require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))

		done, err := handleEarlyFlags(opts{DumpDefaults: filepath.Join(blocker, "sub")})
		require.Error(t, err)
		assert.True(t, done)
	})

	t.Run("init_error", func(t *testing.T) {
		tmpDir := t.TempDir()

		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(tmpDir))
		t.Cleanup(func() { require.NoError(t, os.Chdir(origDir)) })

		// create .git so repo root check passes
		require.NoError(t, os.Mkdir(filepath.Join(tmpDir, ".git"), 0o700))

		// make .loopai point to a file so MkdirAll fails
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, ".loopai"), []byte("x"), 0o600))

		done, err := handleEarlyFlags(opts{Init: true})
		require.Error(t, err)
		assert.True(t, done)
	})

	t.Run("init_creates_local_config", func(t *testing.T) {
		tmpDir := t.TempDir()
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(tmpDir))
		t.Cleanup(func() { require.NoError(t, os.Chdir(origDir)) })

		// create .git so repo root check passes
		require.NoError(t, os.Mkdir(filepath.Join(tmpDir, ".git"), 0o700))

		// legacy config must remain untouched and must not replace the new local config.
		legacyDir := filepath.Join(tmpDir, ".ralphex")
		require.NoError(t, os.Mkdir(legacyDir, 0o700))
		legacyConfig := []byte("claude_command = legacy\n")
		require.NoError(t, os.WriteFile(filepath.Join(legacyDir, "config"), legacyConfig, 0o600))

		done, err := handleEarlyFlags(opts{Init: true})
		require.NoError(t, err)
		assert.True(t, done)
		loopaiDir := filepath.Join(tmpDir, ".loopai")
		assert.DirExists(t, loopaiDir)
		assert.FileExists(t, filepath.Join(loopaiDir, "config"))
		assert.DirExists(t, filepath.Join(loopaiDir, "prompts"))
		assert.DirExists(t, filepath.Join(loopaiDir, "agents"))

		gotLegacyConfig, readErr := os.ReadFile(filepath.Join(legacyDir, "config")) //nolint:gosec // test file
		require.NoError(t, readErr)
		assert.Equal(t, legacyConfig, gotLegacyConfig)
	})

	t.Run("init_fails_outside_repo_root", func(t *testing.T) {
		tmpDir := t.TempDir()
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(tmpDir))
		t.Cleanup(func() { require.NoError(t, os.Chdir(origDir)) })

		// no .git - should fail
		done, err := handleEarlyFlags(opts{Init: true})
		require.Error(t, err)
		assert.True(t, done)
		assert.Contains(t, err.Error(), "must run from repository root")
	})

	t.Run("init_rejects_hg_repo_without_custom_backend", func(t *testing.T) {
		tmpDir := t.TempDir()
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(tmpDir))
		t.Cleanup(func() { require.NoError(t, os.Chdir(origDir)) })

		// a bare .hg marker is no longer a supported repository root.
		require.NoError(t, os.Mkdir(filepath.Join(tmpDir, ".hg"), 0o700))

		done, err := handleEarlyFlags(opts{Init: true})
		require.Error(t, err)
		assert.True(t, done)
		assert.Contains(t, err.Error(), "no .git directory found")
		assert.NoDirExists(t, filepath.Join(tmpDir, ".loopai"))
	})

	t.Run("init_works_with_custom_vcs_backend", func(t *testing.T) {
		// simulate custom VCS backend with a script that returns cwd as repo root.
		// no .git directory — validation goes through validateRepoRoot.
		tmpDir := t.TempDir()
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(tmpDir))
		t.Cleanup(func() { require.NoError(t, os.Chdir(origDir)) })

		// create a fake VCS script that outputs tmpDir as repo root
		fakeVCS := filepath.Join(t.TempDir(), "fake-vcs.sh")
		// resolve symlinks for consistent comparison (macOS /var -> /private/var)
		resolvedTmpDir, resolveErr := filepath.EvalSymlinks(tmpDir)
		require.NoError(t, resolveErr)
		writeExecutable(t, fakeVCS, "#!/bin/sh\necho "+resolvedTmpDir+"\n")

		cfgDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config"),
			[]byte("vcs_command = "+fakeVCS), 0o600))

		done, err := handleEarlyFlags(opts{Init: true, ConfigDir: cfgDir})
		require.NoError(t, err)
		assert.True(t, done)
		assert.DirExists(t, filepath.Join(tmpDir, ".loopai"))
	})

	t.Run("init_fails_with_custom_vcs_in_arbitrary_dir", func(t *testing.T) {
		// custom VCS backend configured but command fails — must reject
		tmpDir := t.TempDir()
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(tmpDir))
		t.Cleanup(func() { require.NoError(t, os.Chdir(origDir)) })

		// create a fake VCS script that exits with error (not a repo)
		fakeVCS := filepath.Join(t.TempDir(), "fake-vcs.sh")
		writeExecutable(t, fakeVCS, "#!/bin/sh\nexit 1\n")

		cfgDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config"),
			[]byte("vcs_command = "+fakeVCS), 0o600))

		done, err := handleEarlyFlags(opts{Init: true, ConfigDir: cfgDir})
		assert.True(t, done)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must run from repository root")
	})

	t.Run("init_fails_with_custom_vcs_empty_root", func(t *testing.T) {
		// custom VCS returns empty string — must reject
		tmpDir := t.TempDir()
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(tmpDir))
		t.Cleanup(func() { require.NoError(t, os.Chdir(origDir)) })

		// create a fake VCS script that outputs empty string
		fakeVCS := filepath.Join(t.TempDir(), "fake-vcs.sh")
		writeExecutable(t, fakeVCS, "#!/bin/sh\necho\n")

		cfgDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config"),
			[]byte("vcs_command = "+fakeVCS), 0o600))

		done, err := handleEarlyFlags(opts{Init: true, ConfigDir: cfgDir})
		assert.True(t, done)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must run from repository root")
	})

	t.Run("init_fails_with_custom_vcs_in_subdirectory", func(t *testing.T) {
		// custom VCS returns parent as root, but cwd is a subdirectory — must reject
		tmpDir := t.TempDir()
		subDir := filepath.Join(tmpDir, "sub")
		require.NoError(t, os.Mkdir(subDir, 0o700))
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(subDir))
		t.Cleanup(func() { require.NoError(t, os.Chdir(origDir)) })

		// create a fake VCS script that returns parent dir as root
		fakeVCS := filepath.Join(t.TempDir(), "fake-vcs.sh")
		resolvedTmpDir, resolveErr := filepath.EvalSymlinks(tmpDir)
		require.NoError(t, resolveErr)
		writeExecutable(t, fakeVCS, "#!/bin/sh\necho "+resolvedTmpDir+"\n")

		cfgDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config"),
			[]byte("vcs_command = "+fakeVCS), 0o600))

		done, err := handleEarlyFlags(opts{Init: true, ConfigDir: cfgDir})
		assert.True(t, done)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must run from repository root")
	})
}

func TestIsResetOnly(t *testing.T) {
	t.Run("reset_only", func(t *testing.T) {
		assert.True(t, isResetOnly(opts{Reset: true}))
	})

	t.Run("reset_with_plan_file", func(t *testing.T) {
		assert.False(t, isResetOnly(opts{Reset: true, PlanFile: "plan.md"}))
	})

	t.Run("reset_with_dump_defaults", func(t *testing.T) {
		assert.False(t, isResetOnly(opts{Reset: true, DumpDefaults: "/tmp/dir"}))
	})

	t.Run("reset_with_review", func(t *testing.T) {
		assert.False(t, isResetOnly(opts{Reset: true, Review: true}))
	})

	t.Run("reset_with_init", func(t *testing.T) {
		assert.False(t, isResetOnly(opts{Reset: true, Init: true}))
	})
}

func TestResolveVersion(t *testing.T) {
	t.Run("ldflags_set", func(t *testing.T) {
		orig := revision
		t.Cleanup(func() { revision = orig })
		revision = "v1.2.3-abc1234"
		assert.Equal(t, "v1.2.3-abc1234", resolveVersion())
	})

	t.Run("fallback_to_build_info", func(t *testing.T) {
		orig := revision
		t.Cleanup(func() { revision = orig })
		revision = "unknown"
		// in test context, debug.ReadBuildInfo returns (devel) module version
		// but VCS info should be available from the git repo
		v := resolveVersion()
		assert.NotEmpty(t, v)
	})
}

func TestPrepareWorktreeRunStartRef(t *testing.T) {
	dir := setupTestRepo(t)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)

	runGit(t, dir, "checkout", "-b", "previous-plan")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "previous-only.txt"), []byte("previous\n"), 0o600))
	runGit(t, dir, "add", "previous-only.txt")
	runGit(t, dir, "commit", "-m", "complete previous plan")
	previousHead := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
	runGit(t, dir, "checkout", "master")

	planPath := filepath.Join(dir, "docs", "plans", "stacked-next.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(planPath), 0o750))
	require.NoError(t, os.WriteFile(planPath, []byte("# Stacked next\n"), 0o600))
	runGit(t, dir, "add", "docs/plans/stacked-next.md")
	runGit(t, dir, "commit", "-m", "add next plan to source")
	sourceHead := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))

	wt, err := prepareWorktreeRun(opts{Worktree: true}, executePlanRequest{
		PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{}, Colors: testColors(),
		DefaultBranch: "master", WorktreeStartRef: "refs/heads/previous-plan", WtCleanup: &cleanupHolder{},
	}, "stacked-next")
	require.NoError(t, err)
	t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wt.path) })
	runGit(t, wt.path, "merge-base", "--is-ancestor", previousHead, "HEAD")
	cmd := exec.Command("git", "merge-base", "--is-ancestor", sourceHead, "HEAD")
	cmd.Dir = wt.path
	require.Error(t, cmd.Run(), "prepareWorktreeRunContext must thread the explicit ref into Git creation")
	assert.FileExists(t, filepath.Join(wt.path, "previous-only.txt"))
	assert.FileExists(t, filepath.Join(wt.path, "docs", "plans", "stacked-next.md"))
}

func TestPrepareWorktreeRunAutoCommit(t *testing.T) {
	t.Run("invalid_branch_is_rejected_before_source_mutation", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "valid.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Valid\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/valid.md")
		runGit(t, dir, "commit", "-m", "add valid plan")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Dirty\n"), 0o600))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		statusBefore := gitOutput(t, dir, "status", "--porcelain")
		_, err = prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
			BranchOverride: "bad branch",
		}, "bad branch")

		require.ErrorContains(t, err, `invalid plan branch "bad branch"`)
		assert.Equal(t, headBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.Equal(t, statusBefore, gitOutput(t, dir, "status", "--porcelain"))
		assert.NoDirExists(t, filepath.Join(dir, ".loopai"))
	})

	t.Run("reflog_shorthand_branch_is_rejected_before_source_mutation", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "valid.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Valid\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/valid.md")
		runGit(t, dir, "commit", "-m", "add valid plan")
		runGit(t, dir, "switch", "-c", "previous")
		runGit(t, dir, "switch", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Dirty\n"), 0o600))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		statusBefore := gitOutput(t, dir, "status", "--porcelain")
		_, err = prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
			BranchOverride: "@{-1}",
		}, "@{-1}")

		require.ErrorContains(t, err, `invalid plan branch "@{-1}"`)
		assert.Equal(t, headBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.Equal(t, statusBefore, gitOutput(t, dir, "status", "--porcelain"))
		assert.NoDirExists(t, filepath.Join(dir, ".loopai"))
	})

	t.Run("plan_branch_collision_is_rejected_before_source_mutation", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "collision.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Collision\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/collision.md")
		runGit(t, dir, "commit", "-m", "add collision plan")
		runGit(t, dir, "checkout", "-b", "collision")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Dirty\n"), 0o600))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		_, err = prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "collision")

		require.ErrorContains(t, err, "plan branch \"collision\" is already checked out here")
		assert.Equal(t, headBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.Contains(t, gitOutput(t, dir, "status", "--porcelain"), "README.md")
		assert.NoDirExists(t, filepath.Join(dir, ".loopai"))
	})

	t.Run("dirty_source_is_committed_and_merged_into_existing_plan_branch", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "existing-reuse.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Existing Reuse\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/existing-reuse.md")
		runGit(t, dir, "commit", "-m", "add existing reuse plan")
		runGit(t, dir, "switch", "-c", "existing-reuse")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "branch-only.txt"), []byte("preserve branch work\n"), 0o600))
		runGit(t, dir, "add", "branch-only.txt")
		runGit(t, dir, "commit", "-m", "existing plan work")
		runGit(t, dir, "switch", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Dirty\n"), 0o600))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		wt, err := prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "existing-reuse")

		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wt.path) })
		sourceHead := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		assert.NotEqual(t, headBefore, sourceHead)
		runGit(t, dir, "merge-base", "--is-ancestor", sourceHead, "existing-reuse")
		assert.Equal(t, "preserve branch work", strings.TrimSpace(gitOutput(t, wt.path, "show", "HEAD:branch-only.txt")))
		assert.Equal(t, "# Dirty", strings.TrimSpace(gitOutput(t, wt.path, "show", "HEAD:README.md")))
		assert.Empty(t, strings.TrimSpace(gitOutput(t, dir, "status", "--porcelain")))
	})

	t.Run("existing_plan_branch_conflict_is_rejected_before_source_auto_commit", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "existing-conflict.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Existing Conflict\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/existing-conflict.md")
		runGit(t, dir, "commit", "-m", "add conflict plan")
		runGit(t, dir, "switch", "-c", "existing-conflict")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("branch version\n"), 0o600))
		runGit(t, dir, "commit", "-am", "change README on plan branch")
		branchBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		runGit(t, dir, "switch", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("source version\n"), 0o600))
		runGit(t, dir, "commit", "-am", "change README on source branch")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("must remain uncommitted\n"), 0o600))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		sourceBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		statusBefore := gitOutput(t, dir, "status", "--porcelain")
		_, err = prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "existing-conflict")

		require.ErrorContains(t, err, "would conflict; merge or rebase the source changes into it")
		assert.Equal(t, sourceBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.Equal(t, branchBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "existing-conflict")))
		assert.Equal(t, statusBefore, gitOutput(t, dir, "status", "--porcelain"))
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "existing-conflict"))
	})

	t.Run("dirty_source_conflict_is_rejected_before_source_auto_commit", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "dirty-conflict.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Dirty Conflict\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/dirty-conflict.md")
		runGit(t, dir, "commit", "-m", "add dirty conflict plan")
		runGit(t, dir, "switch", "-c", "dirty-conflict")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("branch version\n"), 0o600))
		runGit(t, dir, "commit", "-am", "change README on plan branch")
		branchBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		runGit(t, dir, "switch", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("dirty source version\n"), 0o600))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		sourceBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		statusBefore := gitOutput(t, dir, "status", "--porcelain")
		_, err = prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "dirty-conflict")

		require.ErrorContains(t, err, "auto-committing the source changes")
		require.ErrorContains(t, err, "would conflict")
		assert.NotContains(t, err.Error(), "does not include current HEAD")
		assert.Equal(t, sourceBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.Equal(t, branchBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "dirty-conflict")))
		assert.Equal(t, statusBefore, gitOutput(t, dir, "status", "--porcelain"))
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "dirty-conflict"))
	})

	t.Run("existing_plan_branch_prediction_honors_cancellation", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "cancel-prediction.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Cancel Prediction\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/cancel-prediction.md")
		runGit(t, dir, "commit", "-m", "add cancellation plan")
		runGit(t, dir, "switch", "-c", "cancel-prediction")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "branch.txt"), []byte("branch\n"), 0o600))
		runGit(t, dir, "add", "branch.txt")
		runGit(t, dir, "commit", "-m", "advance plan branch")
		runGit(t, dir, "switch", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "source.txt"), []byte("source\n"), 0o600))
		runGit(t, dir, "add", "source.txt")
		runGit(t, dir, "commit", "-m", "advance source branch")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("must remain uncommitted\n"), 0o600))

		command := filepath.Join(t.TempDir(), "slow-git")
		writeExecutable(t, command, "#!/bin/sh\nif [ \"$1\" = merge-tree ]; then sleep 30; fi\nexec git \"$@\"\n")
		gitSvc, err := git.NewService(dir, noopLogger(), command)
		require.NoError(t, err)
		sourceBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		statusBefore := gitOutput(t, dir, "status", "--porcelain")
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()

		started := time.Now()
		_, err = prepareWorktreeRunContext(ctx, opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{VcsCommand: command},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "cancel-prediction")

		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Less(t, time.Since(started), 8*time.Second,
			"cancellation must stop well before the command's 30-second fixture delay")
		assert.Equal(t, sourceBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.Equal(t, statusBefore, gitOutput(t, dir, "status", "--porcelain"))
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "cancel-prediction"))
	})

	t.Run("existing_plan_branch_merge_honors_cancellation", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "cancel-merge.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Cancel Merge\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/cancel-merge.md")
		runGit(t, dir, "commit", "-m", "add cancellation plan")
		runGit(t, dir, "switch", "-c", "cancel-merge")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "branch.txt"), []byte("branch\n"), 0o600))
		runGit(t, dir, "add", "branch.txt")
		runGit(t, dir, "commit", "-m", "advance plan branch")
		branchBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		runGit(t, dir, "switch", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "source.txt"), []byte("source\n"), 0o600))
		runGit(t, dir, "add", "source.txt")
		runGit(t, dir, "commit", "-m", "advance source branch")

		marker := filepath.Join(t.TempDir(), "merge-started")
		command := filepath.Join(t.TempDir(), "slow-git")
		writeExecutable(t, command, fmt.Sprintf("#!/bin/sh\ncommand_name=$1\nif [ \"$1\" = -c ]; then command_name=$3; fi\nif [ \"$command_name\" = merge ]; then : > %q; sleep 30; fi\nexec git \"$@\"\n", marker))
		gitSvc, err := git.NewService(dir, noopLogger(), command)
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		errCh := make(chan error, 1)
		started := time.Now()
		go func() {
			_, runErr := prepareWorktreeRunContext(ctx, opts{Worktree: true}, executePlanRequest{
				PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{VcsCommand: command},
				Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
			}, "cancel-merge")
			errCh <- runErr
		}()

		require.Eventually(t, func() bool {
			_, statErr := os.Stat(marker)
			return statErr == nil
		}, 5*time.Second, 10*time.Millisecond)
		cancel()
		select {
		case err = <-errCh:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(8 * time.Second):
			t.Fatal("cancellation did not stop the source merge")
		}
		assert.Less(t, time.Since(started), 8*time.Second,
			"cancellation must stop well before the command's 30-second fixture delay")
		assert.Equal(t, branchBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "cancel-merge")))
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "cancel-merge"))
	})

	t.Run("case_mismatched_plan_path_reuses_existing_branch_after_auto_commit", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		actualPlanPath := filepath.Join(dir, "docs", "plans", "Add-Auth.md")
		require.NoError(t, os.WriteFile(actualPlanPath, []byte("# Add Auth\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/Add-Auth.md")
		runGit(t, dir, "commit", "-m", "add mixed-case plan")
		runGit(t, dir, "branch", "Add-Auth")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Dirty\n"), 0o600))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		userPlanPath := filepath.Join(dir, "docs", "plans", "add-auth.md")
		wt, err := prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: userPlanPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "add-auth")

		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wt.path) })
		sourceHead := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		assert.NotEqual(t, headBefore, sourceHead)
		runGit(t, dir, "merge-base", "--is-ancestor", sourceHead, "Add-Auth")
		assert.Equal(t, "# Dirty", strings.TrimSpace(gitOutput(t, wt.path, "show", "HEAD:README.md")))
	})

	t.Run("clean_source_is_no_op_and_still_creates_worktree", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "clean-source.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Clean Source\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/clean-source.md")
		runGit(t, dir, "commit", "-m", "add clean plan")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		wt, err := prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "clean-source")
		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wt.path) })
		assert.Equal(t, headBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.Equal(t, headBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "clean-source")))
		assert.DirExists(t, wt.path)
	})

	t.Run("commits_dirty_source_and_includes_plan_in_new_worktree", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "auto-commit.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Auto Commit\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Updated\n"), 0o600))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		req := executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}

		wt, err := prepareWorktreeRun(opts{Commit: true, Worktree: true}, req, "auto-commit")
		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wt.path) })
		assert.False(t, wt.planNeedsCommit, "auto-committed plan must not be copied and recommitted")

		headAfter := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "master"))
		assert.NotEqual(t, headBefore, headAfter)
		assert.Equal(t, headAfter, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "auto-commit")))
		assert.Equal(t, "auto-commit working tree before plan: auto-commit",
			strings.TrimSpace(gitOutput(t, dir, "log", "-1", "--format=%B", "master")))
		readme, readErr := os.ReadFile(filepath.Join(wt.path, "README.md"))
		require.NoError(t, readErr)
		assert.Equal(t, "# Updated\n", string(readme))
		planContents, readErr := os.ReadFile(wt.planFile)
		require.NoError(t, readErr)
		assert.Equal(t, "# Auto Commit\n", string(planContents))
		assert.Empty(t, strings.TrimSpace(gitOutput(t, dir, "status", "--porcelain")))
	})

	t.Run("commits_dirty_detached_head_and_creates_worktree_from_it", func(t *testing.T) {
		dir := setupTestRepo(t)
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		runGit(t, dir, "checkout", "--detach", headBefore)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "detached-auto-commit.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Detached Auto Commit\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Detached update\n"), 0o600))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		wt, err := prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "detached-auto-commit")
		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wt.path) })

		detachedHead := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		assert.NotEqual(t, headBefore, detachedHead)
		assert.Equal(t, "HEAD", strings.TrimSpace(gitOutput(t, dir, "rev-parse", "--abbrev-ref", "HEAD")))
		assert.Equal(t, headBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD^")))
		assert.Equal(t, detachedHead, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "detached-auto-commit")))
		assert.False(t, wt.planNeedsCommit)
		assert.Equal(t, "# Detached update", strings.TrimSpace(gitOutput(t, wt.path, "show", "HEAD:README.md")))
		assert.Equal(t, "# Detached Auto Commit", strings.TrimSpace(gitOutput(t, wt.path, "show", "HEAD:docs/plans/detached-auto-commit.md")))
	})

	t.Run("invalid_worktree_parent_preserves_source_and_creates_nothing", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "ignore-failure.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Ignore Failure\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/ignore-failure.md")
		runGit(t, dir, "commit", "-m", "add ignore failure plan")
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".loopai"), []byte("blocks directory\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Dirty\n"), 0o600))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		_, err = prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "ignore-failure")
		require.ErrorContains(t, err, "preflight worktree creation")
		assert.Equal(t, headBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.Contains(t, gitOutput(t, dir, "status", "--porcelain"), "README.md")
		assert.Empty(t, strings.TrimSpace(gitOutput(t, dir, "branch", "--list", "ignore-failure")))
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "ignore-failure"))
	})

	t.Run("case_only_plan_branch_collision_is_rejected_before_auto_commit", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "feature.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Feature\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/feature.md")
		runGit(t, dir, "commit", "-m", "add feature plan")
		runGit(t, dir, "branch", "-m", "Feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Dirty\n"), 0o600))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		_, err = prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "feature")

		require.ErrorContains(t, err, "plan branch \"feature\" is already checked out here")
		assert.Equal(t, headBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.Contains(t, gitOutput(t, dir, "status", "--porcelain"), "README.md")
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "feature"))
	})

	t.Run("outside_plan_is_rejected_before_auto_commit", func(t *testing.T) {
		dir := setupTestRepo(t)
		outsideDir := t.TempDir()
		planPath := filepath.Join(outsideDir, "outside-plan.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Outside Plan\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Dirty\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "staged.txt"), []byte("keep staged\n"), 0o600))
		runGit(t, dir, "add", "staged.txt")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		indexBefore := gitOutput(t, dir, "diff", "--cached", "--name-status")
		_, err = prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "outside-plan")
		require.ErrorContains(t, err, "outside repository")
		assert.Equal(t, headBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.Equal(t, indexBefore, gitOutput(t, dir, "diff", "--cached", "--name-status"))
		assert.Contains(t, gitOutput(t, dir, "status", "--porcelain"), "README.md")
		assert.Empty(t, strings.TrimSpace(gitOutput(t, dir, "branch", "--list", "outside-plan")))
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "outside-plan"))
	})

	t.Run("ignored_plan_is_rejected_before_auto_commit", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("docs/plans/ignored-plan.md\n"), 0o600))
		runGit(t, dir, "add", ".gitignore")
		runGit(t, dir, "commit", "-m", "ignore plan fixture")
		planPath := filepath.Join(dir, "docs", "plans", "ignored-plan.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Ignored Plan\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Dirty\n"), 0o600))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		_, err = prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "ignored-plan")
		require.ErrorContains(t, err, "ignored or otherwise unavailable to Git")
		assert.Equal(t, headBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.Contains(t, gitOutput(t, dir, "status", "--porcelain"), "README.md")
		assert.Empty(t, strings.TrimSpace(gitOutput(t, dir, "branch", "--list", "ignored-plan")))
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "ignored-plan"))
	})

	t.Run("runtime_plan_is_rejected_after_ignore_setup_before_auto_commit", func(t *testing.T) {
		dir := setupTestRepo(t)
		progressDir := filepath.Join(dir, ".loopai", "progress")
		require.NoError(t, os.MkdirAll(progressDir, 0o750))
		planPath := filepath.Join(progressDir, "runtime-plan.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Runtime Plan\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Dirty\n"), 0o600))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		_, err = prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "runtime-plan")

		require.ErrorContains(t, err, "preflight worktree creation after ignore setup")
		require.ErrorContains(t, err, "ignored or otherwise unavailable to Git")
		assert.Equal(t, headBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.Contains(t, gitOutput(t, dir, "status", "--porcelain"), "README.md")
		assert.Empty(t, strings.TrimSpace(gitOutput(t, dir, "branch", "--list", "runtime-plan")))
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "runtime-plan"))
	})

	t.Run("dangling_worktree_target_is_rejected_before_auto_commit", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "dangling-target.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Dangling Target\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/dangling-target.md")
		runGit(t, dir, "commit", "-m", "add dangling target plan")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Dirty\n"), 0o600))
		worktreesDir := filepath.Join(dir, ".loopai", "worktrees")
		require.NoError(t, os.MkdirAll(worktreesDir, 0o750))
		targetPath := filepath.Join(worktreesDir, "dangling-target")
		require.NoError(t, os.Symlink(filepath.Join(dir, "missing-worktree"), targetPath))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		_, err = prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "dangling-target")

		require.ErrorContains(t, err, "is a symlink, not a registered git worktree")
		assert.Equal(t, headBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.Contains(t, gitOutput(t, dir, "status", "--porcelain"), "README.md")
		assert.Empty(t, strings.TrimSpace(gitOutput(t, dir, "branch", "--list", "dangling-target")))
	})

	t.Run("concurrent_fresh_runs_ignore_each_others_worktrees", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		firstPlan := filepath.Join(plansDir, "parallel-one.md")
		secondPlan := filepath.Join(plansDir, "parallel-two.md")
		require.NoError(t, os.WriteFile(firstPlan, []byte("# Parallel One\n"), 0o600))
		require.NoError(t, os.WriteFile(secondPlan, []byte("# Parallel Two\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/parallel-one.md", "docs/plans/parallel-two.md")
		runGit(t, dir, "commit", "-m", "add parallel plans")

		firstSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		secondSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		type result struct {
			wt  worktreeRun
			err error
		}
		results := make(chan result, 2)
		start := make(chan struct{})
		launch := func(svc *git.Service, planPath, branch string) {
			<-start
			wt, prepareErr := prepareWorktreeRun(opts{Worktree: true}, executePlanRequest{
				PlanFile: planPath, GitSvc: svc, Config: &config.Config{},
				Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
			}, branch)
			results <- result{wt: wt, err: prepareErr}
		}
		go launch(firstSvc, firstPlan, "parallel-one")
		go launch(secondSvc, secondPlan, "parallel-two")
		close(start)

		for range 2 {
			res := <-results
			require.NoError(t, res.err)
			t.Cleanup(func() { _ = firstSvc.RemoveWorktree(res.wt.path) })
			assert.DirExists(t, res.wt.path)
		}
		assert.Empty(t, strings.TrimSpace(gitOutput(t, dir, "status", "--porcelain")))
	})

	t.Run("returns_commit_error_without_creating_worktree", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "blocked.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Blocked\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/blocked.md")
		runGit(t, dir, "commit", "-m", "add blocked plan")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Dirty\n"), 0o600))
		writeExecutable(t, filepath.Join(dir, ".git", "hooks", "pre-commit"), "#!/bin/sh\nexit 1\n")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		_, err = prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "blocked")
		require.ErrorContains(t, err, "auto-commit working tree")
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "blocked"))
	})

	t.Run("resume_does_not_auto_commit_source", func(t *testing.T) {
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "resume-no-commit.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Resume\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/resume-no-commit.md")
		runGit(t, dir, "commit", "-m", "add resume plan")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		wtPath, _, err := gitSvc.CreateWorktreeForPlan(planPath, "")
		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wtPath) })
		headBefore := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Still dirty\n"), 0o600))

		var wt worktreeRun
		output := captureStdout(t, func() {
			wt, err = prepareWorktreeRun(opts{Commit: true, Worktree: true}, executePlanRequest{
				PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
				Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
			}, "resume-no-commit")
		})
		require.NoError(t, err)
		assert.True(t, wt.resumed)
		assert.Contains(t, output, "warning: -c/--commit is ignored")
		assert.Contains(t, output, "resuming interrupted worktree "+wtPath)
		assert.Equal(t, headBefore, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
		assert.Contains(t, gitOutput(t, dir, "status", "--porcelain"), "README.md")
	})

	t.Run("resume_rejects_successor_missing_predecessor_tip", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planPath := filepath.Join(plansDir, "successor.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Successor\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/successor.md")
		runGit(t, dir, "commit", "-m", "add successor plan")
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		wtPath, _, err := gitSvc.CreateWorktreeForPlan(planPath, "")
		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wtPath) })

		runGit(t, dir, "checkout", "-b", "predecessor")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "predecessor.txt"), []byte("done\n"), 0o600))
		runGit(t, dir, "add", "predecessor.txt")
		runGit(t, dir, "commit", "-m", "complete predecessor")
		predecessorTip := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))

		_, err = prepareWorktreeRun(opts{Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{}, Colors: testColors(),
			DefaultBranch: "master", WorktreeStartRef: predecessorTip, ChainSuccessor: true,
			ChainPlanFiles: []string{filepath.Join(plansDir, "first.md"), planPath}, WtCleanup: &cleanupHolder{},
		}, "successor")
		require.ErrorContains(t, err, "does not contain required predecessor tip")
		assert.DirExists(t, wtPath, "stale resume target must be preserved for manual recovery")
	})
}

func TestRunWithWorktree(t *testing.T) {
	t.Run("creates_worktree_and_restores_cwd", func(t *testing.T) {
		skipIfClaudeNotAvailable(t)

		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		// resolve dir through symlinks (macOS /var → /private/var)
		resolvedDir, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)

		// create and commit plan file
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "wt-test.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# WT Test\n\n### Task 1: cancel\n\n- [ ] task 1\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/wt-test.md")
		runGit(t, dir, "commit", "-m", "add wt test plan")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		colors := testColors()
		cfg := &config.Config{WorktreeEnabled: true}
		wtCleanup := &cleanupHolder{}
		binDir := t.TempDir()
		argvLog := filepath.Join(binDir, "cmux-argv.log")
		writeExecutable(t, filepath.Join(binDir, "cmux"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CMUX_ARGV_LOG\"\n")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		t.Setenv("CMUX_ARGV_LOG", argvLog)

		// Cancel after setup so this exercises runner-abort cleanup rather than
		// cancellation-aware worktree creation.
		wtPath := filepath.Join(dir, ".loopai", "worktrees", "wt-test")
		ctx, cancel := context.WithCancel(t.Context())
		cancelWhenFileContains(cancel,
			filepath.Join(dir, ".git", "worktrees", "wt-test", "loopai-run.lock"), "pid=")
		defer cancel()

		err = runWithWorktree(ctx, opts{MaxIterations: 1, NoColor: true}, executePlanRequest{
			PlanFile: planPath, Mode: processor.ModeFull, GitSvc: gitSvc, Config: cfg,
			Colors: colors, DefaultBranch: "master", WtCleanup: wtCleanup,
		})
		// should fail with context canceled from the runner
		require.Error(t, err)

		// verify CWD restored to original (compare resolved paths due to macOS symlinks)
		cwd, cwdErr := os.Getwd()
		require.NoError(t, cwdErr)
		assert.Equal(t, resolvedDir, cwd, "cwd should be restored after runWithWorktree")

		// verify worktree directory cleaned up
		assert.NoDirExists(t, wtPath, "worktree should be removed after runWithWorktree")

		// verify branch was preserved (worktree creates the branch)
		assert.True(t, branchExists(t, dir, "wt-test"), "branch should be preserved after worktree removal")
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		output := string(recorded)
		assert.NotContains(t, output, "set-status loopai done")
		assert.NotContains(t, output, "set-status loopai failed")
		assert.Contains(t, output, "clear-status loopai", "an aborted run must perform full pill cleanup")
	})

	t.Run("populates_worktree_cleanup_ptr", func(t *testing.T) {
		skipIfClaudeNotAvailable(t)

		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		// create and commit plan file
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "wt-ptr.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# WT Ptr\n\n- [ ] task 1\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/wt-ptr.md")
		runGit(t, dir, "commit", "-m", "add wt ptr plan")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		colors := testColors()
		cfg := &config.Config{WorktreeEnabled: true}

		called := false
		wtCleanup := &cleanupHolder{fn: func() { called = true }}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_ = runWithWorktree(ctx, opts{MaxIterations: 1, NoColor: true}, executePlanRequest{
			PlanFile: planPath, Mode: processor.ModeFull, GitSvc: gitSvc, Config: cfg,
			Colors: colors, DefaultBranch: "master", WtCleanup: wtCleanup,
		})

		// the cleanup fn should have been overwritten by runWithWorktree
		assert.False(t, called, "original cleanup should not have been called (replaced by runWithWorktree)")
	})

	t.Run("worktree_creates_branch", func(t *testing.T) {
		skipIfClaudeNotAvailable(t)

		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		// create and commit plan file
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "wt-branch.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# WT Branch\n\n- [ ] task 1\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/wt-branch.md")
		runGit(t, dir, "commit", "-m", "add wt branch plan")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		colors := testColors()
		cfg := &config.Config{WorktreeEnabled: true}
		wtCleanup := &cleanupHolder{}

		ctx, cancel := context.WithCancel(t.Context())
		cancelWhenPathExists(cancel, filepath.Join(dir, ".loopai", "worktrees", "wt-branch", "docs", "plans", "wt-branch.md"))
		defer cancel()

		_ = runWithWorktree(ctx, opts{MaxIterations: 1, NoColor: true}, executePlanRequest{
			PlanFile: planPath, Mode: processor.ModeFull, GitSvc: gitSvc, Config: cfg,
			Colors: colors, DefaultBranch: "master", WtCleanup: wtCleanup,
		})

		// branch should be preserved after worktree cleanup
		assert.True(t, branchExists(t, dir, "wt-branch"), "branch should exist after worktree removal")
	})
}

func TestPrepareWorktreeRunOwnershipAndForceCleanup(t *testing.T) {
	setup := func(t *testing.T, name string) (string, string, *git.Service) {
		t.Helper()
		dir := setupTestRepo(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", name+".md")
		require.NoError(t, os.WriteFile(planPath, []byte("# "+name+"\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/"+name+".md")
		runGit(t, dir, "commit", "-m", "add "+name+" plan")
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		return dir, planPath, gitSvc
	}

	t.Run("fresh preparation returns with authoritative lock held", func(t *testing.T) {
		_, planPath, gitSvc := setup(t, "fresh-owned")
		holder := &cleanupHolder{}
		req := executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: holder,
		}
		wt, err := prepareWorktreeRunContext(t.Context(), opts{Worktree: true}, req, "fresh-owned")
		require.NoError(t, err)
		t.Cleanup(func() { removeWorktreeWithRunLock(gitSvc, wt.path, wt.releaseRunLock) })

		_, err = prepareWorktreeRunContext(t.Context(), opts{Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "fresh-owned")
		var busyErr *git.ErrWorktreeBusy
		require.ErrorAs(t, err, &busyErr)
		assert.DirExists(t, wt.path, "a losing contender must not remove the creator's active worktree")
	})

	t.Run("interrupted fresh preparation is recreated instead of resumed", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planPath := filepath.Join(plansDir, "interrupted-create.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Interrupted Create\n"), 0o600))
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		wtPath := filepath.Join(gitSvc.Root(), ".loopai", "worktrees", "interrupted-create")
		require.NoError(t, gitSvc.MarkWorktreePreparation(wtPath))
		runGit(t, dir, "worktree", "add", "-b", "interrupted-create", wtPath)
		assert.NoFileExists(t, filepath.Join(wtPath, "docs", "plans", "interrupted-create.md"))

		wt, err := prepareWorktreeRunContext(t.Context(), opts{Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "interrupted-create")
		require.NoError(t, err)
		t.Cleanup(func() { removeWorktreeWithRunLock(gitSvc, wt.path, wt.releaseRunLock) })
		assert.False(t, wt.resumed)
		assert.False(t, wt.planNeedsCommit)
		assert.FileExists(t, filepath.Join(wt.path, "docs", "plans", "interrupted-create.md"))
		assert.Equal(t, "# Interrupted Create",
			strings.TrimSpace(gitOutput(t, wt.path, "show", "HEAD:docs/plans/interrupted-create.md")))
		assert.Empty(t, strings.TrimSpace(gitOutput(t, wt.path, "status", "--porcelain")))
		marked, markerErr := gitSvc.HasWorktreePreparationMarker(wtPath)
		require.NoError(t, markerErr)
		assert.False(t, marked)
	})

	t.Run("fresh plan commit completes before preparation marker is cleared", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planPath := filepath.Join(plansDir, "marker-through-commit.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Marker Through Commit\n"), 0o600))
		markerObserved := filepath.Join(t.TempDir(), "marker-observed")
		hook := fmt.Sprintf("#!/bin/sh\nset -- %q/loopai-worktree-prepare-*.marker\n[ -f \"$1\" ] || exit 1\n: > %q\n", filepath.Join(dir, ".git"), markerObserved)
		writeExecutable(t, filepath.Join(dir, ".git", "hooks", "pre-commit"), hook)

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		wt, err := prepareWorktreeRunContext(t.Context(), opts{Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "marker-through-commit")
		require.NoError(t, err)
		t.Cleanup(func() { removeWorktreeWithRunLock(gitSvc, wt.path, wt.releaseRunLock) })

		assert.FileExists(t, markerObserved, "the commit hook must run while the durable marker exists")
		assert.False(t, wt.planNeedsCommit)
		assert.Equal(t, "# Marker Through Commit",
			strings.TrimSpace(gitOutput(t, wt.path, "show", "HEAD:docs/plans/marker-through-commit.md")))
		marked, markerErr := gitSvc.HasWorktreePreparationMarker(wt.path)
		require.NoError(t, markerErr)
		assert.False(t, marked)
	})

	t.Run("post-creation cleanup failure preserves preparation marker", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planPath := filepath.Join(plansDir, "failed-created-cleanup.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Failed Created Cleanup\n"), 0o600))
		writeExecutable(t, filepath.Join(dir, ".git", "hooks", "pre-commit"), "#!/bin/sh\nexit 1\n")
		command := filepath.Join(t.TempDir(), "git-with-failed-remove")
		writeExecutable(t, command, "#!/bin/sh\nif [ \"$1\" = worktree ] && [ \"$2\" = remove ]; then exit 86; fi\nexec git \"$@\"\n")

		gitSvc, err := git.NewService(dir, noopLogger(), command)
		require.NoError(t, err)
		cleanupSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		wtPath := filepath.Join(gitSvc.Root(), ".loopai", "worktrees", "failed-created-cleanup")
		t.Cleanup(func() {
			_ = cleanupSvc.RemoveWorktree(wtPath)
			_ = cleanupSvc.ClearWorktreePreparation(wtPath)
		})

		_, err = prepareWorktreeRunContext(t.Context(), opts{Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{VcsCommand: command},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "failed-created-cleanup")
		require.Error(t, err)
		require.ErrorContains(t, err, "commit plan in worktree")
		require.ErrorContains(t, err, "remove worktree after preparation error")
		assert.DirExists(t, wtPath)
		marked, markerErr := gitSvc.HasWorktreePreparationMarker(wtPath)
		require.NoError(t, markerErr)
		assert.True(t, marked, "a leftover target must remain marked for recovery")
	})

	t.Run("held lock is reported before mutable resume validation", func(t *testing.T) {
		dir, planPath, gitSvc := setup(t, "busy-before-validation")
		wtPath := filepath.Join(dir, ".loopai", "worktrees", "busy-before-validation")
		runGit(t, dir, "worktree", "add", wtPath, "-b", "different-branch")
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wtPath) })
		wtSvc, err := gitSvc.OpenWorktree(wtPath)
		require.NoError(t, err)
		release, err := wtSvc.AcquireWorktreeRunLock()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, release()) })

		_, err = prepareWorktreeRunContext(t.Context(), opts{Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "busy-before-validation")
		var busyErr *git.ErrWorktreeBusy
		require.ErrorAs(t, err, &busyErr)
		assert.NotContains(t, err.Error(), "expected branch")
	})

	t.Run("force cleanup removes fresh worktree", func(t *testing.T) {
		_, planPath, gitSvc := setup(t, "fresh-force-cleanup")
		holder := &cleanupHolder{}
		wt, err := prepareWorktreeRunContext(t.Context(), opts{Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: holder,
		}, "fresh-force-cleanup")
		require.NoError(t, err)

		holder.call()
		assert.NoDirExists(t, wt.path)
	})

	t.Run("force cleanup preserves and keeps ownership of resumed worktree", func(t *testing.T) {
		_, planPath, gitSvc := setup(t, "resume-force-cleanup")
		wtPath, _, err := gitSvc.CreateWorktreeForPlan(planPath, "")
		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wtPath) })
		holder := &cleanupHolder{}
		wt, err := prepareWorktreeRunContext(t.Context(), opts{Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: holder,
		}, "resume-force-cleanup")
		require.NoError(t, err)
		require.True(t, wt.resumed)

		holder.call()
		assert.DirExists(t, wtPath)
		wtSvc, openErr := gitSvc.OpenWorktree(wtPath)
		require.NoError(t, openErr)
		_, acquireErr := wtSvc.AcquireWorktreeRunLock()
		var busyErr *git.ErrWorktreeBusy
		require.ErrorAs(t, acquireErr, &busyErr,
			"forced cleanup must retain ownership until the process exits")

		wt.releaseRunLock()
		release, acquireErr := wtSvc.AcquireWorktreeRunLock()
		require.NoError(t, acquireErr, "normal cleanup must still release ownership")
		require.NoError(t, release())
	})

	t.Run("canceled force cleanup preserves worktree ownership", func(t *testing.T) {
		_, planPath, gitSvc := setup(t, "cleanup-lock-timeout")
		wt, err := prepareWorktreeRunContext(t.Context(), opts{Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "cleanup-lock-timeout")
		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wt.path) })

		releasePreparationLock, err := gitSvc.AcquireWorktreeCreationLock()
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		removeWorktreeWithRunLockContext(ctx, gitSvc, wt.path, wt.releaseRunLock)
		cancel()
		require.NoError(t, releasePreparationLock())

		assert.DirExists(t, wt.path, "timed-out cleanup must preserve the worktree")
		wtSvc, openErr := gitSvc.OpenWorktree(wt.path)
		require.NoError(t, openErr)
		_, acquireErr := wtSvc.AcquireWorktreeRunLock()
		var busyErr *git.ErrWorktreeBusy
		require.ErrorAs(t, acquireErr, &busyErr,
			"timed-out force cleanup must retain ownership until process death")

		wt.releaseRunLock()
		release, acquireErr := wtSvc.AcquireWorktreeRunLock()
		require.NoError(t, acquireErr)
		require.NoError(t, release())
	})

	t.Run("normal cleanup waits for preparation lock and removes worktree", func(t *testing.T) {
		_, planPath, gitSvc := setup(t, "cleanup-lock-wait")
		wt, err := prepareWorktreeRunContext(t.Context(), opts{Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "cleanup-lock-wait")
		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wt.path) })

		releasePreparationLock, err := gitSvc.AcquireWorktreeCreationLock()
		require.NoError(t, err)
		removed := make(chan struct{})
		go func() {
			removeWorktreeWithRunLock(gitSvc, wt.path, wt.releaseRunLock)
			close(removed)
		}()

		select {
		case <-removed:
			t.Fatal("normal cleanup returned before repository ownership was available")
		case <-time.After(100 * time.Millisecond):
		}
		assert.DirExists(t, wt.path)
		require.NoError(t, releasePreparationLock())
		select {
		case <-removed:
		case <-time.After(5 * time.Second):
			t.Fatal("normal cleanup did not resume after repository ownership became available")
		}
		assert.NoDirExists(t, wt.path)
	})

	t.Run("teardown never removes a successor worktree", func(t *testing.T) {
		_, planPath, gitSvc := setup(t, "teardown-handoff")
		req := func() executePlanRequest {
			return executePlanRequest{
				PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
				Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
			}
		}

		for range 5 {
			owner, err := prepareWorktreeRunContext(t.Context(), opts{Worktree: true}, req(), "teardown-handoff")
			require.NoError(t, err)
			removed := make(chan struct{})
			go func() {
				removeWorktreeWithRunLock(gitSvc, owner.path, owner.releaseRunLock)
				close(removed)
			}()

			successor, successorErr := prepareWorktreeRunContext(
				t.Context(), opts{Worktree: true}, req(), "teardown-handoff",
			)
			<-removed
			if successorErr != nil {
				var busyErr *git.ErrWorktreeBusy
				require.ErrorAs(t, successorErr, &busyErr)
				assert.NoDirExists(t, owner.path)
				continue
			}

			assert.DirExists(t, successor.path,
				"the old owner must not remove a worktree after ownership transfers")
			removeWorktreeWithRunLock(gitSvc, successor.path, successor.releaseRunLock)
		}
	})
}

func TestFinalizeWorktreePreparationReleaseFailure(t *testing.T) {
	injected := errors.New("injected preparation lock release failure")
	t.Run("fresh worktree is removed through serialized cleanup", func(t *testing.T) {
		var released, removed int
		err := finalizeWorktreePreparation(nil, "/tmp/fresh", func() { released++ }, func() error {
			return injected
		}, func(string) error {
			t.Fatal("locked rollback is only used for an earlier preparation error")
			return nil
		}, func() error { return nil }, func() {
			removed++
			released++
		})

		require.ErrorIs(t, err, injected)
		assert.Equal(t, 1, removed)
		assert.Equal(t, 1, released)
	})

	t.Run("resumed worktree is preserved and unlocked", func(t *testing.T) {
		var released, removed int
		err := finalizeWorktreePreparation(nil, "", func() { released++ }, func() error {
			return injected
		}, func(string) error { return nil }, func() error { return nil }, func() { removed++ })

		require.ErrorIs(t, err, injected)
		assert.Equal(t, 0, removed)
		assert.Equal(t, 1, released)
	})

	t.Run("failed rollback preserves interrupted preparation marker", func(t *testing.T) {
		removeErr := errors.New("injected worktree removal failure")
		var markerClears int
		err := finalizeWorktreePreparation(errors.New("injected preparation failure"), "/tmp/fresh",
			func() {}, func() error { return nil }, func(string) error { return removeErr }, func() error {
				markerClears++
				return nil
			}, func() {})

		require.ErrorIs(t, err, removeErr)
		assert.Equal(t, 0, markerClears,
			"a partial target that could not be removed must remain marked for recovery")
	})

	t.Run("rollback verifies target removal before clearing marker", func(t *testing.T) {
		target := t.TempDir()
		err, cleanupComplete := rollbackWorktreePreparationLocked(
			errors.New("injected preparation failure"), target, nil, func(string) error { return nil },
		)

		require.ErrorContains(t, err, "target still exists")
		assert.False(t, cleanupComplete)
	})
}

func TestRunWithWorktreeAutoResume(t *testing.T) {
	t.Run("accepts_case_mismatched_plan_path", func(t *testing.T) {
		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		actualPlanPath := filepath.Join(plansDir, "Resume-Mixed-Case.md")
		require.NoError(t, os.WriteFile(actualPlanPath, []byte("# Resume Mixed Case\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/Resume-Mixed-Case.md")
		runGit(t, dir, "commit", "-m", "add mixed-case resume plan")

		requestedPlanPath := filepath.Join(plansDir, "resume-mixed-case.md")
		if _, statErr := os.Stat(requestedPlanPath); os.IsNotExist(statErr) {
			t.Skip("case-mismatched input requires a case-insensitive filesystem")
		}
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		wtPath, _, err := gitSvc.CreateWorktreeForPlan(requestedPlanPath, "")
		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wtPath) })

		branch := gitSvc.EffectiveBranchName(requestedPlanPath, "")
		assert.Equal(t, "Resume-Mixed-Case", branch)
		wt, err := prepareWorktreeRun(opts{Worktree: true}, executePlanRequest{
			PlanFile: requestedPlanPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), WtCleanup: &cleanupHolder{},
		}, branch)
		require.NoError(t, err)
		assert.Equal(t, wtPath, wt.path)
		currentBranch, err := wt.gitSvc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "Resume-Mixed-Case", currentBranch)
	})

	// Superseded policy: an unregistered plain directory used to be refused and kept. It is
	// now discarded, because the observed way to produce one is a process outliving the run
	// and recreating loopai's own path after the worktree was removed, which left the plan
	// branch intact but unreachable. The shapes that are not loopai's to delete - a symlink,
	// a file, a directory carrying its own .git - are still refused, and those refusals are
	// covered by the sibling subtests below.
	t.Run("replaces_unregistered_directory_and_reuses_the_branch", func(t *testing.T) {
		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "resume-stale.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Resume Stale\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/resume-stale.md")
		runGit(t, dir, "commit", "-m", "add resume stale plan")

		wtPath := filepath.Join(dir, ".loopai", "worktrees", "resume-stale")
		require.NoError(t, os.MkdirAll(wtPath, 0o750))
		leftover := filepath.Join(wtPath, "Library", "cache.bin")
		require.NoError(t, os.MkdirAll(filepath.Dir(leftover), 0o750))
		require.NoError(t, os.WriteFile(leftover, []byte("stale\n"), 0o600))

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		wt, err := prepareWorktreeRun(opts{Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{WorktreeEnabled: true},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "resume-stale")
		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wt.path) })

		assert.False(t, wt.resumed)
		assert.NoFileExists(t, leftover, "the leftover must not be carried into the new checkout")
		registered, regErr := worktreePathRegistered(gitSvc, wt.path)
		require.NoError(t, regErr)
		assert.True(t, registered)
	})

	t.Run("rejects_foreign_repository_without_removing_it", func(t *testing.T) {
		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "resume-foreign.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Resume Foreign\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/resume-foreign.md")
		runGit(t, dir, "commit", "-m", "add resume foreign plan")

		wtPath := filepath.Join(dir, ".loopai", "worktrees", "resume-foreign")
		require.NoError(t, os.MkdirAll(filepath.Join(wtPath, "docs", "plans"), 0o750))
		runGit(t, wtPath, "init")
		runGit(t, wtPath, "checkout", "-B", "resume-foreign")
		runGit(t, wtPath, "config", "user.email", "test@test.com")
		runGit(t, wtPath, "config", "user.name", "test")
		runGit(t, wtPath, "config", "commit.gpgsign", "false")
		foreignPlan := filepath.Join(wtPath, "docs", "plans", "resume-foreign.md")
		require.NoError(t, os.WriteFile(foreignPlan, []byte("# Foreign Plan\n"), 0o600))
		runGit(t, wtPath, "add", "docs/plans/resume-foreign.md")
		runGit(t, wtPath, "commit", "-m", "foreign plan")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		_, err = prepareWorktreeRunContext(t.Context(), opts{Worktree: true}, executePlanRequest{
			PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{},
			Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		}, "resume-foreign")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a registered git worktree")
		assert.DirExists(t, wtPath, "foreign repositories must never be removed")
		assert.FileExists(t, foreignPlan)
	})

	t.Run("rejects_wrong_branch_without_removing_worktree", func(t *testing.T) {
		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "resume-branch.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Resume Branch\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/resume-branch.md")
		runGit(t, dir, "commit", "-m", "add resume branch plan")

		wtPath := filepath.Join(dir, ".loopai", "worktrees", "resume-branch")
		runGit(t, dir, "worktree", "add", wtPath, "-b", "different-branch")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wtPath) })
		err = runWithWorktree(t.Context(), opts{Worktree: true, NoColor: true}, executePlanRequest{
			PlanFile: planPath, Mode: processor.ModeFull, GitSvc: gitSvc,
			Config: &config.Config{WorktreeEnabled: true}, Colors: testColors(),
			DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), `expected branch "resume-branch", found "different-branch"`)
		assert.DirExists(t, wtPath, "branch mismatch must not remove the existing worktree")
	})

	t.Run("rejects_lock_contention_with_holder_pid", func(t *testing.T) {
		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "resume-busy.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Resume Busy\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/resume-busy.md")
		runGit(t, dir, "commit", "-m", "add resume busy plan")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		wtPath, _, err := gitSvc.CreateWorktreeForPlan(planPath, "")
		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wtPath) })
		wtSvc, err := gitSvc.OpenWorktree(wtPath)
		require.NoError(t, err)
		release, err := wtSvc.AcquireWorktreeRunLock()
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, release()) })

		err = runWithWorktree(t.Context(), opts{Worktree: true, NoColor: true}, executePlanRequest{
			PlanFile: planPath, Mode: processor.ModeFull, GitSvc: gitSvc,
			Config: &config.Config{WorktreeEnabled: true}, Colors: testColors(),
			DefaultBranch: "master", WtCleanup: &cleanupHolder{},
		})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "plan worktree "+wtPath+" is busy")
		assert.Contains(t, err.Error(), "loopai is already running in it")
		assert.Contains(t, err.Error(), fmt.Sprintf("pid=%d", os.Getpid()))
		assert.DirExists(t, wtPath, "a busy resume target must not be removed")
	})

	t.Run("preserves_dirty_worktree_on_failure", func(t *testing.T) {
		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "resume-preserve.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# Resume Preserve\n\n- [ ] no task section\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/resume-preserve.md")
		runGit(t, dir, "commit", "-m", "add resume preserve plan")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		wtPath, _, err := gitSvc.CreateWorktreeForPlan(planPath, "")
		require.NoError(t, err)
		t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wtPath) })

		dirtyPath := filepath.Join(wtPath, "unfinished.txt")
		require.NoError(t, os.WriteFile(dirtyPath, []byte("keep me"), 0o600))

		err = runWithWorktree(t.Context(), opts{
			Worktree: true, TasksOnly: true, MaxIterations: 1, NoColor: true,
		}, executePlanRequest{
			PlanFile: planPath, Mode: processor.ModeTasksOnly, GitSvc: gitSvc,
			Config: &config.Config{WorktreeEnabled: true}, Colors: testColors(),
			DefaultBranch: "master", BaseRef: "master", WtCleanup: &cleanupHolder{},
		})
		require.Error(t, err)
		assert.DirExists(t, wtPath)
		assert.FileExists(t, dirtyPath, "failed resume must preserve unfinished changes")
		wtSvc, openErr := gitSvc.OpenWorktree(wtPath)
		require.NoError(t, openErr)
		release, acquireErr := wtSvc.AcquireWorktreeRunLock()
		require.NoError(t, acquireErr, "failed-run cleanup must release the lock while preserving the worktree")
		require.NoError(t, release())
	})

	t.Run("removes_worktree_after_success", func(t *testing.T) {
		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "resume-complete.md")
		require.NoError(t, os.WriteFile(planPath, []byte(
			"# Resume Complete\n\n### Task 1: Done\n\n- [x] already complete\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/resume-complete.md")
		runGit(t, dir, "commit", "-m", "add resume complete plan")

		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		wtPath, _, err := gitSvc.CreateWorktreeForPlan(planPath, "")
		require.NoError(t, err)
		var setupTitleOut, executionTitleOut bytes.Buffer
		setupTitles := orca.NewWithOutput(true, "", config.ExecutorClaude, &setupTitleOut, func() bool { return true })
		require.NotNil(t, setupTitles)
		originalNewOrcaReporter := newOrcaReporter
		t.Cleanup(func() { newOrcaReporter = originalNewOrcaReporter })
		newOrcaReporter = func(enabled bool, planFile, executor string) *orca.Reporter {
			return orca.NewWithOutput(enabled, planFile, executor, &executionTitleOut, func() bool { return true })
		}

		fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
		writeExecutable(t, fakeClaude, `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"content_block_delta","delta":{"type":"text_delta","text":"<<<RALPHEX:ALL_TASKS_DONE>>>"}}'
printf '%s\n' '{"type":"result","result":""}'
`)
		binDir := t.TempDir()
		argvLog := filepath.Join(binDir, "cmux-argv.log")
		writeExecutable(t, filepath.Join(binDir, "cmux"), `#!/bin/sh
case "$*" in
  "set-status loopai done"*)
    if [ "$PWD" = "$CMUX_TEST_REPO" ] && [ ! -d "$CMUX_TEST_WORKTREE" ] && [ -f "$CMUX_TEST_COMPLETED_PLAN" ]; then
      printf '%s\n' final-after-cleanup >> "$CMUX_ARGV_LOG"
    else
      printf 'final-before-cleanup cwd=%s\n' "$PWD" >> "$CMUX_ARGV_LOG"
    fi
    ;;
esac
printf '%s\n' "$*" >> "$CMUX_ARGV_LOG"
`)
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		t.Setenv("CMUX_ARGV_LOG", argvLog)
		resolvedRepo, resolveErr := filepath.EvalSymlinks(dir)
		require.NoError(t, resolveErr)
		t.Setenv("CMUX_TEST_REPO", resolvedRepo)
		t.Setenv("CMUX_TEST_WORKTREE", wtPath)
		completedPlan := filepath.Join(dir, "docs", "plans", "completed", filepath.Base(planPath))
		t.Setenv("CMUX_TEST_COMPLETED_PLAN", completedPlan)

		err = runWithWorktree(t.Context(), opts{
			Worktree: true, TasksOnly: true, MaxIterations: 1, NoColor: true,
		}, executePlanRequest{
			PlanFile: planPath, Mode: processor.ModeTasksOnly, GitSvc: gitSvc,
			Config: &config.Config{
				WorktreeEnabled: true, ClaudeCommand: fakeClaude, MovePlanOnCompletion: true, Orca: true,
			}, Colors: testColors(),
			DefaultBranch: "master", BaseRef: "master", WtCleanup: &cleanupHolder{}, SetupTitles: setupTitles,
		})
		require.NoError(t, err)
		assert.Empty(t, setupTitleOut.String(),
			"worktree execution must quiesce the setup reporter without publishing idle")
		assert.True(t, strings.HasPrefix(executionTitleOut.String(), "\x1b]0;◐ loopai · task · claude\a"),
			"the execution reporter must publish working before taking ownership: %q", executionTitleOut.String())
		assert.True(t, strings.HasSuffix(executionTitleOut.String(), "\x1b]0;✳ loopai · done\a"),
			"the execution reporter's persistent success title must be the final title: %q", executionTitleOut.String())
		assert.NoDirExists(t, wtPath)
		assert.FileExists(t, completedPlan)
		assert.NoFileExists(t, planPath)
		assert.True(t, branchExists(t, dir, "resume-complete"), "successful resume preserves the feature branch")
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		output := string(recorded)
		assert.Contains(t, output, "final-after-cleanup",
			"the final/free pill must be published only after cwd restoration and worktree removal")
		assert.NotContains(t, output, "final-before-cleanup")
		statusPos := strings.LastIndex(output, "set-status loopai done in")
		clearPos := strings.LastIndex(output, "clear-status loopai")
		assert.Greater(t, statusPos, clearPos, "the final success pill must survive Stop: %s", output)
		assert.Contains(t, output, "workspace loading off --id loopai")
		assert.Contains(t, output, "clear-progress")
	})
}

func TestRunWithWorktreeServeKeepsPlanUntilDashboardStops(t *testing.T) {
	dir := setupTestRepo(t)
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	resolvedDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
	planPath := filepath.Join(dir, "docs", "plans", "serve-worktree.md")
	require.NoError(t, os.WriteFile(planPath, []byte(
		"# Serve Worktree\n\n### Task 1: Done\n\n- [x] already complete\n"), 0o600))
	runGit(t, dir, "add", "docs/plans/serve-worktree.md")
	runGit(t, dir, "commit", "-m", "add serve worktree plan")

	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	wtPath := filepath.Join(dir, ".loopai", "worktrees", "serve-worktree")
	fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
	writeExecutable(t, fakeClaude, `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"content_block_delta","delta":{"type":"text_delta","text":"<<<RALPHEX:ALL_TASKS_DONE>>>"}}'
printf '%s\n' '{"type":"result","result":""}'
`)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		done <- runWithWorktree(ctx, opts{
			Serve: true, Host: "127.0.0.1", Port: port, TasksOnly: true, MaxIterations: 1, NoColor: true,
		}, executePlanRequest{
			PlanFile: planPath, Mode: processor.ModeTasksOnly, GitSvc: gitSvc,
			Config: &config.Config{WorktreeEnabled: true, ClaudeCommand: fakeClaude}, Colors: testColors(),
			DefaultBranch: "master", BaseRef: "master", WtCleanup: &cleanupHolder{},
		})
	}()

	client := &http.Client{Timeout: 500 * time.Millisecond}
	planURL := fmt.Sprintf("http://127.0.0.1:%d/api/plan", port)
	require.Eventually(t, func() bool {
		cwd, cwdErr := os.Getwd()
		if cwdErr != nil || cwd != resolvedDir {
			return false
		}
		if _, statErr := os.Stat(wtPath); statErr != nil {
			return false
		}
		resp, getErr := client.Get(planURL)
		if getErr != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 5*time.Second, 20*time.Millisecond,
		"the completed dashboard must keep serving its plan after cwd restoration")

	resp, err := client.Get(planURL)
	require.NoError(t, err)
	body, readErr := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, readErr)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), "Serve Worktree")
	assert.DirExists(t, wtPath, "dashboard idle must retain the plan-bearing worktree")
	wtSvc, openErr := gitSvc.OpenWorktree(wtPath)
	require.NoError(t, openErr)
	_, acquireErr := wtSvc.AcquireWorktreeRunLock()
	var busyErr *git.ErrWorktreeBusy
	require.ErrorAs(t, acquireErr, &busyErr, "the run lock must remain held for the dashboard's lifetime")
	assert.Equal(t, os.Getpid(), busyErr.PID)

	// the header records the worktree copy the run ticks, so a watch-mode dashboard reads it
	// rather than the unticked main-checkout plan named on the Plan: line
	logs, globErr := filepath.Glob(filepath.Join(dir, ".loopai", "progress", "*.txt"))
	require.NoError(t, globErr)
	require.Len(t, logs, 1)
	logData, logErr := os.ReadFile(logs[0])
	require.NoError(t, logErr)
	resolvedWtPath, evalErr := filepath.EvalSymlinks(wtPath)
	require.NoError(t, evalErr)
	assert.Contains(t, string(logData), "Worktree plan: "+filepath.Join(resolvedWtPath, "docs", "plans", "serve-worktree.md")+"\n")

	cancel()
	select {
	case runErr := <-done:
		require.NoError(t, runErr)
	case <-time.After(5 * time.Second):
		t.Fatal("worktree dashboard did not stop after cancellation")
	}
	assert.NoDirExists(t, wtPath, "dashboard shutdown must run deferred worktree cleanup")
}

func TestResolveWorktreePlanFile(t *testing.T) {
	mainRoot := t.TempDir()
	worktreeRoot := t.TempDir()
	planPath := filepath.Join(mainRoot, "docs", "plans", "feature.md")

	assert.Equal(t, filepath.Join(worktreeRoot, "docs", "plans", "feature.md"),
		resolveWorktreePlanFile(planPath, mainRoot, worktreeRoot))
	assert.Equal(t, "docs/plans/feature.md",
		resolveWorktreePlanFile("docs/plans/feature.md", mainRoot, worktreeRoot))

	outside := filepath.Join(filepath.Dir(mainRoot), "outside.md")
	assert.Equal(t, outside, resolveWorktreePlanFile(outside, mainRoot, worktreeRoot))
}

func TestWorktreeMode_SkippedForNonBranchModes(t *testing.T) {
	// worktree mode guard: cfg.WorktreeEnabled && planFile != "" && modeRequiresBranch(mode)
	// for modes that don't require a branch, worktree should not be activated.
	// this is tested via modeRequiresBranch which already has coverage.
	// here we verify the guard condition explicitly.

	t.Run("worktree_skipped_for_review_mode", func(t *testing.T) {
		skipIfClaudeNotAvailable(t)

		dir := setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		require.NoError(t, os.MkdirAll("docs/plans", 0o750))
		planPath := filepath.Join(dir, "docs", "plans", "wt-skip.md")
		require.NoError(t, os.WriteFile(planPath, []byte("# WT Skip\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/wt-skip.md")
		runGit(t, dir, "commit", "-m", "add wt skip plan")

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		o := opts{Worktree: true, Review: true, PlanFile: planPath, MaxIterations: 1, NoColor: true, ConfigDir: t.TempDir()}
		_ = run(ctx, o)

		// no worktree directory should exist
		wtPath := filepath.Join(dir, ".loopai", "worktrees", "wt-skip")
		assert.NoDirExists(t, wtPath, "review mode should not create worktree")

		// should stay on master
		gitSvc, gitErr := git.NewService(dir, noopLogger())
		require.NoError(t, gitErr)
		branch, brErr := gitSvc.CurrentBranch()
		require.NoError(t, brErr)
		assert.Equal(t, "master", branch, "review mode should stay on master")
	})
}

func TestRunWithWorktree_UntrackedPlan(t *testing.T) {
	skipIfClaudeNotAvailable(t)

	dir := setupTestRepo(t)
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	resolvedDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)

	// create plan file but do NOT commit it (untracked)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
	planPath := filepath.Join(dir, "docs", "plans", "wt-untracked.md")
	require.NoError(t, os.WriteFile(planPath, []byte("# WT Untracked\n\n- [ ] task 1\n"), 0o600))

	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)

	colors := testColors()
	cfg := &config.Config{WorktreeEnabled: true}
	wtCleanup := &cleanupHolder{}

	ctx, cancel := context.WithCancel(t.Context())
	cancelWhenPathExists(cancel, filepath.Join(dir, ".loopai", "worktrees", "wt-untracked", "docs", "plans", "wt-untracked.md"))
	defer cancel()

	err = runWithWorktree(ctx, opts{MaxIterations: 1, NoColor: true}, executePlanRequest{
		PlanFile: planPath, Mode: processor.ModeFull, GitSvc: gitSvc, Config: cfg,
		Colors: colors, DefaultBranch: "master", WtCleanup: wtCleanup,
	})
	// should fail with context canceled from the runner, but plan should be committed on branch
	require.Error(t, err)

	// verify CWD restored
	cwd, cwdErr := os.Getwd()
	require.NoError(t, cwdErr)
	assert.Equal(t, resolvedDir, cwd, "cwd should be restored after runWithWorktree")

	// verify branch was created and plan was committed there
	assert.True(t, branchExists(t, dir, "wt-untracked"), "branch should exist")

	// verify worktree cleaned up
	wtPath := filepath.Join(dir, ".loopai", "worktrees", "wt-untracked")
	assert.NoDirExists(t, wtPath, "worktree should be removed")
}

func TestRunWithWorktree_CreateWorktreeError(t *testing.T) {
	dir := setupTestRepo(t)
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	// create plan file and commit it
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
	planPath := filepath.Join(dir, "docs", "plans", "wt-fail.md")
	require.NoError(t, os.WriteFile(planPath, []byte("# WT Fail\n"), 0o600))
	runGit(t, dir, "add", "docs/plans/wt-fail.md")
	runGit(t, dir, "commit", "-m", "add wt fail plan")

	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)

	// Pre-create a dangling symlink at the target to force a setup failure. A plain
	// unregistered directory is no longer a failure: loopai discards its own leftovers
	// and recreates the worktree, so it would not exercise this path any more.
	wtPath := filepath.Join(dir, ".loopai", "worktrees", "wt-fail")
	require.NoError(t, os.MkdirAll(filepath.Dir(wtPath), 0o750))
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing-worktree"), wtPath))

	colors := testColors()
	cfg := &config.Config{WorktreeEnabled: true}
	wtCleanup := &cleanupHolder{}

	err = runWithWorktree(t.Context(), opts{MaxIterations: 1, NoColor: true}, executePlanRequest{
		PlanFile: planPath, Mode: processor.ModeFull, GitSvc: gitSvc, Config: cfg,
		Colors: colors, DefaultBranch: "master", WtCleanup: wtCleanup,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a registered git worktree")
}

func TestRunWithWorktree_HandsOffFailureNotification(t *testing.T) {
	skipIfClaudeNotAvailable(t)

	// once setup succeeds and executePlan is entered, the downstream funnel owns the failure
	// banner. the handedOff gate is what stops runWithWorktree from raising a second one, so the
	// assertion is the notify *count* — with the gate broken every worktree failure double-banners.
	dir := setupTestRepo(t)
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	// plan with a checkbox but no "### Task N:" section parses to zero tasks, so executePlan
	// fails deterministically inside validation without ever reaching the executor
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
	planPath := filepath.Join(dir, "docs", "plans", "wt-once.md")
	require.NoError(t, os.WriteFile(planPath, []byte("# WT Once\n\n- [ ] task 1\n"), 0o600))
	runGit(t, dir, "add", "docs/plans/wt-once.md")
	runGit(t, dir, "commit", "-m", "add wt once plan")

	binDir := t.TempDir()
	argvLog := filepath.Join(binDir, "argv.log")
	wtPath := filepath.Join(dir, ".loopai", "worktrees", "wt-once")
	script := `#!/bin/sh
case "$*" in
  "set-status loopai failed"*)
    if [ "$PWD" = "$CMUX_TEST_REPO" ] && [ ! -d "$CMUX_TEST_WORKTREE" ]; then
      printf '%s\n' final-after-cleanup >> "$CMUX_ARGV_LOG"
    else
      printf 'final-before-cleanup cwd=%s\n' "$PWD" >> "$CMUX_ARGV_LOG"
    fi
    ;;
esac
printf '%s\n' "$*" >> "$CMUX_ARGV_LOG"
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "cmux"), []byte(script), 0o755)) //nolint:gosec // test fixture must be executable
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	t.Setenv("CMUX_ARGV_LOG", argvLog)
	resolvedRepo, resolveErr := filepath.EvalSymlinks(dir)
	require.NoError(t, resolveErr)
	t.Setenv("CMUX_TEST_REPO", resolvedRepo)
	t.Setenv("CMUX_TEST_WORKTREE", wtPath)

	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)

	err = runWithWorktree(t.Context(), opts{MaxIterations: 1, NoColor: true}, executePlanRequest{
		PlanFile: planPath, Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{WorktreeEnabled: true},
		Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{},
	})
	require.Error(t, err, "executePlan must fail so there is a failure to report")

	recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
	require.NoError(t, readErr, "the handed-off run must still reach the cmux CLI")
	assert.Contains(t, string(recorded), "final-after-cleanup",
		"the final/free failure pill must follow cwd restoration and worktree removal")
	assert.NotContains(t, string(recorded), "final-before-cleanup")
	assert.Equal(t, 1, strings.Count(string(recorded), "notify --title"),
		"exactly one funnel may banner a failure, got:\n%s", recorded)
	assert.Equal(t, 1, strings.Count(string(recorded), "set-status loopai failed"),
		"the handed-off failure must leave exactly one persistent failure pill, got:\n%s", recorded)
}

func TestRunWithWorktree_NotifiesSetupFailure(t *testing.T) {
	// worktree setup runs before executePlan creates its own reporter, so runWithWorktree must
	// raise the cmux banner and finish the predecessor Orca reporter for its own failures.
	dir := setupTestRepo(t)
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
	planPath := filepath.Join(dir, "docs", "plans", "wt-notify.md")
	require.NoError(t, os.WriteFile(planPath, []byte("# WT Notify\n"), 0o600))
	runGit(t, dir, "add", "docs/plans/wt-notify.md")
	runGit(t, dir, "commit", "-m", "add wt notify plan")

	// fake cmux binary recording argv, so the best-effort notify call becomes observable.
	// prepended to PATH rather than replacing it, git is still needed by the service below.
	binDir := t.TempDir()
	argvLog := filepath.Join(binDir, "argv.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + argvLog + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "cmux"), []byte(script), 0o755)) //nolint:gosec // test fixture must be executable
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")

	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)

	// dangling symlink at the target forces a setup failure; a plain unregistered
	// directory is discarded and recreated instead of failing.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai", "worktrees"), 0o750))
	require.NoError(t, os.Symlink(filepath.Join(dir, "missing-worktree"),
		filepath.Join(dir, ".loopai", "worktrees", "wt-notify")))
	var titleOut bytes.Buffer
	setupTitles := orca.NewWithOutput(true, "", config.ExecutorClaude, &titleOut, func() bool { return true })

	err = runWithWorktree(t.Context(), opts{MaxIterations: 1, NoColor: true}, executePlanRequest{
		PlanFile: planPath, Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{WorktreeEnabled: true},
		Colors: testColors(), DefaultBranch: "master", WtCleanup: &cleanupHolder{}, SetupTitles: setupTitles,
	})
	require.Error(t, err)
	assert.Equal(t, "\x1b]0;✳ loopai · failed\a", titleOut.String())

	recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
	require.NoError(t, readErr, "setup failure must reach the cmux CLI")
	assert.Contains(t, string(recorded), "notify")
	assert.Contains(t, string(recorded), "run failed")
	assert.NotContains(t, string(recorded), "set-status loopai failed",
		"setup failure occurs before execution and must not leave a persistent failure pill")
	assert.Contains(t, string(recorded), "wt-notify.md", "the notification body names the run")
}

// chdirTemp changes to a temporary directory and restores the original on cleanup.
func chdirTemp(t *testing.T) {
	t.Helper()
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(t.TempDir()))
	t.Cleanup(func() { _ = os.Chdir(origDir) })
}

func TestSetupProgressLogger(t *testing.T) {
	t.Run("creates_new_logger_when_not_provided", func(t *testing.T) {
		chdirTemp(t)

		colors := testColors()
		req := executePlanRequest{PlanFile: "test-plan.md", Mode: processor.ModeFull, Colors: colors}
		plr, err := setupProgressLogger(opts{NoColor: true}, req, "test-branch")
		require.NoError(t, err)
		defer plr.closeLog()

		assert.NotNil(t, plr.holder)
		assert.NotNil(t, plr.baseLog)
		assert.NotNil(t, plr.closeLog)
		assert.NotEmpty(t, plr.baseLog.Path())
	})

	t.Run("uses_provided_logger_and_holder", func(t *testing.T) {
		chdirTemp(t)

		colors := testColors()
		existingHolder := &status.PhaseHolder{}
		existingLog, err := progress.NewLogger(progress.Config{
			PlanFile: "pre-created.md", Mode: "full", Branch: "main", NoColor: true,
		}, colors, existingHolder)
		require.NoError(t, err)
		defer func() { _ = existingLog.Close() }()

		req := executePlanRequest{
			PlanFile:    "test-plan.md",
			Mode:        processor.ModeFull,
			Colors:      colors,
			ProgressLog: existingLog,
			PhaseHolder: existingHolder,
		}
		plr, err := setupProgressLogger(opts{NoColor: true}, req, "test-branch")
		require.NoError(t, err)

		assert.Equal(t, existingHolder, plr.holder, "should reuse provided holder")
		assert.Equal(t, existingLog, plr.baseLog, "should reuse provided logger")

		// closeLog should be a no-op (externally-owned logger)
		plr.closeLog()
	})

	t.Run("creates_holder_when_not_provided", func(t *testing.T) {
		chdirTemp(t)

		colors := testColors()
		req := executePlanRequest{PlanFile: "holder-test.md", Mode: processor.ModeReview, Colors: colors}
		plr, err := setupProgressLogger(opts{NoColor: true}, req, "main")
		require.NoError(t, err)
		defer plr.closeLog()

		assert.NotNil(t, plr.holder, "should create new holder when not provided")
	})

	t.Run("close_is_idempotent", func(t *testing.T) {
		chdirTemp(t)

		colors := testColors()
		req := executePlanRequest{PlanFile: "idempotent.md", Mode: processor.ModeFull, Colors: colors}
		plr, err := setupProgressLogger(opts{NoColor: true}, req, "main")
		require.NoError(t, err)

		// calling closeLog multiple times should not panic
		plr.closeLog()
		plr.closeLog()
	})
}

func TestSendNotification(t *testing.T) {
	t.Run("nil_service_is_noop", func(t *testing.T) {
		req := executePlanRequest{Mode: processor.ModeFull, PlanFile: "test.md"}
		// should not panic with nil NotifySvc
		sendNotification(req, "main", "5s", git.DiffStats{}, nil)
		sendNotification(req, "main", "5s", git.DiffStats{}, errors.New("test error"))
	})
}

func TestBuildNotifyResult(t *testing.T) {
	t.Run("success_result", func(t *testing.T) {
		req := executePlanRequest{
			Mode: processor.ModeFull, PlanFile: "plan.md",
			ExternalReview: externalReviewSelection{Resolved: true, Reviewers: []resolvedReviewer{
				{Provider: config.ExternalReviewToolCodex, Model: "gpt-5.5", Effort: "xhigh"},
				{Provider: config.ExternalReviewToolClaude, Model: "fable", Effort: "max", Spec: "fable:max"},
			}},
		}
		stats := git.DiffStats{Files: 3, Additions: 100, Deletions: 20}
		result := buildNotifyResult(req, "feature-branch", "1m30s", stats, nil)

		assert.Equal(t, "success", result.Status)
		assert.Equal(t, "full", result.Mode)
		assert.Equal(t, "plan.md", result.PlanFile)
		assert.Equal(t, "feature-branch", result.Branch)
		assert.Equal(t, "1m30s", result.Duration)
		assert.Equal(t, "codex (gpt-5.5:xhigh) → claude (fable:max)", result.ExternalReview)
		assert.Equal(t, 3, result.Files)
		assert.Equal(t, 100, result.Additions)
		assert.Equal(t, 20, result.Deletions)
		assert.Empty(t, result.Error)
	})

	t.Run("failure_result", func(t *testing.T) {
		req := executePlanRequest{Mode: processor.ModeReview, PlanFile: "review.md", ExternalReview: externalReviewSelection{Resolved: true}}
		result := buildNotifyResult(req, "main", "45s", git.DiffStats{}, errors.New("runner failed"))

		assert.Equal(t, "failure", result.Status)
		assert.Equal(t, "review", result.Mode)
		assert.Equal(t, "review.md", result.PlanFile)
		assert.Equal(t, "main", result.Branch)
		assert.Equal(t, "45s", result.Duration)
		assert.Equal(t, "runner failed", result.Error)
		assert.Empty(t, result.ExternalReview)
		assert.Zero(t, result.Files)
		assert.Zero(t, result.Additions)
		assert.Zero(t, result.Deletions)
	})

	t.Run("legacy_single_reviewer_is_omitted", func(t *testing.T) {
		req := executePlanRequest{
			Mode: processor.ModeFull,
			ExternalReview: externalReviewSelection{Resolved: true, Reviewers: []resolvedReviewer{{
				Provider: config.ExternalReviewToolCodex,
				Model:    "gpt-5.5",
				Effort:   "xhigh",
			}}},
		}

		result := buildNotifyResult(req, "main", "45s", git.DiffStats{}, nil)

		assert.Empty(t, result.ExternalReview)
	})
}

func TestDisplayStats(t *testing.T) {
	t.Run("with_diff_stats", func(t *testing.T) {
		chdirTemp(t)

		colors := testColors()
		holder := &status.PhaseHolder{}
		baseLog, err := progress.NewLogger(progress.Config{
			PlanFile: "stats-test.md", Mode: "full", Branch: "main", NoColor: true,
		}, colors, holder)
		require.NoError(t, err)
		defer func() { _ = baseLog.Close() }()

		req := executePlanRequest{PlanFile: "docs/plans/feature.md", Colors: colors}
		stats := git.DiffStats{Files: 5, Additions: 200, Deletions: 50}
		displayStats(req, baseLog, stats, "2m15s", "feature-branch", false, nil, finalizeResult{})
	})

	t.Run("without_diff_stats", func(t *testing.T) {
		chdirTemp(t)

		colors := testColors()
		holder := &status.PhaseHolder{}
		baseLog, err := progress.NewLogger(progress.Config{
			PlanFile: "no-stats.md", Mode: "full", Branch: "main", NoColor: true,
		}, colors, holder)
		require.NoError(t, err)
		defer func() { _ = baseLog.Close() }()

		req := executePlanRequest{Colors: colors}
		displayStats(req, baseLog, git.DiffStats{}, "30s", "main", false, nil, finalizeResult{})
	})

	t.Run("with_main_plan_file", func(t *testing.T) {
		chdirTemp(t)

		colors := testColors()
		holder := &status.PhaseHolder{}
		baseLog, err := progress.NewLogger(progress.Config{
			PlanFile: "main-plan.md", Mode: "full", Branch: "main", NoColor: true,
		}, colors, holder)
		require.NoError(t, err)
		defer func() { _ = baseLog.Close() }()

		req := executePlanRequest{
			PlanFile:     "worktree/docs/plans/feature.md",
			MainPlanFile: "docs/plans/feature.md",
			Colors:       colors,
		}
		displayStats(req, baseLog, git.DiffStats{Files: 1, Additions: 10, Deletions: 5}, "10s", "feature-wt", false, nil, finalizeResult{})
	})

	// plan-path display must reflect the actual location of the plan file:
	// completed/ path only when the move succeeded, original path when the move was
	// skipped or failed. The caller (executePlan) passes planMoved=true only after
	// a successful MovePlanToCompleted call, so this test drives the flag directly.
	t.Run("plan_path_reflects_plan_moved_flag", func(t *testing.T) {
		tests := []struct {
			name      string
			req       executePlanRequest
			planMoved bool
			wantPath  string
		}{
			{
				name: "moved_shows_completed_path",
				req: executePlanRequest{
					PlanFile: "docs/plans/feature.md",
					Mode:     processor.ModeFull,
					Config:   &config.Config{MovePlanOnCompletion: true},
				},
				planMoved: true,
				wantPath:  filepath.Join("docs", "plans", "completed", "feature.md"),
			},
			{
				name: "not_moved_shows_original_path",
				req: executePlanRequest{
					PlanFile: "docs/plans/feature.md",
					Mode:     processor.ModeFull,
					Config:   &config.Config{MovePlanOnCompletion: false},
				},
				planMoved: false,
				wantPath:  "docs/plans/feature.md",
			},
			{
				name: "worktree_chain_shows_execution_branch_archive",
				req: executePlanRequest{
					PlanFile:       "worktree/docs/plans/feature.md",
					MainPlanFile:   "docs/plans/feature.md",
					ChainPlanFiles: []string{"docs/plans/one.md", "docs/plans/feature.md"},
					Mode:           processor.ModeFull,
					Config:         &config.Config{MovePlanOnCompletion: true},
				},
				planMoved: true,
				wantPath:  filepath.Join("worktree", "docs", "plans", "completed", "feature.md"),
			},
			{
				name: "detached_run_shows_execution_branch_archive",
				req: executePlanRequest{
					PlanFile:           "worktree/docs/plans/feature.md",
					MainPlanFile:       "docs/plans/feature.md",
					ArchiveOnRunBranch: true,
					Mode:               processor.ModeFull,
					Config:             &config.Config{MovePlanOnCompletion: true},
				},
				planMoved: true,
				wantPath:  filepath.Join("worktree", "docs", "plans", "completed", "feature.md"),
			},
			{
				name: "worktree_run_shows_invoking_checkout_archive",
				req: executePlanRequest{
					PlanFile:     "worktree/docs/plans/feature.md",
					MainPlanFile: "docs/plans/feature.md",
					Mode:         processor.ModeFull,
					Config:       &config.Config{MovePlanOnCompletion: true},
				},
				planMoved: true,
				wantPath:  filepath.Join("docs", "plans", "completed", "feature.md"),
			},
			{
				name: "move_failed_shows_original_path",
				req: executePlanRequest{
					PlanFile: "docs/plans/feature.md",
					Mode:     processor.ModeFull,
					Config:   &config.Config{MovePlanOnCompletion: true},
				},
				planMoved: false,
				wantPath:  "docs/plans/feature.md",
			},
			{
				name: "review_mode_not_moved_shows_original_path",
				req: executePlanRequest{
					PlanFile: "docs/plans/feature.md",
					Mode:     processor.ModeReview,
					Config:   &config.Config{MovePlanOnCompletion: true},
				},
				planMoved: false,
				wantPath:  "docs/plans/feature.md",
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				chdirTemp(t)
				colors := testColors()
				holder := &status.PhaseHolder{}
				baseLog, err := progress.NewLogger(progress.Config{
					PlanFile: "x.md", Mode: "full", Branch: "main", NoColor: true,
				}, colors, holder)
				require.NoError(t, err)
				defer func() { _ = baseLog.Close() }()

				req := tc.req
				req.Colors = colors

				output := captureStdout(t, func() {
					displayStats(req, baseLog, git.DiffStats{}, "1s", "main", tc.planMoved, nil, finalizeResult{})
				})
				assert.Contains(t, output, "  plan: "+tc.wantPath+"\n")
			})
		}
	})

	t.Run("archive_incomplete_is_repeated_last", func(t *testing.T) {
		chdirTemp(t)
		colors := testColors()
		baseLog, err := progress.NewLogger(progress.Config{
			PlanFile: "x.md", Mode: "full", Branch: "main", NoColor: true,
		}, colors, &status.PhaseHolder{})
		require.NoError(t, err)
		defer func() { _ = baseLog.Close() }()

		req := executePlanRequest{PlanFile: "docs/plans/feature.md", Colors: colors}
		output := captureStdout(t, func() {
			displayStats(req, baseLog, git.DiffStats{}, "1s", "main", false, errors.New("move feature.md: hook rejected"), finalizeResult{})
		})
		assert.Contains(t, output, "plan archive incomplete: move feature.md: hook rejected")
		assert.Greater(t, strings.Index(output, "plan archive incomplete"), strings.Index(output, "progress log:"),
			"the incomplete note must come after the plan/branch/progress lines")
	})
}

// recordingWarner captures archive warnings that moveCompletedPlan routes to the progress log.
type recordingWarner struct{ msgs []string }

func (w *recordingWarner) Warn(format string, args ...any) {
	w.msgs = append(w.msgs, fmt.Sprintf(format, args...))
}

func TestDisplayMeta(t *testing.T) {
	tests := []struct {
		name, planFile, branch, progressPath string
		indent                               int
		wantContains                         []string
		wantNotContains                      []string
	}{
		{name: "no_indent_with_plan", indent: 0, planFile: "docs/plans/feature.md", branch: "feature-branch",
			progressPath: ".loopai/progress/progress-feature.txt",
			wantContains: []string{"plan: docs/plans/feature.md", "branch: feature-branch", "progress log: .loopai/progress/progress-feature.txt"}},
		{name: "indented_with_plan", indent: 2, planFile: "docs/plans/feature.md", branch: "main",
			progressPath: ".loopai/progress/progress-feature.txt",
			wantContains: []string{"  plan: docs/plans/feature.md", "  branch: main", "  progress log: .loopai/progress/progress-feature.txt"}},
		{name: "no_plan_file", indent: 0, planFile: "", branch: "develop",
			progressPath:    ".loopai/progress/progress.txt",
			wantContains:    []string{"branch: develop", "progress log: .loopai/progress/progress.txt"},
			wantNotContains: []string{"plan:"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			colors := testColors()
			var buf bytes.Buffer

			displayMeta(&buf, colors, tc.indent, tc.planFile, tc.branch, tc.progressPath)

			out := buf.String()
			for _, want := range tc.wantContains {
				assert.Contains(t, out, want)
			}
			for _, notWant := range tc.wantNotContains {
				assert.NotContains(t, out, notWant)
			}
		})
	}
}

func TestKeepDashboardAlive(t *testing.T) {
	t.Run("noop_when_serve_disabled", func(t *testing.T) {
		colors := testColors()
		req := executePlanRequest{Colors: colors}
		closeCalled := false
		closeLog := func() { closeCalled = true }

		keepDashboardAlive(t.Context(), opts{Serve: false}, req, closeLog)
		assert.False(t, closeCalled, "closeLog should not be called when serve is disabled")
	})

	t.Run("blocks_until_context_canceled", func(t *testing.T) {
		colors := testColors()
		req := executePlanRequest{Colors: colors}
		closeCalled := false
		closeLog := func() { closeCalled = true }

		ctx, cancel := context.WithCancel(t.Context())
		cancel() // cancel immediately

		keepDashboardAlive(ctx, opts{Serve: true, Port: 9999, Host: "127.0.0.1"}, req, closeLog)
		assert.True(t, closeCalled, "closeLog should be called when serve is enabled")
	})
}

func TestMakePauseHandler_EnterResumes(t *testing.T) {
	stdin := bytes.NewReader([]byte("\n"))
	var stdout bytes.Buffer
	handler := makePauseHandler(stdin, &stdout, nil)
	result := handler(context.Background())
	assert.True(t, result, "handler should return true on Enter")
	assert.Contains(t, stdout.String(), "session interrupted")
}

func TestMakePauseHandler_ContextCancelAborts(t *testing.T) {
	// stdin that blocks forever (never returns)
	r, w := io.Pipe()
	defer w.Close()
	defer r.Close()
	var stdout bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately
	handler := makePauseHandler(r, &stdout, nil)
	result := handler(ctx)
	assert.False(t, result, "handler should return false on context cancel")
}

func TestMakePauseHandler_EOFAborts(t *testing.T) {
	// empty reader returns EOF immediately, treated as abort (safe default for piped stdin)
	stdin := bytes.NewReader(nil)
	var stdout bytes.Buffer
	handler := makePauseHandler(stdin, &stdout, nil)
	result := handler(context.Background())
	assert.False(t, result, "handler should return false on EOF (stdin closed = abort)")
}

func TestMakePauseHandlerReportsInputWait(t *testing.T) {
	stdin := bytes.NewReader([]byte("\n"))
	var stdout, titleOut bytes.Buffer
	titles := orca.NewWithOutput(true, "", config.ExecutorClaude, &titleOut, func() bool { return true })
	require.NotNil(t, titles)
	titles.OnPhase("", status.PhaseTask)
	titleOut.Reset()

	result := makePauseHandler(stdin, &stdout, titles)(context.Background())

	assert.True(t, result)
	assert.Equal(t, "\x1b]0;loopai · waiting for input · claude\a"+
		"\x1b]0;◐ loopai · task · claude\a", titleOut.String())
}

func TestCleanupHolder(t *testing.T) {
	t.Run("call before set is a no-op", func(t *testing.T) {
		h := &cleanupHolder{}
		assert.NotPanics(t, h.call)
	})

	t.Run("call runs the registered function", func(t *testing.T) {
		h := &cleanupHolder{}
		calls := 0
		h.set(func() { calls++ })
		h.call()
		assert.Equal(t, 1, calls)
	})

	t.Run("double call is safe and runs the function again", func(t *testing.T) {
		h := &cleanupHolder{}
		calls := 0
		h.set(func() { calls++ })
		h.call()
		h.call()
		assert.Equal(t, 2, calls, "the holder does not deduplicate, callers use sync.Once for that")
	})

	t.Run("set replaces the previous function", func(t *testing.T) {
		h := &cleanupHolder{}
		first, second := false, false
		h.set(func() { first = true })
		h.set(func() { second = true })
		h.call()
		assert.False(t, first, "the replaced function must not run")
		assert.True(t, second)
	})

	t.Run("concurrent set and call are race-free", func(t *testing.T) {
		h := &cleanupHolder{}
		var calls atomic.Int64
		var wg sync.WaitGroup
		for range 50 {
			wg.Add(2)
			go func() {
				defer wg.Done()
				h.set(func() { calls.Add(1) })
			}()
			go func() {
				defer wg.Done()
				h.call()
			}()
		}
		wg.Wait()
		h.call()
		assert.Positive(t, calls.Load(), "the last registered function must still be callable")
	})
}

func TestCmuxCompletionNotice(t *testing.T) {
	tests := []struct {
		name             string
		planFile         string
		branch           string
		elapsed          string
		runErr           error
		wantOK           bool
		wantSubtitle     string
		wantBodyContains string
	}{
		{
			name: "success names the plan", planFile: "/repo/docs/plans/20260728-feature.md", branch: "feature",
			elapsed: "12m30s", wantOK: true, wantSubtitle: "run completed",
			wantBodyContains: "20260728-feature.md in 12m30s",
		},
		{
			name: "success without plan falls back to branch", branch: "review-branch", elapsed: "2m",
			wantOK: true, wantSubtitle: "run completed", wantBodyContains: "review-branch in 2m",
		},
		{
			name: "failure carries the error", planFile: "/repo/docs/plans/feature.md", branch: "feature",
			elapsed: "1m", runErr: errors.New("boom"), wantOK: true, wantSubtitle: "run failed",
			wantBodyContains: "feature.md: boom",
		},
		{
			name: "wrapped failure carries the error", planFile: "feature.md", branch: "feature", elapsed: "1m",
			runErr: fmt.Errorf("runner: %w", errors.New("inner")), wantOK: true, wantSubtitle: "run failed",
			wantBodyContains: "feature.md: runner: inner",
		},
		{
			name: "user abort is not announced", planFile: "feature.md", branch: "feature", elapsed: "1m",
			runErr: processor.ErrUserAborted, wantOK: false,
		},
		{
			name: "wrapped user abort is not announced", planFile: "feature.md", branch: "feature", elapsed: "1m",
			runErr: fmt.Errorf("runner: %w", processor.ErrUserAborted), wantOK: false,
		},
		{
			name: "ctrl-c cancellation is not announced", planFile: "feature.md", branch: "feature", elapsed: "1m",
			runErr: context.Canceled, wantOK: false,
		},
		{
			// SIGINT reaches executePlan as this shape, not as ErrUserAborted
			name: "wrapped ctrl-c cancellation is not announced", planFile: "feature.md", branch: "feature",
			elapsed: "1m", runErr: fmt.Errorf("runner: task phase: %w", context.Canceled), wantOK: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subtitle, body, ok := cmuxCompletionNotice(tt.planFile, tt.branch, tt.elapsed, tt.runErr)
			assert.Equal(t, tt.wantOK, ok)
			if !tt.wantOK {
				assert.Empty(t, subtitle)
				assert.Empty(t, body)
				return
			}
			assert.Equal(t, tt.wantSubtitle, subtitle)
			assert.Contains(t, body, tt.wantBodyContains)
		})
	}
}

func TestNotifyCmuxCompletion_NilReporter(t *testing.T) {
	// outside cmux the reporter is nil; the helper must stay a no-op for every outcome
	assert.NotPanics(t, func() {
		notifyCmuxCompletion(nil, "plan.md", "branch", "1m", nil)
		notifyCmuxCompletion(nil, "plan.md", "branch", "1m", errors.New("boom"))
		notifyCmuxCompletion(nil, "", "branch", "1m", processor.ErrUserAborted)
	})
}

func TestFinishCmuxCompletion(t *testing.T) {
	binDir := t.TempDir()
	argvLog := filepath.Join(binDir, "argv.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CMUX_ARGV_LOG\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "cmux"), []byte(script), 0o755)) //nolint:gosec // test fixture must be executable
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	t.Setenv("CMUX_ARGV_LOG", argvLog)

	tests := []struct {
		name       string
		runErr     error
		wantStatus string
		wantTitle  string
		wantNotify bool
	}{
		{
			name:       "success finishes with elapsed time",
			wantStatus: "set-status loopai done in 12m30s --icon bolt --color #34c759 --priority 90",
			wantTitle:  "\x1b]0;✳ loopai · done\a",
			wantNotify: true,
		},
		{
			name:       "run error finishes with error detail",
			runErr:     errors.New("boom"),
			wantStatus: "set-status loopai failed · boom --icon exclamationmark.triangle --color #ff3b30 --priority 90",
			wantTitle:  "\x1b]0;✳ loopai · failed\a",
			wantNotify: true,
		},
		{name: "user abort does not finish", runErr: processor.ErrUserAborted},
		{name: "context cancellation does not finish", runErr: context.Canceled},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, os.RemoveAll(argvLog))
			rep := cmux.New("plan.md", cmux.Models{})
			require.NotNil(t, rep)
			var titleOut bytes.Buffer
			titles := orca.NewWithOutput(true, "plan.md", config.ExecutorClaude, &titleOut, func() bool { return true })
			require.NotNil(t, titles)

			finishCmuxCompletion(rep, titles, "plan.md", "branch", "12m30s", tt.runErr)
			assert.Equal(t, tt.wantTitle, titleOut.String())

			recorded, err := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
			if !tt.wantNotify {
				assert.ErrorIs(t, err, os.ErrNotExist)
				return
			}
			require.NoError(t, err)
			output := string(recorded)
			assert.Contains(t, output, "notify --title loopai")
			assert.Contains(t, output, tt.wantStatus)
		})
	}
}

func TestFinishCmuxCompletion_NilReporter(t *testing.T) {
	assert.NotPanics(t, func() {
		finishCmuxCompletion(nil, nil, "plan.md", "branch", "1m", nil)
		finishCmuxCompletion(nil, nil, "plan.md", "branch", "1m", errors.New("boom"))
		finishCmuxCompletion(nil, nil, "plan.md", "branch", "1m", context.Canceled)
	})
}

func TestCmuxPlanChainReporterLifecycleLeavesLastOutcome(t *testing.T) {
	binDir := t.TempDir()
	argvLog := filepath.Join(binDir, "argv.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CMUX_ARGV_LOG\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "cmux"), []byte(script), 0o755)) //nolint:gosec // executable test fixture
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	t.Setenv("CMUX_ARGV_LOG", argvLog)

	first := cmux.New("first.md", cmux.Models{})
	require.NotNil(t, first)
	first.Start(t.Context())
	first.Quiesce()
	finishCmuxCompletion(first, nil, "first.md", "first", "10s", nil)
	first.Stop()

	second := cmux.New("second.md", cmux.Models{})
	require.NotNil(t, second)
	second.Start(t.Context())
	second.Quiesce()
	finishCmuxCompletion(second, nil, "second.md", "second", "20s", errors.New("second failed"))
	second.Stop()

	recorded, err := os.ReadFile(argvLog) //nolint:gosec // test-owned temporary path
	require.NoError(t, err)
	var statusMutations []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(recorded)), "\n") {
		if strings.HasPrefix(line, "set-status loopai ") || strings.HasPrefix(line, "clear-status loopai") {
			statusMutations = append(statusMutations, line)
		}
	}
	assert.Equal(t, []string{
		"set-status loopai starting --icon hourglass --color #3b82f6 --priority 90",
		"set-status loopai done in 10s --icon bolt --color #34c759 --priority 90",
		"set-status loopai starting --icon hourglass --color #3b82f6 --priority 90",
		"set-status loopai failed · second failed --icon exclamationmark.triangle --color #ff3b30 --priority 90",
	}, statusMutations, "each Start must replace the prior pill and Stop must preserve the last Finish")
}

func TestFinishOrcaFailure(t *testing.T) {
	tests := []struct {
		name    string
		runErr  error
		wantOut string
	}{
		{name: "failure", runErr: errors.New("boom"), wantOut: "\x1b]0;✳ loopai · failed\a"},
		{name: "nil error"},
		{name: "user abort", runErr: processor.ErrUserAborted},
		{name: "plan rejected", runErr: processor.ErrUserRejectedPlan},
		{name: "plan selection canceled", runErr: plan.ErrPlanSelectionCanceled},
		{name: "initial commit declined", runErr: git.ErrInitialCommitDeclined},
		{name: "context cancellation", runErr: context.Canceled},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			titles := orca.NewWithOutput(true, "", config.ExecutorClaude, &out, func() bool { return true })
			require.NotNil(t, titles)

			finishOrcaFailure(titles, tt.runErr)

			assert.Equal(t, tt.wantOut, out.String())
		})
	}
}

func TestFinishOrcaFailureLeavesUserCancellationsStopped(t *testing.T) {
	tests := []struct {
		name   string
		runErr error
	}{
		{name: "plan rejected", runErr: fmt.Errorf("plan creation: %w", processor.ErrUserRejectedPlan)},
		{name: "plan selection canceled", runErr: fmt.Errorf("select plan: %w", plan.ErrPlanSelectionCanceled)},
		{name: "initial commit declined", runErr: fmt.Errorf("ensure has commits: %w", git.ErrInitialCommitDeclined)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			titles := orca.NewWithOutput(true, "", config.ExecutorClaude, &out, func() bool { return true })
			require.NotNil(t, titles)

			finishOrcaFailure(titles, tt.runErr)
			titles.Stop()

			assert.Equal(t, "\x1b]0;✳ loopai\a", out.String())
		})
	}
}

func TestWorktreeCmuxFinishCleanup(t *testing.T) {
	tests := []struct {
		name        string
		resumed     bool
		serve       bool
		success     bool
		wantRelease bool
		wantRemove  bool
	}{
		{name: "new success removes", success: true, wantRelease: true, wantRemove: true},
		{name: "new failure removes", wantRelease: true, wantRemove: true},
		{name: "resumed success removes", resumed: true, success: true, wantRelease: true, wantRemove: true},
		{name: "resumed failure preserves", resumed: true, wantRelease: true},
		{name: "serve success defers new removal", serve: true, success: true},
		{name: "serve success defers resumed removal", resumed: true, serve: true, success: true},
		{name: "serve failure still removes new worktree", serve: true, wantRelease: true, wantRemove: true},
		{name: "serve failure still preserves resumed worktree", resumed: true, serve: true, wantRelease: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			// without KeepWorktreeOnFailure the decision never inspects the worktree
			cleanup := worktreeCmuxFinishCleanup(keepWorktreeDecision(tt.resumed, executePlanRequest{}, nil), tt.serve,
				func() { calls = append(calls, "restore") },
				func(remove bool) {
					calls = append(calls, "release")
					if remove {
						calls = append(calls, "remove")
					}
				},
				func() { calls = append(calls, "close") },
				func() { calls = append(calls, "enable-deferred") },
			)
			cleanup(tt.success)

			want := []string{"restore"}
			if tt.wantRelease {
				want = append(want, "release")
			}
			if tt.wantRemove {
				want = append(want, "remove")
			}
			want = append(want, "close")
			if tt.serve && tt.success {
				want = append(want, "enable-deferred")
			}
			assert.Equal(t, want, calls)
		})
	}
}

func TestWorktreeFinishStateTracksExecutionOutcomeIndependentlyOfReturnValue(t *testing.T) {
	var cleanupOutcomes []bool
	state := worktreeFinishState{cleanup: func(success bool) {
		cleanupOutcomes = append(cleanupOutcomes, success)
	}}

	state.beforeCmuxFinish(false)

	assert.False(t, state.succeeded, "a user abort must not become worktree success when executePlan returns nil")
	assert.Equal(t, []bool{false}, cleanupOutcomes)

	state.beforeCmuxFinish(true)

	assert.True(t, state.succeeded)
	assert.Equal(t, []bool{false, true}, cleanupOutcomes)
}

func TestFinishCmuxAfterCleanupPublishesFinalStatusLast(t *testing.T) {
	binDir := t.TempDir()
	argvLog := filepath.Join(binDir, "argv.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CMUX_ARGV_LOG\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "cmux"), []byte(script), 0o755)) //nolint:gosec // test fixture must be executable
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	t.Setenv("CMUX_ARGV_LOG", argvLog)

	rep := cmux.New("plan.md", cmux.Models{})
	require.NotNil(t, rep)
	rep.Start(t.Context())

	logClosed := false
	plr := progressLogResult{closeLog: func() {
		logClosed = true
		recorded, err := os.ReadFile(argvLog) //nolint:gosec // test-owned temporary path
		require.NoError(t, err)
		commands := string(recorded)
		assert.Contains(t, commands, "workspace loading off --id loopai")
		assert.Contains(t, commands, "clear-progress")
		assert.NotContains(t, commands, "set-status loopai done", "final status must follow log cleanup")
	}}
	req := executePlanRequest{PlanFile: "plan.md", BeforeCmuxFinish: func(success bool) {
		assert.True(t, success)
		assert.True(t, logClosed)
		recorded, err := os.ReadFile(argvLog) //nolint:gosec // test-owned temporary path
		require.NoError(t, err)
		assert.NotContains(t, string(recorded), "set-status loopai done", "final status must follow repository cleanup")
	}}

	finishCmuxAfterCleanup(req, plr, rep, nil, "branch", "12s", nil)
	recorded, err := os.ReadFile(argvLog) //nolint:gosec // test-owned temporary path
	require.NoError(t, err)
	beforeStop := string(recorded)
	assert.True(t, strings.HasSuffix(strings.TrimSpace(beforeStop),
		"set-status loopai done in 12s --icon bolt --color #34c759 --priority 90"))

	rep.Stop()
	recorded, err = os.ReadFile(argvLog) //nolint:gosec // test-owned temporary path
	require.NoError(t, err)
	assert.Equal(t, beforeStop, string(recorded), "no old-reporter cleanup may follow the final/free pill")
}

func TestStopCmuxAfterCleanupClearsStatusLast(t *testing.T) {
	binDir := t.TempDir()
	argvLog := filepath.Join(binDir, "argv.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CMUX_ARGV_LOG\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "cmux"), []byte(script), 0o755)) //nolint:gosec // test fixture must be executable
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	t.Setenv("CMUX_ARGV_LOG", argvLog)

	rep := cmux.New("plan.md", cmux.Models{})
	require.NotNil(t, rep)
	rep.Start(t.Context())

	logClosed := false
	plr := progressLogResult{closeLog: func() {
		logClosed = true
		recorded, err := os.ReadFile(argvLog) //nolint:gosec // test-owned temporary path
		require.NoError(t, err)
		assert.NotContains(t, string(recorded), "clear-status loopai", "status must remain busy through log cleanup")
	}}
	req := executePlanRequest{BeforeCmuxFinish: func(success bool) {
		assert.False(t, success)
		assert.True(t, logClosed)
		recorded, err := os.ReadFile(argvLog) //nolint:gosec // test-owned temporary path
		require.NoError(t, err)
		assert.NotContains(t, string(recorded), "clear-status loopai", "status must remain busy through repository cleanup")
	}}

	stopCmuxAfterCleanup(req, plr, rep, nil)
	recorded, err := os.ReadFile(argvLog) //nolint:gosec // test-owned temporary path
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(strings.TrimSpace(string(recorded)), "clear-status loopai"))
}

func TestRunCleanupBounded(t *testing.T) {
	tests := []struct {
		name        string
		nilCleanup  bool
		stuck       bool
		maxDuration time.Duration
	}{
		{name: "nil cleanup returns immediately", nilCleanup: true, maxDuration: 50 * time.Millisecond},
		{name: "fast cleanup runs to completion", maxDuration: 50 * time.Millisecond},
		{name: "stuck cleanup returns after timeout instead of blocking forever", stuck: true, maxDuration: 500 * time.Millisecond},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			unblock := make(chan struct{})
			ran := make(chan struct{})
			defer close(unblock) // release a stuck cleanup goroutine at test end

			var cleanup func()
			switch {
			case tt.nilCleanup:
				cleanup = nil
			case tt.stuck:
				cleanup = func() { <-unblock } // models a hung Once.Do (git worktree remove stuck)
			default:
				cleanup = func() { close(ran) }
			}

			start := time.Now()
			runCleanupBounded(cleanup, 100*time.Millisecond)
			elapsed := time.Since(start)

			assert.Less(t, elapsed, tt.maxDuration, "runCleanupBounded must not block past its timeout")
			if !tt.nilCleanup && !tt.stuck {
				select {
				case <-ran:
				default:
					t.Fatal("cleanup should have run to completion")
				}
			}
		})
	}
}

// branchExists checks if a branch exists in the given git repository.
func branchExists(t *testing.T, dir, branch string) bool {
	t.Helper()
	cmd := exec.Command("git", "branch", "--list", branch)
	cmd.Dir = dir
	out, err := cmd.Output()
	require.NoError(t, err)
	return strings.TrimSpace(string(out)) != ""
}

func TestGenAgentsFlagParsing(t *testing.T) {
	t.Run("selects gen-agents mode", func(t *testing.T) {
		o := parseTestOpts(t, "--gen-agents")
		assert.True(t, o.GenAgents)
		assert.Equal(t, processor.ModeGenAgents, determineMode(o))
		assert.True(t, hasExecutionMode(o), "close-out commands must reject --gen-agents")
		require.NoError(t, validateFlags(o))
	})

	t.Run("conflicts", func(t *testing.T) {
		tests := []struct {
			name    string
			args    []string
			wantErr string
		}{
			{"plan file", []string{"--gen-agents", "docs/plans/foo.md"}, "plan file argument"},
			{"plan mode", []string{"--gen-agents", "--plan", "add caching"}, "--plan"},
			{"review", []string{"--gen-agents", "--review"}, "--review"},
			{"external only", []string{"--gen-agents", "--external-only"}, "--external-only"},
			{"tasks only", []string{"--gen-agents", "--tasks-only"}, "--tasks-only"},
			{"worktree", []string{"--gen-agents", "--worktree"}, "--worktree"},
			{"init", []string{"--gen-agents", "--init"}, "--init"},
			{"merge", []string{"--gen-agents", "--merge"}, "--merge cannot be combined"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				err := validateFlags(parseTestOpts(t, tt.args...))
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			})
		}
	})
}

func TestReservedAgentNamesMatchEmbedded(t *testing.T) {
	// the list is hardcoded here and repeated in gen_agents.txt; nothing else ties either
	// to the embedded agents dir, so a sixth built-in agent would silently lose both the
	// reserved-name warning and the "built-in agent used instead" report line
	dir := filepath.Join(t.TempDir(), "defaults")
	require.NoError(t, dumpDefaults(dir))

	entries, err := os.ReadDir(filepath.Join(dir, "agents"))
	require.NoError(t, err)
	embedded := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".txt") {
			continue
		}
		embedded = append(embedded, strings.TrimSuffix(entry.Name(), ".txt"))
	}

	assert.ElementsMatch(t, embedded, reservedAgentNames)

	genAgents, err := os.ReadFile(filepath.Join(dir, "prompts", "gen_agents.txt")) //nolint:gosec // test
	require.NoError(t, err)
	for _, name := range embedded {
		assert.Contains(t, string(genAgents), name, "gen_agents.txt must warn against the reserved name %q", name)
	}
}

func TestReportGeneratedAgents(t *testing.T) {
	t.Run("lists agents with descriptions", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "sql-safety.txt"),
			[]byte("---\ndescription: review sql migrations\n---\nbody\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "concurrency.txt"),
			[]byte("---\ndescription: review goroutine lifetimes\n---\nbody\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.md"), []byte("ignored\n"), 0o600))
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		body := out.String()
		assert.Contains(t, body, "concurrency — review goroutine lifetimes")
		assert.Contains(t, body, "sql-safety — review sql migrations")
		assert.Less(t, strings.Index(body, "concurrency"), strings.Index(body, "sql-safety"), "sorted by name")
		assert.NotContains(t, body, "  - notes", "non-.txt file is not listed as an agent")
		assert.Contains(t, body, "warning: ignoring non-.txt file(s) in the agents dir, agent files must use .txt: notes.md")
		assert.Contains(t, body, "review the generated files")
	})

	t.Run("only non-txt files reported as ignored", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "sql-safety.md"),
			[]byte("---\ndescription: review sql migrations\n---\nbody\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "concurrency.md"), []byte("body\n"), 0o600))
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		body := out.String()
		assert.Contains(t, body, "no agent files found in")
		assert.Contains(t, body, "warning: ignoring non-.txt file(s) in the agents dir, agent files must use .txt: concurrency.md, sql-safety.md")
	})

	t.Run("multi-line description collapsed to one line", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "sql-safety.txt"),
			[]byte("---\ndescription: |\n  review sql migrations\n  and schema changes\n---\nbody\n"), 0o600))
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		assert.Contains(t, out.String(), "  - sql-safety — review sql migrations and schema changes\n")
	})

	t.Run("agent without description flagged", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "vague.txt"), []byte("just a body\n"), 0o600))
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		assert.Contains(t, out.String(), "vague — (no description")
	})

	t.Run("reserved name warns", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "testing.txt"),
			[]byte("---\ndescription: extra testing checks\n---\nbody\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "protocol.txt"),
			[]byte("---\ndescription: protocol signals\n---\nbody\n"), 0o600))
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		body := out.String()
		assert.Contains(t, body, `warning: testing.txt uses the reserved built-in agent name "testing"`)
		assert.NotContains(t, body, "warning: protocol.txt")
	})

	// the report must apply the same normalization the agent loader does, otherwise it
	// calls a working dynamic agent inert
	t.Run("normalized frontmatter variants report their description", func(t *testing.T) {
		variants := map[string]string{
			"lead-blank.txt":   "\n---\ndescription: review concurrency\n---\nbody\n",
			"lead-comment.txt": "# generated by loopai\n---\ndescription: review sql\n---\nbody\n",
			"crlf.txt":         "---\r\ndescription: review signals\r\n---\r\nbody\r\n",
		}
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		for name, content := range variants {
			require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
		}
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		body := out.String()
		assert.Contains(t, body, "lead-blank — review concurrency")
		assert.Contains(t, body, "lead-comment — review sql")
		assert.Contains(t, body, "crlf — review signals")
		assert.NotContains(t, body, "(no description")
	})

	// the loader drops a body-less file and falls back to the embedded default, so
	// reporting its description would announce an agent that never runs
	t.Run("agent without body reported as ignored", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "hollow.txt"),
			[]byte("---\ndescription: review sql migrations\n---\n"), 0o600))
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		body := out.String()
		assert.Contains(t, body, "hollow — (no prompt body")
		assert.NotContains(t, body, "review sql migrations")
	})

	// an unquoted description containing ": " makes the yaml block unparsable and the
	// file then looks exactly like one without frontmatter
	t.Run("unparsable frontmatter reported", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "broken.txt"),
			[]byte("---\ndescription: concurrency: goroutine lifetimes\n---\nbody\n"), 0o600))
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		assert.Contains(t, out.String(), "broken — (unparsable frontmatter")
	})

	// loopai --init fills .loopai/agents/ with all-commented copies of the built-in
	// agents; those override nothing, so claiming they replace the built-ins is wrong
	t.Run("all-commented reserved files override nothing", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "testing.txt"),
			[]byte("# testing agent\n# review test coverage\n"), 0o600))
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		body := out.String()
		assert.Contains(t, body, "testing — (no prompt body - file is ignored, built-in agent used instead)")
		assert.NotContains(t, body, "warning:")
	})

	// the loader strips comments before its emptiness check, so a body of only comment
	// lines is inert there and must not be listed as a working dynamic agent here
	t.Run("comment-only body reported as ignored", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "commented.txt"),
			[]byte("---\ndescription: review sql migrations\n---\n# nothing yet\n"), 0o600))
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		body := out.String()
		assert.Contains(t, body, "commented — (no prompt body - file is ignored)")
		assert.NotContains(t, body, "review sql migrations")
	})

	// a body-less file with a name no embedded default owns is dropped outright, so the
	// report must not promise an embedded fallback that does not exist
	t.Run("body-less custom name is dropped not defaulted", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "sql-safety.txt"),
			[]byte("---\ndescription: review sql migrations\n---\n"), 0o600))
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		body := out.String()
		assert.Contains(t, body, "sql-safety — (no prompt body - file is ignored)")
		assert.NotContains(t, body, "built-in agent used instead")
	})

	// a file with no frontmatter whose body opens with a markdown rule: the gap is a
	// missing description, and reporting broken YAML sends the user after a quoting bug
	// that does not exist
	t.Run("markdown rule without frontmatter reports missing description", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ruled-only.txt"),
			[]byte("---\n\nReview checklist\n"), 0o600))
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		body := out.String()
		assert.Contains(t, body, "ruled-only — (no description - not offered to the review phase)")
		assert.NotContains(t, body, "unparsable")
	})

	// the "---" prefix only signals unparsable frontmatter when nothing parsed; a body
	// opening with a markdown rule is a working agent
	t.Run("body starting with markdown rule keeps its description", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ruled.txt"),
			[]byte("---\ndescription: review protocol signals\n---\n\n---\n\nchecklist\n"), 0o600))
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		body := out.String()
		assert.Contains(t, body, "ruled — review protocol signals")
		assert.NotContains(t, body, "unparsable")
	})

	// same markdown rule without a description: the frontmatter above it parsed, so the
	// missing description is the real problem and telling the user to quote a colon is
	// a dead end
	t.Run("undescribed body starting with markdown rule reports missing description", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ruled.txt"),
			[]byte("---\nmodel: opus\n---\n\n---\n\nchecklist\n"), 0o600))
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		body := out.String()
		assert.Contains(t, body, "ruled — (no description")
		assert.NotContains(t, body, "unparsable")
	})

	// a broken block behind a "# ..." header never reaches the parsed form, so the
	// report must not send the user looking for a description that is already there
	t.Run("unparsable frontmatter behind leading comment reported", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "broken.txt"),
			[]byte("# generated by loopai\n---\ndescription: concurrency: goroutine lifetimes\n---\nbody\n"), 0o600))
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		assert.Contains(t, out.String(), "broken — (unparsable frontmatter")
	})

	t.Run("unreadable file does not abort the report", func(t *testing.T) {
		if os.Getuid() == 0 {
			t.Skip("root bypasses file permissions")
		}
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "good.txt"),
			[]byte("---\ndescription: review sql\n---\nbody\n"), 0o600))
		locked := filepath.Join(dir, "locked.txt")
		require.NoError(t, os.WriteFile(locked, []byte("---\ndescription: hidden\n---\nbody\n"), 0o000))
		t.Cleanup(func() { _ = os.Chmod(locked, 0o600) })
		var out bytes.Buffer

		require.NoError(t, reportGeneratedAgents(dir, &out))

		body := out.String()
		assert.Contains(t, body, "good — review sql", "readable agents still listed")
		assert.Contains(t, body, "locked — (unreadable")
		assert.Contains(t, body, "review the generated files")
	})

	t.Run("missing dir reports nothing generated", func(t *testing.T) {
		var out bytes.Buffer
		require.NoError(t, reportGeneratedAgents(filepath.Join(t.TempDir(), "absent"), &out))
		assert.Contains(t, out.String(), "no agent files found")
	})

	t.Run("empty dir reports nothing generated", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "agents")
		require.NoError(t, os.MkdirAll(dir, 0o750))
		var out bytes.Buffer
		require.NoError(t, reportGeneratedAgents(dir, &out))
		assert.Contains(t, out.String(), "no agent files found")
	})
}

func TestValidateGenAgentsFlags(t *testing.T) {
	t.Run("no-op without --gen-agents", func(t *testing.T) {
		require.NoError(t, validateGenAgentsFlags(opts{Review: true, Commit: true, Serve: true}))
	})

	t.Run("bare --gen-agents accepted", func(t *testing.T) {
		require.NoError(t, validateGenAgentsFlags(opts{GenAgents: true}))
	})

	t.Run("plan file argument rejected", func(t *testing.T) {
		err := validateGenAgentsFlags(opts{GenAgents: true, PlanFile: "docs/plans/x.md"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot be combined with a plan file argument")
	})

	// every conflicting flag must be rejected: several of them (--reset, --dump-defaults)
	// are handled after validateFlags, and --serve/--watch route to the dashboard before
	// the gen-agents branch, so a missing entry means silent wrong-mode execution
	conflicts := []struct {
		flag string
		o    opts
	}{
		{"--plan", opts{PlanDescription: "add feature"}},
		{"--review", opts{Review: true}},
		{"--external-only", opts{ExternalOnly: true}},
		{"--tasks-only", opts{TasksOnly: true}},
		{"--worktree", opts{Worktree: true}},
		{"--commit", opts{Commit: true}},
		{"--init", opts{Init: true}},
		{"--reset", opts{Reset: true}},
		{"--dump-defaults", opts{DumpDefaults: "/tmp/out"}},
		{"--serve", opts{Serve: true}},
		{"--watch", opts{Watch: []string{"/tmp/watched"}}},
	}
	for _, tc := range conflicts {
		t.Run("rejects "+tc.flag, func(t *testing.T) {
			o := tc.o
			o.GenAgents = true
			err := validateGenAgentsFlags(o)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--gen-agents cannot be combined with "+tc.flag)
		})
	}
}

func TestGenAgentsDir(t *testing.T) {
	t.Run("uses detected local dir", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".loopai"), 0o750))
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		cfg, err := config.LoadReadOnly(filepath.Join(t.TempDir(), "global"))
		require.NoError(t, err)
		require.NotEmpty(t, cfg.LocalDir())
		assert.Equal(t, filepath.Join(cfg.LocalDir(), "agents"), genAgentsDir(cfg))
		assert.True(t, strings.HasSuffix(genAgentsDir(cfg), filepath.Join(".loopai", "agents")))
	})

	t.Run("falls back to project path", func(t *testing.T) {
		assert.Equal(t, filepath.Join(".loopai", "agents"), genAgentsDir(&config.Config{}))
	})
}

func TestRunGenAgentsMode(t *testing.T) {
	// stub claude records the prompt it receives on stdin and writes one agent file,
	// standing in for the real generation session.
	setup := func(t *testing.T, script string) (dir, promptLog string, cfg *config.Config) {
		t.Helper()
		dir = setupTestRepo(t)
		origDir, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(dir))
		t.Cleanup(func() { _ = os.Chdir(origDir) })

		binDir := t.TempDir()
		promptLog = filepath.Join(binDir, "prompt.log")
		writeExecutable(t, filepath.Join(binDir, "claude"), script)
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("GEN_AGENTS_PROMPT_LOG", promptLog)

		cfg, err = config.LoadReadOnly(filepath.Join(t.TempDir(), "global"))
		require.NoError(t, err)
		return dir, promptLog, cfg
	}

	t.Run("runs session and reports generated agents", func(t *testing.T) {
		script := "#!/bin/sh\ncat > \"$GEN_AGENTS_PROMPT_LOG\"\n" +
			"mkdir -p .loopai/agents\n" +
			"printf '%s\\n' '---' 'description: review protocol signals' '---' 'body' > .loopai/agents/protocol.txt\n"
		dir, promptLog, cfg := setup(t, script)

		err := runGenAgentsMode(t.Context(), opts{NoColor: true}, cfg, testColors(), nil, nil)
		require.NoError(t, err)

		prompt, readErr := os.ReadFile(promptLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.Contains(t, string(prompt), "Generate project-specific review agents")
		assert.Contains(t, string(prompt), filepath.Join(".loopai", "progress", "progress-gen-agents.txt"))

		assert.FileExists(t, filepath.Join(dir, ".loopai", "agents", "protocol.txt"))
		// the mode tells the user to inspect git status, so its own artifacts must be ignored
		ignore, ignoreErr := os.ReadFile(filepath.Join(dir, ".loopai", ".gitignore")) //nolint:gosec // path built from t.TempDir
		require.NoError(t, ignoreErr, "gen-agents must create the local gitignore")
		assert.Contains(t, string(ignore), "progress")

		progressPath := filepath.Join(dir, ".loopai", "progress", "progress-gen-agents.txt")
		require.FileExists(t, progressPath)
		logged, readLogErr := os.ReadFile(progressPath) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readLogErr)
		assert.Contains(t, string(logged), "agent generation")

		var out bytes.Buffer
		require.NoError(t, reportGeneratedAgents(genAgentsDir(cfg), &out))
		assert.Contains(t, out.String(), "protocol — review protocol signals")
	})

	t.Run("session failure propagates", func(t *testing.T) {
		_, _, cfg := setup(t, "#!/bin/sh\ncat > \"$GEN_AGENTS_PROMPT_LOG\"\necho boom >&2\nexit 3\n")

		err := runGenAgentsMode(t.Context(), opts{NoColor: true}, cfg, testColors(), nil, nil)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "agent generation")
	})

	// a session that writes files and then dies still leaves them in the review catalog,
	// and the reserved-name warning is the only signal that one replaces a built-in agent
	t.Run("failed session still reports the files it wrote", func(t *testing.T) {
		script := "#!/bin/sh\ncat > \"$GEN_AGENTS_PROMPT_LOG\"\n" +
			"mkdir -p .loopai/agents\n" +
			"printf '%s\\n' '---' 'description: review protocol signals' '---' 'body' > .loopai/agents/protocol.txt\n" +
			"printf '%s\\n' '---' 'description: extra testing checks' '---' 'body' > .loopai/agents/testing.txt\n" +
			"echo boom >&2\nexit 3\n"
		_, _, cfg := setup(t, script)

		var err error
		out := captureStdout(t, func() {
			err = runGenAgentsMode(t.Context(), opts{NoColor: true}, cfg, testColors(), nil, nil)
		})

		require.Error(t, err)
		assert.Contains(t, out, "protocol — review protocol signals")
		assert.Contains(t, out, `warning: testing.txt uses the reserved built-in agent name "testing"`)
	})
}

func TestRunGenAgentsMissingExecutorFails(t *testing.T) {
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")
	require.NoError(t, os.MkdirAll(cfgDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config"),
		[]byte("claude_command = missing-loopai-claude-command\n"), 0o600))

	dir := setupTestRepo(t)
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })
	t.Setenv("PATH", t.TempDir())

	err = run(t.Context(), parseTestOpts(t, "--config-dir", cfgDir, "--gen-agents"))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "install Claude Code")
}

// --gen-agents sends no notifications, so a project whose notification block is
// half-filled must still be able to generate agents. notify.New validates channels
// eagerly and would otherwise fail the mode before it reaches the executor.
func TestRunGenAgentsIgnoresMisconfiguredNotifications(t *testing.T) {
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")
	require.NoError(t, os.MkdirAll(cfgDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(cfgDir, "config"),
		[]byte("notify_channels = telegram\n"), 0o600)) // no token, no chat: notify.New fails

	dir := setupTestRepo(t)
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })

	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "claude"), "#!/bin/sh\ncat > /dev/null\n"+
		"mkdir -p .loopai/agents\n"+
		"printf '%s\\n' '---' 'description: review protocol signals' '---' 'body' > .loopai/agents/protocol.txt\n")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	out := captureStdout(t, func() {
		err = run(t.Context(), parseTestOpts(t, "--config-dir", cfgDir, "--gen-agents"))
	})

	require.NoError(t, err)
	assert.Contains(t, out, "protocol — review protocol signals")
	assert.FileExists(t, filepath.Join(dir, ".loopai", "agents", "protocol.txt"))
}

func TestRequireRepoRoot(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *config.Config
		gitDir  bool
		wantErr bool
	}{
		{name: "git repo root", cfg: &config.Config{}, gitDir: true},
		{name: "not a repo root", cfg: &config.Config{}, wantErr: true},
		{name: "explicit git command needs .git", cfg: &config.Config{VcsCommand: "git"}, wantErr: true},
		{name: "non-git vcs skips check", cfg: &config.Config{VcsCommand: "hg"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.gitDir {
				require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o750))
			}
			origDir, err := os.Getwd()
			require.NoError(t, err)
			require.NoError(t, os.Chdir(dir))
			t.Cleanup(func() { _ = os.Chdir(origDir) })

			err = requireRepoRoot(tt.cfg)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "must run from repository root")
				return
			}
			require.NoError(t, err)
		})
	}
}

// fakeBranchChecker reports branch existence from a fixed set and derives branch names the way
// git.Service does for an exact-case plan path.
type fakeBranchChecker struct{ branches []string }

func (f fakeBranchChecker) BranchExists(name string) bool {
	return slices.Contains(f.branches, name)
}

func (f fakeBranchChecker) EffectiveBranchName(planFile, branchOverride string) string {
	if branchOverride != "" {
		return branchOverride
	}
	return plan.ExtractBranchName(planFile)
}

func TestResolveFeatureBranch(t *testing.T) {
	plansDir := t.TempDir()
	completedDir := filepath.Join(plansDir, "completed")
	require.NoError(t, os.MkdirAll(completedDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(plansDir, "20260806-dynamic-review-agents.md"), []byte("# plan\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(completedDir, "20260805-section-duration-logging.md"), []byte("# plan\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(plansDir, "20260801-already-merged.md"), []byte("# plan\n"), 0o600))
	// plan file whose derived branch collides with an unrelated existing branch name
	require.NoError(t, os.WriteFile(filepath.Join(plansDir, "20260807-feature.md"), []byte("# plan\n"), 0o600))

	branches := []string{"master", "dynamic-review-agents", "section-duration-logging", "feature", "20260807-feature"}

	tests := []struct {
		name     string
		arg      string
		want     string
		wantErr  string
		errFrags []string
	}{
		{name: "existing branch name", arg: "dynamic-review-agents", want: "dynamic-review-agents"},
		{name: "plan basename with extension", arg: "20260806-dynamic-review-agents.md", want: "dynamic-review-agents"},
		{name: "plan basename without extension", arg: "20260806-dynamic-review-agents", want: "dynamic-review-agents"},
		{name: "plan in completed dir", arg: "20260805-section-duration-logging", want: "section-duration-logging"},
		{
			name: "plan path",
			arg:  filepath.Join(plansDir, "20260806-dynamic-review-agents.md"),
			want: "dynamic-review-agents",
		},
		{
			name: "plan path in completed dir",
			arg:  filepath.Join(completedDir, "20260805-section-duration-logging.md"),
			want: "section-duration-logging",
		},
		{
			name: "stale plan path falls back to completed lookup",
			arg:  filepath.Join(plansDir, "20260805-section-duration-logging.md"),
			want: "section-duration-logging",
		},
		{name: "branch match wins over plan match", arg: "20260807-feature", want: "20260807-feature"},
		{
			// a namespaced branch name must never be reduced to its last segment: doing so would
			// resolve 20260806-dynamic-review-agents.md and close out an unnamed branch
			name:     "missing namespaced branch does not fall back to plan basename",
			arg:      "feature/20260806-dynamic-review-agents",
			errFrags: []string{"feature/20260806-dynamic-review-agents", "no local branch with this name"},
		},
		{
			name:     "missing worktree path does not fall back to plan basename",
			arg:      filepath.Join(".loopai", "worktrees", "20260806-dynamic-review-agents"),
			errFrags: []string{"20260806-dynamic-review-agents", "no local branch with this name"},
		},
		{name: "whitespace is trimmed", arg: "  dynamic-review-agents  ", want: "dynamic-review-agents"},
		{name: "empty identifier", arg: "   ", wantErr: "empty feature identifier"},
		{
			name:     "unknown identifier lists searched locations",
			arg:      "no-such-thing",
			errFrags: []string{"no-such-thing", plansDir, completedDir},
		},
		{
			name:     "plan resolves to missing branch",
			arg:      "20260801-already-merged",
			errFrags: []string{"already-merged", "already merged"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveFeatureBranch(fakeBranchChecker{branches: branches}, []string{t.TempDir()}, plansDir, tt.arg)
			if tt.wantErr != "" || len(tt.errFrags) > 0 {
				require.Error(t, err)
				assert.Empty(t, got)
				if tt.wantErr != "" {
					assert.Contains(t, err.Error(), tt.wantErr)
				}
				for _, frag := range tt.errFrags {
					assert.Contains(t, err.Error(), frag)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveFeatureBranchRelativePlansDir(t *testing.T) {
	repo := t.TempDir()
	plansDir := filepath.Join(repo, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(plansDir, "20260807-relative-plan.md"), []byte("# plan\n"), 0o600))

	t.Chdir(repo)

	checker := fakeBranchChecker{branches: []string{"relative-plan"}}
	got, err := resolveFeatureBranch(checker, []string{repo}, filepath.Join("docs", "plans"), "20260807-relative-plan")
	require.NoError(t, err)
	assert.Equal(t, "relative-plan", got)

	got, err = resolveFeatureBranch(checker, []string{repo}, filepath.Join("docs", "plans"),
		filepath.Join("docs", "plans", "20260807-relative-plan.md"))
	require.NoError(t, err)
	assert.Equal(t, "relative-plan", got)
}

func TestResolveFeatureBranchMissingPlansDir(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	_, err := resolveFeatureBranch(fakeBranchChecker{}, []string{t.TempDir()}, missing, "whatever")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "whatever")
}

func TestResolveFeatureBranchCaseInsensitiveFilesystem(t *testing.T) {
	repo := setupTestRepo(t)
	plansDir := filepath.Join(repo, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(plansDir, "20260807-MixedCase.md"), []byte("# plan\n"), 0o600))
	if _, err := os.Stat(filepath.Join(plansDir, "20260807-mixedcase.md")); err != nil {
		t.Skip("case-sensitive filesystem")
	}
	runGit(t, repo, "branch", "MixedCase")
	svc, err := git.NewService(repo, noopLogger())
	require.NoError(t, err)

	// the branch must come from the on-disk plan name, not from the case the caller typed
	got, err := resolveFeatureBranch(svc, []string{repo}, plansDir, "20260807-mixedcase")
	require.NoError(t, err)
	assert.Equal(t, "MixedCase", got)
}

func TestResolveFeatureBranchPrefersRecordedBranch(t *testing.T) {
	repo := setupTestRepo(t)
	plansDir := filepath.Join(repo, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	planFile := filepath.Join(plansDir, "20260806-login.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# plan\n"), 0o600))
	writeProgressRecord(t, repo, "progress-login.txt", planFile, "fix/login", 1)

	// "login" exists but is unrelated: the run recorded fix/login via --branch, so resolving the
	// plan must never hand --merge the collision victim
	checker := fakeBranchChecker{branches: []string{"master", "login", "fix/login"}}
	got, err := resolveFeatureBranch(checker, []string{repo}, plansDir, "20260806-login")
	require.NoError(t, err)
	assert.Equal(t, "fix/login", got)

	t.Run("recorded branch deleted reports the recorded name", func(t *testing.T) {
		_, err := resolveFeatureBranch(fakeBranchChecker{branches: []string{"master", "login"}}, []string{repo}, plansDir,
			"20260806-login")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "fix/login")
		assert.Contains(t, err.Error(), "already merged")
	})

	t.Run("unrecorded plan still derives from the filename", func(t *testing.T) {
		other := filepath.Join(plansDir, "20260807-signup.md")
		require.NoError(t, os.WriteFile(other, []byte("# plan\n"), 0o600))
		got, err := resolveFeatureBranch(fakeBranchChecker{branches: []string{"signup"}}, []string{repo}, plansDir,
			"20260807-signup")
		require.NoError(t, err)
		assert.Equal(t, "signup", got)
	})

	t.Run("newest record wins", func(t *testing.T) {
		writeProgressRecord(t, repo, "progress-login-rerun.txt", planFile, "fix/login-v2", 2)
		got, err := resolveFeatureBranch(fakeBranchChecker{branches: []string{"fix/login", "fix/login-v2"}},
			[]string{repo}, plansDir, "20260806-login")
		require.NoError(t, err)
		assert.Equal(t, "fix/login-v2", got)
	})
}

// TestResolveFeatureBranchIgnoresNonBranchCreatingRecords covers the review, codex-only, and plan
// runs that write their own record for the same plan, in the same directory and with a later
// mtime. their Branch header names whatever was checked out at the time, so honoring it would
// resolve the close-out to an unrelated branch that --merge then merges into base and deletes.
func TestResolveFeatureBranchIgnoresNonBranchCreatingRecords(t *testing.T) {
	branches := []string{"master", "fix/login", "unrelated"}

	for _, mode := range []string{"review", "codex-only", "plan"} {
		t.Run(mode+" record does not override the implementation run", func(t *testing.T) {
			repo := setupTestRepo(t)
			plansDir := filepath.Join(repo, "docs", "plans")
			require.NoError(t, os.MkdirAll(plansDir, 0o750))
			planFile := filepath.Join(plansDir, "20260806-login.md")
			require.NoError(t, os.WriteFile(planFile, []byte("# plan\n"), 0o600))
			writeProgressRecord(t, repo, "progress-20260806-login.txt", planFile, "fix/login", 1)
			writeProgressRecordMode(t, repo, "progress-20260806-login-"+mode+".txt", planFile, "unrelated", mode, 2)

			got, err := resolveFeatureBranch(fakeBranchChecker{branches: branches}, []string{repo}, plansDir, "20260806-login")
			require.NoError(t, err)
			assert.Equal(t, "fix/login", got)
		})
	}

	t.Run("review-only record falls back to filename derivation", func(t *testing.T) {
		repo := setupTestRepo(t)
		plansDir := filepath.Join(repo, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "20260806-login.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# plan\n"), 0o600))
		// a --review run on the base branch is the case that once produced the misleading
		// "already the base branch" error for a plan with a perfectly good feature branch
		writeProgressRecordMode(t, repo, "progress-20260806-login-review.txt", planFile, "master", "review", 1)

		got, err := resolveFeatureBranch(fakeBranchChecker{branches: []string{"master", "login"}}, []string{repo}, plansDir,
			"20260806-login")
		require.NoError(t, err)
		assert.Equal(t, "login", got)
	})

	t.Run("tasks-only and unknown modes still supply the branch", func(t *testing.T) {
		for _, mode := range []string{"tasks-only", "", "future-mode"} {
			repo := setupTestRepo(t)
			plansDir := filepath.Join(repo, "docs", "plans")
			require.NoError(t, os.MkdirAll(plansDir, 0o750))
			planFile := filepath.Join(plansDir, "20260806-login.md")
			require.NoError(t, os.WriteFile(planFile, []byte("# plan\n"), 0o600))
			writeProgressRecordMode(t, repo, "progress-20260806-login.txt", planFile, "fix/login", mode, 1)

			got, err := resolveFeatureBranch(fakeBranchChecker{branches: branches}, []string{repo}, plansDir, "20260806-login")
			require.NoError(t, err, "mode %q", mode)
			assert.Equal(t, "fix/login", got, "mode %q", mode)
		}
	})
}

// TestResolveFeatureBranchMatchesRecordAcrossPathSpellings covers the ways the located plan path
// and the recorded one legitimately differ. A miss falls back to deriving the branch from the
// filename, so each of these once resolved the unrelated "login" branch that --merge would then
// merge into base and delete.
func TestResolveFeatureBranchMatchesRecordAcrossPathSpellings(t *testing.T) {
	checker := fakeBranchChecker{branches: []string{"master", "login", "fix/login"}}

	t.Run("identifier typed in a different case", func(t *testing.T) {
		repo := setupTestRepo(t)
		plansDir := filepath.Join(repo, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "20260806-login.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# plan\n"), 0o600))
		if _, err := os.Stat(filepath.Join(plansDir, "20260806-LOGIN.md")); err != nil {
			t.Skip("case-sensitive filesystem")
		}
		writeProgressRecord(t, repo, "progress-login.txt", planFile, "fix/login", 1)

		got, err := resolveFeatureBranch(checker, []string{repo}, plansDir, "20260806-LOGIN")
		require.NoError(t, err)
		assert.Equal(t, "fix/login", got)
	})

	t.Run("plan present in both the active and completed directories", func(t *testing.T) {
		repo := setupTestRepo(t)
		plansDir := filepath.Join(repo, "docs", "plans")
		require.NoError(t, os.MkdirAll(filepath.Join(plansDir, "completed"), 0o750))
		planFile := filepath.Join(plansDir, "20260806-login.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# plan\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(plansDir, "completed", "20260806-login.md"),
			[]byte("# plan\n"), 0o600))
		writeProgressRecord(t, repo, "progress-login.txt", planFile, "fix/login", 1)

		got, err := resolveFeatureBranch(checker, []string{repo}, plansDir, "20260806-login")
		require.NoError(t, err)
		assert.Equal(t, "fix/login", got)
	})
}

// TestResolveFeatureBranchMatchesRecordOutsideRepo covers records whose plan path names no file
// inside the repository: a supported out-of-tree plans_dir, and a checkout moved after the run.
// Resolving the plan to a repo-contained file is what the PR-metadata half of the scan needs, not
// the branch lookup, and dropping the record here silently falls back to filename derivation - so
// --merge would merge and delete the unrelated "login" branch instead of the recorded "fix/login".
func TestResolveFeatureBranchMatchesRecordOutsideRepo(t *testing.T) {
	checker := fakeBranchChecker{branches: []string{"master", "login", "fix/login"}}

	t.Run("plans dir outside the repository", func(t *testing.T) {
		repo := setupTestRepo(t)
		plansDir := filepath.Join(t.TempDir(), "shared-plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "20260806-login.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# plan\n"), 0o600))
		writeProgressRecord(t, repo, "progress-login.txt", planFile, "fix/login", 1)

		got, err := resolveFeatureBranch(checker, []string{repo}, plansDir, "20260806-login")
		require.NoError(t, err)
		assert.Equal(t, "fix/login", got)
	})

	t.Run("record naming a path the checkout no longer has", func(t *testing.T) {
		repo := setupTestRepo(t)
		plansDir := filepath.Join(repo, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(plansDir, "20260806-login.md"), []byte("# plan\n"), 0o600))
		// the run recorded the absolute path of a checkout that has since been moved
		stale := filepath.Join(t.TempDir(), "old-checkout", "docs", "plans", "20260806-login.md")
		writeProgressRecord(t, repo, "progress-login.txt", stale, "fix/login", 1)

		got, err := resolveFeatureBranch(checker, []string{repo}, plansDir, "20260806-login")
		require.NoError(t, err)
		assert.Equal(t, "fix/login", got)
	})
}

// TestResolveCloseoutBranchReadsProgressFromPrimaryWorktree covers a close-out invoked from a
// linked worktree, which README advertises. A run started from the primary checkout records
// there, so scanning only the invoking worktree found no association and silently derived "login".
func TestResolveCloseoutBranchReadsProgressFromPrimaryWorktree(t *testing.T) {
	repo := setupTestRepo(t)
	plansDir := filepath.Join(repo, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	planFile := filepath.Join(plansDir, "20260806-login.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# plan\n"), 0o600))
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "add plan")
	writeProgressRecord(t, repo, "progress-login.txt", planFile, "fix/login", 1)
	runGit(t, repo, "branch", "fix/login")
	runGit(t, repo, "branch", "login")
	linked := filepath.Join(t.TempDir(), "wt")
	runGit(t, repo, "worktree", "add", linked, "fix/login")

	svc, err := git.NewService(linked, noopLogger())
	require.NoError(t, err)
	target := closeoutTarget{identifier: "20260806-login", plansDir: filepath.Join("docs", "plans")}
	got, err := resolveCloseoutBranch(svc, target, "--merge")
	require.NoError(t, err)
	assert.Equal(t, "fix/login", got)
}

// TestResolveCloseoutBranchReadsProgressFromInvokingWorktree covers the mirror case: the run was
// started inside a linked worktree, so the progress logger resolved .loopai/progress against that
// checkout and the record never reached the primary. Anchoring the scan at the primary alone
// missed it and fell back to deriving "login" from the plan filename - the unrelated branch
// --merge would then merge into base and delete.
func TestResolveCloseoutBranchReadsProgressFromInvokingWorktree(t *testing.T) {
	repo := setupTestRepo(t)
	plansDir := filepath.Join(repo, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	planFile := filepath.Join(plansDir, "20260806-login.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# plan\n"), 0o600))
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "add plan")
	runGit(t, repo, "branch", "fix/login")
	runGit(t, repo, "branch", "login")
	linked := filepath.Join(t.TempDir(), "wt")
	runGit(t, repo, "worktree", "add", linked, "fix/login")
	// the record lives only in the linked worktree, mirroring a run launched from inside it
	writeProgressRecord(t, linked, "progress-login.txt", planFile, "fix/login", 1)

	svc, err := git.NewService(linked, noopLogger())
	require.NoError(t, err)
	target := closeoutTarget{identifier: "20260806-login", plansDir: filepath.Join("docs", "plans")}
	got, err := resolveCloseoutBranch(svc, target, "--merge")
	require.NoError(t, err)
	assert.Equal(t, "fix/login", got)
}

// TestResolveCloseoutBranchReadsProgressFromThirdWorktree covers a run started inside a linked
// worktree that is neither the primary nor the checkout the close-out runs from. Scanning only
// those two missed the record and fell back to deriving "login" from the plan filename - the
// unrelated branch --merge would then merge into base and delete.
func TestResolveCloseoutBranchReadsProgressFromThirdWorktree(t *testing.T) {
	repo := setupTestRepo(t)
	plansDir := filepath.Join(repo, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	planFile := filepath.Join(plansDir, "20260806-login.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# plan\n"), 0o600))
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "add plan")
	runGit(t, repo, "branch", "fix/login")
	runGit(t, repo, "branch", "login")
	runGit(t, repo, "branch", "scratch")
	other := filepath.Join(t.TempDir(), "wt-other")
	runGit(t, repo, "worktree", "add", other, "scratch")
	// the record lives only in that third worktree, and the close-out runs from the primary
	writeProgressRecord(t, other, "progress-login.txt", planFile, "fix/login", 1)

	svc, err := git.NewService(repo, noopLogger())
	require.NoError(t, err)
	target := closeoutTarget{identifier: "20260806-login", plansDir: filepath.Join("docs", "plans")}
	got, err := resolveCloseoutBranch(svc, target, "--merge")
	require.NoError(t, err)
	assert.Equal(t, "fix/login", got)
}

// TestRecordedBranchForPlanAcrossRoots locks the cross-root precedence: both checkouts can hold
// records for the same plan, and the newest wins regardless of which root it came from.
func TestRecordedBranchForPlanAcrossRoots(t *testing.T) {
	primary, linked := t.TempDir(), t.TempDir()
	planFile := filepath.Join(primary, "docs", "plans", "20260806-login.md")

	t.Run("record found in the second root", func(t *testing.T) {
		writeProgressRecord(t, linked, "progress-login.txt", planFile, "fix/login", 1)
		got, err := recordedBranchForPlan([]string{primary, linked}, planFile)
		require.NoError(t, err)
		assert.Equal(t, "fix/login", got)
	})

	t.Run("newest record wins across roots", func(t *testing.T) {
		writeProgressRecord(t, primary, "progress-login-rerun.txt", planFile, "fix/login-v2", 2)
		got, err := recordedBranchForPlan([]string{primary, linked}, planFile)
		require.NoError(t, err)
		assert.Equal(t, "fix/login-v2", got)
	})

	t.Run("missing progress directory is not an error", func(t *testing.T) {
		got, err := recordedBranchForPlan([]string{t.TempDir()}, planFile)
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

// TestProgressRecordRoots checks that every registered worktree is scanned, with the primary
// first and the invoking checkout second, and that no directory is listed twice.
func TestProgressRecordRoots(t *testing.T) {
	repo := setupTestRepo(t)
	runGit(t, repo, "branch", "feature")
	runGit(t, repo, "branch", "other")
	linked := filepath.Join(t.TempDir(), "wt")
	runGit(t, repo, "worktree", "add", linked, "feature")
	third := filepath.Join(t.TempDir(), "wt-third")
	runGit(t, repo, "worktree", "add", third, "other")

	t.Run("invoked from the primary still covers the linked worktrees", func(t *testing.T) {
		svc, err := git.NewService(repo, noopLogger())
		require.NoError(t, err)
		roots, err := progressRecordRoots(svc)
		require.NoError(t, err)
		require.Len(t, roots, 3)
		assert.True(t, sameProgressRoot(repo, roots[0]))
		assert.True(t, containsProgressRoot(roots, linked))
		assert.True(t, containsProgressRoot(roots, third))
	})

	t.Run("invoked from a linked worktree yields primary then invoking", func(t *testing.T) {
		svc, err := git.NewService(third, noopLogger())
		require.NoError(t, err)
		roots, err := progressRecordRoots(svc)
		require.NoError(t, err)
		require.Len(t, roots, 3)
		assert.True(t, sameProgressRoot(repo, roots[0]))
		assert.True(t, sameProgressRoot(third, roots[1]))
		assert.True(t, containsProgressRoot(roots, linked))
	})
}

// containsProgressRoot reports whether roots names dir, comparing the way progressRecordRoots
// itself dedupes so a symlinked temp directory does not fail the assertion.
func containsProgressRoot(roots []string, dir string) bool {
	for _, root := range roots {
		if sameProgressRoot(root, dir) {
			return true
		}
	}
	return false
}

func TestRecordedPlanInRepo(t *testing.T) {
	parent := t.TempDir()
	repo := filepath.Join(parent, "repo")
	plansDir := filepath.Join(repo, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	inside := filepath.Join(plansDir, "20260806-login.md")
	require.NoError(t, os.WriteFile(inside, []byte("# plan\n"), 0o600))

	t.Run("plain containment returns the path unchanged", func(t *testing.T) {
		assert.Equal(t, inside, recordedPlanInRepo(repo, inside))
	})

	t.Run("path behind a symlinked root is re-anchored at the root", func(t *testing.T) {
		link := filepath.Join(parent, "link")
		require.NoError(t, os.Symlink(repo, link))
		// spelled through the link, so a lexical test alone would reject it
		got := recordedPlanInRepo(repo, filepath.Join(link, "docs", "plans", "20260806-login.md"))
		assert.Equal(t, inside, got)
	})

	t.Run("plan genuinely outside the repository is rejected", func(t *testing.T) {
		outside := filepath.Join(parent, "elsewhere.md")
		require.NoError(t, os.WriteFile(outside, []byte("# plan\n"), 0o600))
		assert.Empty(t, recordedPlanInRepo(repo, outside))
	})

	t.Run("symlinked plan is rejected without following it", func(t *testing.T) {
		outside := filepath.Join(parent, "secret.md")
		require.NoError(t, os.WriteFile(outside, []byte("# secret\n"), 0o600))
		linked := filepath.Join(plansDir, "20260806-linked.md")
		require.NoError(t, os.Symlink(outside, linked))
		assert.Empty(t, recordedPlanInRepo(repo, linked))
	})

	t.Run("missing path is rejected", func(t *testing.T) {
		assert.Empty(t, recordedPlanInRepo(repo, filepath.Join(plansDir, "absent.md")))
	})

	t.Run("directory is rejected", func(t *testing.T) {
		assert.Empty(t, recordedPlanInRepo(repo, plansDir))
	})
}

// writeProgressRecord creates a progress file carrying the plan-to-branch association header.
// age orders the fixture's mtime explicitly so newest-record-wins tie-breaks are deterministic.
func writeProgressRecord(t *testing.T, repo, name, planFile, branch string, age int) {
	t.Helper()
	writeProgressRecordMode(t, repo, name, planFile, branch, "full", age)
}

// writeProgressRecordMode is writeProgressRecord with an explicit Mode header, covering the
// non-branch-creating runs whose Branch line names the checked-out branch rather than a feature.
func writeProgressRecordMode(t *testing.T, repo, name, planFile, branch, mode string, age int) {
	t.Helper()
	dir := filepath.Join(repo, ".loopai", "progress")
	require.NoError(t, os.MkdirAll(dir, 0o750))
	path := filepath.Join(dir, name)
	body := fmt.Sprintf("Plan: %s\nBranch: %s\nMode: %s\n", planFile, branch, mode)
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	stamp := time.Date(2026, 8, 7, 12, 0, age, 0, time.UTC)
	require.NoError(t, os.Chtimes(path, stamp, stamp))
}

// TestParseProgressAssociationStopsAtHeader locks the header-block boundary. Records written
// before the header carried Mode never satisfy a three-field stop condition, so a scan that keyed
// on collected fields ran into the log body, where executor output beginning with "Branch: " would
// replace the recorded branch - the branch --merge <plan> then merges into base and deletes.
func TestParseProgressAssociationStopsAtHeader(t *testing.T) {
	// an un-prefixed body line is what the boundary has to defend against: the current logger
	// timestamps everything it streams, but the parser must not depend on that to stay correct
	const body = "----\nBranch: other-branch\nPlan: /tmp/other.md\n"
	tests := []struct {
		name                 string
		content              string
		wantPlan, wantBranch string
		wantMode             string
	}{
		{
			name:       "complete header",
			content:    "# Loopai Progress Log\nPlan: docs/plans/login.md\nBranch: fix/login\nMode: full\n" + separatorLine() + "\n\n" + body,
			wantPlan:   "docs/plans/login.md",
			wantBranch: "fix/login",
			wantMode:   "full",
		},
		{
			name:       "legacy header without mode",
			content:    "# Loopai Progress Log\nPlan: docs/plans/login.md\nBranch: fix/login\n" + separatorLine() + "\n\n" + body,
			wantPlan:   "docs/plans/login.md",
			wantBranch: "fix/login",
		},
		{
			name:       "legacy header with crlf line endings",
			content:    "# Loopai Progress Log\r\nPlan: docs/plans/login.md\r\nBranch: fix/login\r\n" + separatorLine() + "\r\n\r\n" + body,
			wantPlan:   "docs/plans/login.md",
			wantBranch: "fix/login",
		},
		{
			name:       "truncated record with no separator",
			content:    "# Loopai Progress Log\nPlan: docs/plans/login.md\nBranch: fix/login\n",
			wantPlan:   "docs/plans/login.md",
			wantBranch: "fix/login",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			planPath, branch, mode := parseProgressAssociation(tc.content)
			assert.Equal(t, tc.wantPlan, planPath)
			assert.Equal(t, tc.wantBranch, branch)
			assert.Equal(t, tc.wantMode, mode)
		})
	}
}

// TestResolveFeatureBranchIgnoresBranchLineInLogBody is the end-to-end form of the same guarantee:
// a legacy record whose body mentions another branch must still resolve the close-out to the
// branch its header names.
func TestResolveFeatureBranchIgnoresBranchLineInLogBody(t *testing.T) {
	repo := setupTestRepo(t)
	plansDir := filepath.Join(repo, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	planFile := filepath.Join(plansDir, "20260806-login.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# plan\n"), 0o600))

	progressDir := filepath.Join(repo, ".loopai", "progress")
	require.NoError(t, os.MkdirAll(progressDir, 0o750))
	record := fmt.Sprintf("# Loopai Progress Log\nPlan: %s\nBranch: fix/login\n%s\n\nBranch: master\n",
		planFile, separatorLine())
	require.NoError(t, os.WriteFile(filepath.Join(progressDir, "progress-20260806-login.txt"), []byte(record), 0o600))

	got, err := resolveFeatureBranch(fakeBranchChecker{branches: []string{"master", "login", "fix/login"}},
		[]string{repo}, plansDir, "20260806-login")
	require.NoError(t, err)
	assert.Equal(t, "fix/login", got)
}

// separatorLine mirrors the 60-dash header terminator pkg/progress writes.
func separatorLine() string {
	return strings.Repeat("-", 60)
}

func TestResolveCloseoutBranchAnchorsPlansDirAtRepoRoot(t *testing.T) {
	dir := setupTestRepo(t)
	runGit(t, dir, "branch", "feature")
	writeFeaturePlan(t, dir)
	svc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	nested := filepath.Join(dir, "nested")
	require.NoError(t, os.MkdirAll(nested, 0o750))
	t.Chdir(nested)

	target := closeoutTarget{identifier: "20260807-feature", plansDir: filepath.Join("docs", "plans")}
	got, err := resolveCloseoutBranch(svc, target, "--merge")
	require.NoError(t, err)
	assert.Equal(t, "feature", got)
}

func TestValidateCloseoutFlagsFeatureArgument(t *testing.T) {
	tests := []struct {
		name    string
		opts    opts
		wantErr string
	}{
		{name: "merge with feature argument", opts: opts{mergeSet: true, PlanFile: "dynamic-review-agents"}},
		{name: "merge with base and feature argument", opts: opts{Merge: "release/13", PlanFile: "docs/plans/20260807-x.md"}},
		{name: "pr with feature argument", opts: opts{prSet: true, PlanFile: "dynamic-review-agents"}},
		{name: "report with feature argument", opts: opts{Report: true, PlanFile: "dynamic-review-agents"}},
		{name: "plan file alone stays a run", opts: opts{PlanFile: "docs/plans/20260807-x.md"}},
		{
			name:    "merge with feature argument and mode flag",
			opts:    opts{mergeSet: true, PlanFile: "feature", Review: true},
			wantErr: "--merge cannot be combined",
		},
		{
			name:    "pr with feature argument and mode flag",
			opts:    opts{prSet: true, PlanFile: "feature", Worktree: true},
			wantErr: "--pr cannot be combined",
		},
		{
			name:    "merge and pr together",
			opts:    opts{mergeSet: true, prSet: true, PlanFile: "feature"},
			wantErr: "--pr cannot be combined",
		},
		{
			name:    "report with merge",
			opts:    opts{Report: true, mergeSet: true, PlanFile: "feature"},
			wantErr: "--report cannot be combined",
		},
		{
			name:    "clear with feature argument",
			opts:    opts{Clear: true, PlanFile: "feature"},
			wantErr: "--clear cannot be combined",
		},
		{
			name:    "clear with merge and feature argument",
			opts:    opts{Clear: true, mergeSet: true, PlanFile: "feature"},
			wantErr: "--clear cannot be combined",
		},
		{
			// "--merge release/13 feature" parses release/13 as the feature, so accepting the
			// surplus positional would merge and delete the base branch the caller meant to set
			name:    "merge with surplus positional",
			opts:    opts{mergeSet: true, PlanFile: "release/13", extraArgs: []string{"feature"}},
			wantErr: "--merge accepts at most one feature argument, got 2; use --merge=<base>",
		},
		{
			name:    "pr with surplus positional",
			opts:    opts{prSet: true, PlanFile: "release/13", extraArgs: []string{"feature"}},
			wantErr: "--pr accepts at most one feature argument, got 2; use --pr=<base>",
		},
		{
			name:    "report with surplus positional",
			opts:    opts{Report: true, PlanFile: "feature", extraArgs: []string{"other"}},
			wantErr: "--report accepts at most one feature argument, got 2",
		},
		{
			name:    "merge with two surplus positionals",
			opts:    opts{mergeSet: true, PlanFile: "a", extraArgs: []string{"b", "c"}},
			wantErr: "got 3",
		},
		{name: "surplus positional without closeout stays a run", opts: opts{PlanFile: "a", extraArgs: []string{"b"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateFlags(tt.opts)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// writeFeaturePlan creates a plan file for the "feature" branch in repo's plans directory
// and returns the plans directory.
func writeFeaturePlan(t *testing.T, repo string) string {
	t.Helper()
	plansDir := filepath.Join(repo, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	planFile := filepath.Join(plansDir, "20260807-feature.md")
	require.NoError(t, os.WriteFile(planFile, []byte("# plan\n\n## Overview\n\nplan body\n"), 0o600))
	return plansDir
}

func TestRunMergeCommandExplicitFeature(t *testing.T) {
	makeFeature := func(t *testing.T, dir string) *git.Service {
		t.Helper()
		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "feature")
		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		return svc
	}

	t.Run("plan basename resolves to feature branch", func(t *testing.T) {
		dir := setupTestRepo(t)
		svc := makeFeature(t, dir)
		plansDir := writeFeaturePlan(t, dir)
		runGit(t, dir, "add", "docs")
		runGit(t, dir, "commit", "-m", "add plan")
		target := closeoutTarget{identifier: "20260807-feature", plansDir: plansDir}

		require.NoError(t, runMergeCommand(t.Context(), svc, "master", target, &recordingStatusClearer{}, io.Discard))
		assert.False(t, branchExists(t, dir, "feature"))
	})

	t.Run("unknown feature reports resolver error", func(t *testing.T) {
		dir := setupTestRepo(t)
		svc := makeFeature(t, dir)
		plansDir := writeFeaturePlan(t, dir)
		runGit(t, dir, "add", "docs")
		runGit(t, dir, "commit", "-m", "add plan")
		clearer := &recordingStatusClearer{}

		err := runMergeCommand(t.Context(), svc, "master",
			closeoutTarget{identifier: "no-such-feature", plansDir: plansDir}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no-such-feature")
		assert.Zero(t, clearer.calls)
		assert.True(t, branchExists(t, dir, "feature"))
	})

	t.Run("merges from primary checkout without a feature worktree", func(t *testing.T) {
		dir := setupTestRepo(t)
		svc := makeFeature(t, dir)
		runGit(t, dir, "checkout", "master")
		clearer := &recordingStatusClearer{}
		var output bytes.Buffer

		require.NoError(t, runMergeCommand(t.Context(), svc, "master",
			closeoutTarget{identifier: "feature"}, clearer, &output))
		assert.Equal(t, "master", currentGitBranch(t, dir))
		assert.False(t, branchExists(t, dir, "feature"))
		assert.FileExists(t, filepath.Join(dir, "feature.txt"))
		assert.Equal(t, 1, clearer.calls)
		assert.Contains(t, output.String(), "feature into master (fast-forward)")
		assert.NotContains(t, output.String(), "worktree", "nothing was removed, so name no worktree")
	})

	t.Run("merges from primary checkout with a base merge commit", func(t *testing.T) {
		dir := setupTestRepo(t)
		svc := makeFeature(t, dir)
		runGit(t, dir, "checkout", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o600))
		runGit(t, dir, "add", "base.txt")
		runGit(t, dir, "commit", "-m", "advance base")
		var output bytes.Buffer

		require.NoError(t, runMergeCommand(t.Context(), svc, "master",
			closeoutTarget{identifier: "feature"}, &recordingStatusClearer{}, &output))
		assert.Equal(t, "master", currentGitBranch(t, dir))
		assert.False(t, branchExists(t, dir, "feature"))
		assert.Contains(t, output.String(), "feature into master (merge commit)")
		assert.Equal(t, "feature\n", gitOutput(t, dir, "show", "master:feature.txt"))
	})

	t.Run("merges from an unrelated worktree without a feature worktree", func(t *testing.T) {
		dir := setupTestRepo(t)
		mainSvc := makeFeature(t, dir)
		require.NoError(t, mainSvc.EnsureLocalGitignore())
		runGit(t, dir, "checkout", "master")
		runGit(t, dir, "branch", "sidebar", "master")
		sidePath := filepath.Join(t.TempDir(), "sidebar")
		runGit(t, dir, "worktree", "add", sidePath, "sidebar")
		t.Cleanup(func() { _ = mainSvc.RemoveWorktree(sidePath) })
		sideSvc, err := git.NewService(sidePath, noopLogger())
		require.NoError(t, err)

		require.NoError(t, runMergeCommand(t.Context(), sideSvc, "master",
			closeoutTarget{identifier: "feature"}, &recordingStatusClearer{}, io.Discard))
		assert.False(t, branchExists(t, dir, "feature"))
		assert.Equal(t, "feature\n", gitOutput(t, dir, "show", "master:feature.txt"))
		assert.Equal(t, "master", currentGitBranch(t, dir))
		assert.Equal(t, "sidebar", currentGitBranch(t, sidePath))
	})

	t.Run("removes a registered feature worktree", func(t *testing.T) {
		dir := setupTestRepo(t)
		mainSvc := makeFeature(t, dir)
		require.NoError(t, mainSvc.EnsureLocalGitignore())
		runGit(t, dir, "checkout", "master")
		worktreePath := filepath.Join(dir, ".loopai", "worktrees", "feature")
		runGit(t, dir, "worktree", "add", worktreePath, "feature")
		clearer := &recordingStatusClearer{}
		var output bytes.Buffer

		require.NoError(t, runMergeCommand(t.Context(), mainSvc, "master",
			closeoutTarget{identifier: "feature"}, clearer, &output))
		assert.NoDirExists(t, worktreePath)
		assert.False(t, branchExists(t, dir, "feature"))
		assert.FileExists(t, filepath.Join(dir, "feature.txt"))
		assert.Equal(t, 1, clearer.calls)
		// with an explicit feature the removed directory is resolved from the worktree list rather
		// than being the caller's own, so name it: removal takes ignored files with it. the printed
		// path is Git's, which resolves symlinks such as macOS /var -> /private/var
		assert.Contains(t, output.String(), "deleted branch feature and worktree ")
		assert.Contains(t, output.String(), filepath.Join(".loopai", "worktrees", "feature"))
	})

	t.Run("stale feature worktree registration reports prune guidance", func(t *testing.T) {
		dir := setupTestRepo(t)
		mainSvc := makeFeature(t, dir)
		require.NoError(t, mainSvc.EnsureLocalGitignore())
		runGit(t, dir, "checkout", "master")
		worktreePath := filepath.Join(dir, ".loopai", "worktrees", "feature")
		runGit(t, dir, "worktree", "add", worktreePath, "feature")
		// the registration survives a hand-deleted directory until it is pruned
		require.NoError(t, os.RemoveAll(worktreePath))
		t.Cleanup(func() { runGit(t, dir, "worktree", "prune") })
		clearer := &recordingStatusClearer{}

		err := runMergeCommand(t.Context(), mainSvc, "master",
			closeoutTarget{identifier: "feature"}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "git worktree prune")
		assert.True(t, branchExists(t, dir, "feature"))
		assert.Zero(t, clearer.calls)
	})

	t.Run("dirty feature worktree is refused", func(t *testing.T) {
		dir := setupTestRepo(t)
		mainSvc := makeFeature(t, dir)
		require.NoError(t, mainSvc.EnsureLocalGitignore())
		runGit(t, dir, "checkout", "master")
		worktreePath := filepath.Join(dir, ".loopai", "worktrees", "feature")
		runGit(t, dir, "worktree", "add", worktreePath, "feature")
		t.Cleanup(func() { _ = mainSvc.RemoveWorktree(worktreePath) })
		require.NoError(t, os.WriteFile(filepath.Join(worktreePath, "feature.txt"), []byte("dirty\n"), 0o600))
		clearer := &recordingStatusClearer{}

		err := runMergeCommand(t.Context(), mainSvc, "master",
			closeoutTarget{identifier: "feature"}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "clean feature worktree")
		assert.True(t, branchExists(t, dir, "feature"))
		assert.DirExists(t, worktreePath)
		assert.Zero(t, clearer.calls)
	})

	t.Run("dirty primary checkout holding the feature is refused", func(t *testing.T) {
		dir := setupTestRepo(t)
		mainSvc := makeFeature(t, dir)
		require.NoError(t, mainSvc.EnsureLocalGitignore())
		runGit(t, dir, "branch", "sidebar", "master")
		sidePath := filepath.Join(t.TempDir(), "sidebar")
		runGit(t, dir, "worktree", "add", sidePath, "sidebar")
		t.Cleanup(func() { _ = mainSvc.RemoveWorktree(sidePath) })
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("dirty\n"), 0o600))
		sideSvc, err := git.NewService(sidePath, noopLogger())
		require.NoError(t, err)
		clearer := &recordingStatusClearer{}

		err = runMergeCommand(t.Context(), sideSvc, "master",
			closeoutTarget{identifier: "feature"}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "clean feature worktree")
		assert.True(t, branchExists(t, dir, "feature"))
		assert.Equal(t, "feature", currentGitBranch(t, dir))
		assert.Zero(t, clearer.calls)
	})

	t.Run("feature resolving to the base branch is refused", func(t *testing.T) {
		dir := setupTestRepo(t)
		svc := makeFeature(t, dir)
		runGit(t, dir, "checkout", "master")
		clearer := &recordingStatusClearer{}

		err := runMergeCommand(t.Context(), svc, "master",
			closeoutTarget{identifier: "master"}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already the base branch")
		assert.True(t, branchExists(t, dir, "feature"))
		assert.Zero(t, clearer.calls)
	})

	t.Run("conflict aborts and keeps the feature branch", func(t *testing.T) {
		dir := setupTestRepo(t)
		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("feature\n"), 0o600))
		runGit(t, dir, "commit", "-am", "feature change")
		runGit(t, dir, "checkout", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("base\n"), 0o600))
		runGit(t, dir, "commit", "-am", "base change")
		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		clearer := &recordingStatusClearer{}

		err = runMergeCommand(t.Context(), svc, "master",
			closeoutTarget{identifier: "feature"}, clearer, io.Discard)
		require.ErrorIs(t, err, git.ErrMergeConflict)
		assert.Contains(t, err.Error(), "conflicted and was aborted")
		assert.Equal(t, "master", currentGitBranch(t, dir))
		assert.True(t, branchExists(t, dir, "feature"))
		assert.Zero(t, clearer.calls)
		assert.Empty(t, strings.TrimSpace(gitOutput(t, dir, "status", "--porcelain")))
	})

	t.Run("explicit base combines with an explicit feature", func(t *testing.T) {
		dir := setupTestRepo(t)
		runGit(t, dir, "checkout", "-b", "release/13")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "release.txt"), []byte("release\n"), 0o600))
		runGit(t, dir, "add", "release.txt")
		runGit(t, dir, "commit", "-m", "release")
		makeFeature(t, dir)
		runGit(t, dir, "checkout", "master")
		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		require.NoError(t, runMergeCommand(t.Context(), svc, "release/13",
			closeoutTarget{identifier: "feature"}, &recordingStatusClearer{}, io.Discard))
		assert.False(t, branchExists(t, dir, "feature"))
		assert.Equal(t, "feature\n", gitOutput(t, dir, "show", "release/13:feature.txt"))
		assert.Equal(t, "master", currentGitBranch(t, dir), "the invoking checkout must be restored")
		assert.Empty(t, strings.TrimSpace(gitOutput(t, dir, "ls-tree", "--name-only", "master", "feature.txt")),
			"master must not receive the merge when an explicit base is given")
	})

	t.Run("dirty unrelated worktree does not block the merge", func(t *testing.T) {
		dir := setupTestRepo(t)
		mainSvc := makeFeature(t, dir)
		require.NoError(t, mainSvc.EnsureLocalGitignore())
		runGit(t, dir, "checkout", "master")
		runGit(t, dir, "branch", "sidebar", "master")
		sidePath := filepath.Join(t.TempDir(), "sidebar")
		runGit(t, dir, "worktree", "add", sidePath, "sidebar")
		t.Cleanup(func() { _ = mainSvc.RemoveWorktree(sidePath) })
		require.NoError(t, os.WriteFile(filepath.Join(sidePath, "scratch.txt"), []byte("wip\n"), 0o600))
		sideSvc, err := git.NewService(sidePath, noopLogger())
		require.NoError(t, err)

		require.NoError(t, runMergeCommand(t.Context(), sideSvc, "master",
			closeoutTarget{identifier: "feature"}, &recordingStatusClearer{}, io.Discard))
		assert.False(t, branchExists(t, dir, "feature"))
		assert.Equal(t, "feature\n", gitOutput(t, dir, "show", "master:feature.txt"))
		assert.FileExists(t, filepath.Join(sidePath, "scratch.txt"))
	})

	t.Run("dirty invoking checkout holding the feature is refused", func(t *testing.T) {
		dir := setupTestRepo(t)
		svc := makeFeature(t, dir)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("dirty\n"), 0o600))
		clearer := &recordingStatusClearer{}

		err := runMergeCommand(t.Context(), svc, "master",
			closeoutTarget{identifier: "feature"}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "clean feature worktree")
		assert.True(t, branchExists(t, dir, "feature"))
		assert.Zero(t, clearer.calls)
	})

	t.Run("base checked out in another worktree is refused", func(t *testing.T) {
		dir := setupTestRepo(t)
		mainSvc := makeFeature(t, dir)
		require.NoError(t, mainSvc.EnsureLocalGitignore())
		basePath := filepath.Join(t.TempDir(), "base")
		runGit(t, dir, "worktree", "add", basePath, "master")
		t.Cleanup(func() { _ = mainSvc.RemoveWorktree(basePath) })
		baseSvc, err := git.NewService(basePath, noopLogger())
		require.NoError(t, err)
		clearer := &recordingStatusClearer{}

		err = runMergeCommand(t.Context(), baseSvc, "master",
			closeoutTarget{identifier: "feature"}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `is checked out at`)
		assert.True(t, branchExists(t, dir, "feature"))
		assert.Equal(t, "feature", currentGitBranch(t, dir))
		assert.Zero(t, clearer.calls)
	})

	t.Run("detached HEAD without an identifier names the flag", func(t *testing.T) {
		dir := setupTestRepo(t)
		makeFeature(t, dir)
		runGit(t, dir, "checkout", "--detach", "master")
		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		clearer := &recordingStatusClearer{}

		err = runMergeCommand(t.Context(), svc, "master", closeoutTarget{}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--merge requires a checked-out feature branch")
		assert.True(t, branchExists(t, dir, "feature"))
		assert.Zero(t, clearer.calls)
	})

	t.Run("detached primary checkout merges an explicit feature", func(t *testing.T) {
		dir := setupTestRepo(t)
		makeFeature(t, dir)
		runGit(t, dir, "checkout", "--detach", "master")
		originalHead := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		require.NoError(t, runMergeCommand(t.Context(), svc, "master",
			closeoutTarget{identifier: "feature"}, &recordingStatusClearer{}, io.Discard))
		assert.False(t, branchExists(t, dir, "feature"))
		assert.Equal(t, "feature\n", gitOutput(t, dir, "show", "master:feature.txt"))
		assert.Empty(t, currentGitBranch(t, dir))
		assert.Equal(t, originalHead, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD")))
	})
}

func TestRunPRCommandExplicitFeatureResolverError(t *testing.T) {
	dir := setupTestRepo(t)
	plansDir := writeFeaturePlan(t, dir)
	svc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "gh"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	clearer := &recordingStatusClearer{}

	err = runPRCommand(t.Context(), svc, "master",
		closeoutTarget{identifier: "no-such-feature", plansDir: plansDir}, clearer, io.Discard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no-such-feature")
	assert.Zero(t, clearer.calls)
}

func TestRunPRCommandDetachedHeadWithoutIdentifier(t *testing.T) {
	dir := setupTestRepo(t)
	runGit(t, dir, "checkout", "--detach", "master")
	svc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "gh"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	clearer := &recordingStatusClearer{}

	err = runPRCommand(t.Context(), svc, "master", closeoutTarget{}, clearer, io.Discard)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--pr requires a checked-out feature branch")
	assert.Zero(t, clearer.calls)
}

func TestRunPRCommandExplicitFeature(t *testing.T) {
	// setupBaseCheckout builds a repo whose primary checkout stays on master while the feature
	// branch carries the commits, mirroring a close-out started from the main checkout.
	setupBaseCheckout := func(t *testing.T) (dir, remote string, svc *git.Service) {
		t.Helper()
		dir = setupTestRepo(t)
		remote = filepath.Join(t.TempDir(), "origin.git")
		runGit(t, filepath.Dir(remote), "init", "--bare", remote)
		runGit(t, dir, "remote", "add", "origin", "https://github.com/acme/repo.git")
		runGit(t, dir, "checkout", "-b", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("one\ntwo\n"), 0o600))
		runGit(t, dir, "add", "feature.txt")
		runGit(t, dir, "commit", "-m", "feature")
		runGit(t, dir, "checkout", "master")

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(plansDir, "20260802-feature.md"),
			[]byte("# Feature PR\n\n## Overview\n\nImplements feature.\n"), 0o600))

		realGit, err := exec.LookPath("git")
		require.NoError(t, err)
		t.Setenv("PR_TEST_REAL_GIT", realGit)
		t.Setenv("PR_TEST_REMOTE", remote)
		gitWrapper := filepath.Join(t.TempDir(), "git-wrapper")
		writeExecutable(t, gitWrapper, "#!/bin/sh\nif [ \"$1\" = push ]; then\n  refspec=$4\n  \"$PR_TEST_REAL_GIT\" push \"$PR_TEST_REMOTE\" \"$refspec\" || exit $?\n  exit 0\nfi\nexec \"$PR_TEST_REAL_GIT\" \"$@\"\n")
		svc, err = git.NewService(dir, noopLogger(), gitWrapper)
		require.NoError(t, err)
		return dir, remote, svc
	}

	stubGh := func(t *testing.T) (argsLog, bodyLog string) {
		t.Helper()
		binDir := t.TempDir()
		argsLog = filepath.Join(binDir, "gh-args.log")
		bodyLog = filepath.Join(binDir, "gh-body.log")
		writeExecutable(t, filepath.Join(binDir, "gh"), "#!/bin/sh\nif [ \"$1\" = repo ]; then\n  printf '%s\\n' 'acme/repo'\n  exit 0\nfi\nprintf '%s\\n' \"$@\" > \"$GH_ARGS_LOG\"\ncat > \"$GH_BODY_LOG\"\nprintf '%s\\n' 'https://github.com/acme/repo/pull/7'\n")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("GH_ARGS_LOG", argsLog)
		t.Setenv("GH_BODY_LOG", bodyLog)
		return argsLog, bodyLog
	}

	t.Run("branch name pushes and creates the PR without checking it out", func(t *testing.T) {
		dir, remote, svc := setupBaseCheckout(t)
		runGit(t, dir, "checkout", "feature")
		writePRReport(t, dir, "20260802-feature.report.md", prReportFixture)
		runGit(t, dir, "add", "docs/plans/completed")
		runGit(t, dir, "commit", "-m", "completion report")
		runGit(t, dir, "checkout", "master")
		assert.NoFileExists(t, filepath.Join(dir, "docs", "plans", "completed", "20260802-feature.report.md"))
		argsLog, bodyLog := stubGh(t)
		clearer := &recordingStatusClearer{}
		var output bytes.Buffer

		require.NoError(t, runPRCommand(t.Context(), svc, "master",
			closeoutTarget{identifier: "feature", plansDir: filepath.Join(dir, "docs", "plans")}, clearer, &output))
		assert.Equal(t, "https://github.com/acme/repo/pull/7\n", output.String())
		assert.Equal(t, 1, clearer.calls)
		assert.Equal(t, "master", currentGitBranch(t, dir), "the primary checkout must stay on the base branch")
		assert.True(t, branchExists(t, dir, "feature"))

		args, err := os.ReadFile(argsLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, err)
		assert.Contains(t, string(args), "--base\nmaster\n--head\nfeature\n--title\nFeature PR\n")
		body, err := os.ReadFile(bodyLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, err)
		assert.Contains(t, string(body), "Delivered report-backed PRs.")
		assert.Contains(t, string(body), "## Merge danger")
		assert.Contains(t, string(body), "<details><summary>External review</summary>")
		assert.Contains(t, string(body), "<details><summary>Validation</summary>")
		stats, err := svc.BranchDiffStats("master", "feature")
		require.NoError(t, err)
		assert.Contains(t, string(body), fmt.Sprintf("- Files changed: %d\n- Additions: %d\n- Deletions: %d",
			stats.Files, stats.Additions, stats.Deletions), "diff stats must describe the named branch, not HEAD")

		localHead := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "feature"))
		assert.Equal(t, localHead, strings.TrimSpace(gitOutput(t, remote, "rev-parse", "refs/heads/feature")))
	})

	t.Run("plan basename resolves to the feature branch", func(t *testing.T) {
		dir, _, svc := setupBaseCheckout(t)
		argsLog, bodyLog := stubGh(t)

		require.NoError(t, runPRCommand(t.Context(), svc, "master",
			closeoutTarget{identifier: "20260802-feature", plansDir: filepath.Join(dir, "docs", "plans")},
			&recordingStatusClearer{}, io.Discard))
		args, err := os.ReadFile(argsLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, err)
		assert.Contains(t, string(args), "--head\nfeature\n")
		body, err := os.ReadFile(bodyLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, err)
		assert.Contains(t, string(body), "Implements feature.")
		assert.NotContains(t, string(body), "<details>")
	})

	t.Run("plan path resolves to the feature branch", func(t *testing.T) {
		dir, _, svc := setupBaseCheckout(t)
		argsLog, _ := stubGh(t)
		plansDir := filepath.Join(dir, "docs", "plans")

		require.NoError(t, runPRCommand(t.Context(), svc, "master",
			closeoutTarget{identifier: filepath.Join(plansDir, "20260802-feature.md"), plansDir: plansDir},
			&recordingStatusClearer{}, io.Discard))
		args, err := os.ReadFile(argsLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, err)
		assert.Contains(t, string(args), "--head\nfeature\n")
	})

	t.Run("feature resolving to the base branch is refused", func(t *testing.T) {
		dir, _, svc := setupBaseCheckout(t)
		stubGh(t)
		clearer := &recordingStatusClearer{}

		err := runPRCommand(t.Context(), svc, "master",
			closeoutTarget{identifier: "master", plansDir: filepath.Join(dir, "docs", "plans")}, clearer, io.Discard)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already the base branch")
		assert.Contains(t, err.Error(), "name a different feature")
		assert.Zero(t, clearer.calls)
	})
}

func TestRunCloseoutCommandRoutesPositionalFeature(t *testing.T) {
	dir := setupTestRepo(t)
	plansDir := writeFeaturePlan(t, dir)
	runGit(t, dir, "add", "docs")
	runGit(t, dir, "commit", "-m", "add plan")
	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "gh"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(dir)
	cfg := &config.Config{PlansDir: plansDir}

	t.Run("merge", func(t *testing.T) {
		err := runCloseoutCommand(t.Context(), opts{mergeSet: true, PlanFile: "no-such-feature"}, cfg, testColors())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no-such-feature")
	})

	t.Run("pr", func(t *testing.T) {
		err := runCloseoutCommand(t.Context(), opts{prSet: true, PlanFile: "no-such-feature"}, cfg, testColors())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no-such-feature")
	})
}

func TestRunReportCommand(t *testing.T) {
	for _, branch := range []string{"feature", "custom/report-branch"} {
		t.Run("deleted branch "+branch, func(t *testing.T) {
			dir := setupTestRepo(t)
			plansDir := filepath.Join(dir, "docs", "plans")
			completedDir := filepath.Join(plansDir, "completed")
			require.NoError(t, os.MkdirAll(completedDir, 0o750))
			planFile := filepath.Join(completedDir, "20260906-feature.md")
			const report = "# Report: merged feature\n"
			runGit(t, dir, "checkout", "-b", branch)
			require.NoError(t, os.WriteFile(planFile, []byte("# Feature\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(completedDir, "20260906-feature.report.md"), []byte(report), 0o600))
			runGit(t, dir, "add", "docs/plans/completed")
			runGit(t, dir, "commit", "-m", "archive with report")
			runGit(t, dir, "checkout", "master")
			runGit(t, dir, "merge", "--ff-only", branch)
			runGit(t, dir, "branch", "-d", branch)
			if branch != "feature" {
				writeProgressRecord(t, dir, "progress-feature.txt", planFile, branch, 1)
			}

			svc, err := git.NewService(dir, noopLogger())
			require.NoError(t, err)
			var out bytes.Buffer
			err = runReportCommand(t.Context(), svc, closeoutTarget{identifier: branch, plansDir: plansDir}, &out)
			require.NoError(t, err)
			assert.Equal(t, "branch: (merged)\n\n"+report, out.String())
		})
	}

	t.Run("exact branch wins over unrelated same-named plan", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		completedDir := filepath.Join(plansDir, "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		for _, name := range []string{"foo", "actual-plan"} {
			require.NoError(t, os.WriteFile(filepath.Join(completedDir, name+".md"), []byte("# "+name), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(completedDir, name+".report.md"), []byte("# Report: "+name+"\n"), 0o600))
		}
		runGit(t, dir, "add", "docs/plans/completed")
		runGit(t, dir, "commit", "-m", "archive both plans")
		runGit(t, dir, "branch", "foo")
		runGit(t, dir, "branch", "bar")
		writeProgressRecord(t, dir, "progress-actual.txt", filepath.Join(completedDir, "actual-plan.md"), "foo", 1)
		writeProgressRecord(t, dir, "progress-foo.txt", filepath.Join(completedDir, "foo.md"), "bar", 2)

		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		var out bytes.Buffer
		require.NoError(t, runReportCommand(t.Context(), svc, closeoutTarget{identifier: "foo", plansDir: plansDir}, &out))
		assert.Equal(t, "branch: foo\n\n# Report: actual-plan\n", out.String())
		out.Reset()
		require.NoError(t, runReportCommand(t.Context(), svc, closeoutTarget{identifier: "foo.md", plansDir: plansDir}, &out))
		assert.Equal(t, "branch: bar\n\n# Report: foo\n", out.String())
	})

	t.Run("same-named tag cannot shadow feature report", func(t *testing.T) {
		dir := setupTestRepo(t)
		completedDir := filepath.Join(dir, "docs", "plans", "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		planFile := filepath.Join(completedDir, "20260906-feature.md")
		reportFile := filepath.Join(completedDir, "20260906-feature.report.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Feature\n"), 0o600))
		require.NoError(t, os.WriteFile(reportFile, []byte("# Report: stale tag\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/completed")
		runGit(t, dir, "commit", "-m", "old report")
		runGit(t, dir, "tag", "feature")
		runGit(t, dir, "checkout", "-b", "feature")
		const report = "# Report: current branch\n"
		require.NoError(t, os.WriteFile(reportFile, []byte(report), 0o600))
		runGit(t, dir, "add", "docs/plans/completed/20260906-feature.report.md")
		runGit(t, dir, "commit", "-m", "update feature report")
		runGit(t, dir, "checkout", "master")
		writeProgressRecord(t, dir, "progress-feature.txt", planFile, "feature", 1)

		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		var out bytes.Buffer
		err = runReportCommand(t.Context(), svc, closeoutTarget{
			identifier: "feature", plansDir: filepath.Join(dir, "docs", "plans"),
		}, &out)
		require.NoError(t, err)
		assert.Equal(t, "branch: feature\n\n"+report, out.String())
	})

	t.Run("reads feature branch selected by recorded branch override", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		planFile := filepath.Join(plansDir, "20260906-completion-report.md")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Completion report\n"), 0o600))
		runGit(t, dir, "add", "docs/plans/20260906-completion-report.md")
		runGit(t, dir, "commit", "-m", "add plan")

		runGit(t, dir, "checkout", "-b", "custom/report-branch")
		require.NoError(t, os.MkdirAll(filepath.Join(plansDir, "completed"), 0o750))
		runGit(t, dir, "mv", "docs/plans/20260906-completion-report.md", "docs/plans/completed/20260906-completion-report.md")
		const report = "# Report: Completion report\n\n## Summary\n\nDone.\n"
		require.NoError(t, os.WriteFile(filepath.Join(plansDir, "completed", "20260906-completion-report.report.md"),
			[]byte(report), 0o600))
		runGit(t, dir, "add", "docs/plans/completed/20260906-completion-report.report.md")
		runGit(t, dir, "commit", "-m", "archive with report")
		runGit(t, dir, "checkout", "master")
		writeProgressRecord(t, dir, "progress-completion-report.txt", planFile, "custom/report-branch", 1)

		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		var out bytes.Buffer
		err = runReportCommand(t.Context(), svc,
			closeoutTarget{identifier: "20260906-completion-report", plansDir: plansDir}, &out)
		require.NoError(t, err)
		assert.Equal(t, "branch: custom/report-branch\n\n"+report, out.String())

		out.Reset()
		err = runReportCommand(t.Context(), svc,
			closeoutTarget{identifier: "custom/report-branch", plansDir: plansDir}, &out)
		require.NoError(t, err)
		assert.Equal(t, "branch: custom/report-branch\n\n"+report, out.String(),
			"a branch argument must recover its plan stem from the progress record")
	})

	t.Run("falls back to alternate-date report on disk after merge", func(t *testing.T) {
		dir := setupTestRepo(t)
		completedDir := filepath.Join(dir, "docs", "plans", "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(completedDir, "20260906-disk.md"), []byte("# Disk plan\n"), 0o600))
		const report = "# Report: Disk plan\n"
		require.NoError(t, os.WriteFile(filepath.Join(completedDir, "20260906-disk.report.md"), []byte(report), 0o600))

		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		var out bytes.Buffer
		err = runReportCommand(t.Context(), svc, closeoutTarget{
			identifier: "2026-09-06-disk", plansDir: filepath.Join("docs", "plans"),
		}, &out)
		require.NoError(t, err)
		assert.Equal(t, "branch: (merged)\n\n"+report, out.String())
	})

	t.Run("merged fallback reads a report absent from all commits", func(t *testing.T) {
		dir := setupTestRepo(t)
		planFile := writePRReport(t, dir, "20261005-feature.md", "# Feature\n")
		runGit(t, dir, "checkout", "-b", "feature")
		runGit(t, dir, "add", "docs/plans/completed")
		runGit(t, dir, "commit", "-m", "archive plan")
		runGit(t, dir, "checkout", "master")
		runGit(t, dir, "merge", "--ff-only", "feature")
		runGit(t, dir, "branch", "-d", "feature")
		writePRReport(t, dir, "20261005-feature.report.md", prReportFixture)
		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		var output bytes.Buffer
		require.NoError(t, runReportCommand(t.Context(), svc, closeoutTarget{identifier: filepath.Base(planFile)}, &output))
		assert.Equal(t, "branch: (merged)\n\n"+prReportFixture, output.String())
	})

	t.Run("missing report returns actionable error", func(t *testing.T) {
		dir := setupTestRepo(t)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "20260906-missing.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Missing\n"), 0o600))
		runGit(t, dir, "branch", "missing")

		svc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)
		err = runReportCommand(t.Context(), svc,
			closeoutTarget{identifier: "20260906-missing", plansDir: plansDir}, io.Discard)
		require.EqualError(t, err,
			"no completion report for 20260906-missing.md; the run predates report_enabled or archived without one")
	})
}

func TestPrintCompletionReportWriteErrors(t *testing.T) {
	tests := []struct {
		name   string
		failAt int
		body   []byte
		want   string
	}{
		{name: "header", failAt: 1, body: []byte("report\n"), want: "write completion report header"},
		{name: "body", failAt: 2, body: []byte("report\n"), want: "write completion report"},
		{name: "trailing newline", failAt: 3, body: []byte("report"), want: "finish completion report output"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := printCompletionReport(&failOnWrite{failAt: tc.failAt}, "feature", tc.body)
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, "injected write failure")
		})
	}
}

func TestRunDispatchesReportBeforeExecutionDependencies(t *testing.T) {
	dir := setupTestRepo(t)
	completedDir := filepath.Join(dir, "docs", "plans", "completed")
	require.NoError(t, os.MkdirAll(completedDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(completedDir, "20260906-ready.md"), []byte("# Ready\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(completedDir, "20260906-ready.report.md"),
		[]byte("# Report: Ready\n"), 0o600))

	configDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config"),
		[]byte("claude_command = definitely-missing-claude\n"), 0o600))
	t.Chdir(dir)

	var runErr error
	out := captureStdout(t, func() {
		runErr = run(t.Context(), parseTestOpts(t,
			"--config-dir", configDir, "--report", "20260906-ready"))
	})
	require.NoError(t, runErr)
	assert.Equal(t, "branch: (merged)\n\n# Report: Ready\n", out)
}

func TestStripCmuxWorkspaceArg(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{name: "no args", args: nil, want: []string{}},
		{name: "flag absent", args: []string{"plan.md", "--worktree"}, want: []string{"plan.md", "--worktree"}},
		{name: "bare flag", args: []string{"--cmux-workspace"}, want: []string{}},
		{name: "auto value form", args: []string{"--cmux-workspace=auto", "plan.md"}, want: []string{"plan.md"}},
		{name: "always value form", args: []string{"--cmux-workspace=always", "plan.md"}, want: []string{"plan.md"}},
		{name: "repeated", args: []string{"--cmux-workspace=auto", "--cmux-workspace", "--cmux-workspace=always"}, want: []string{}},
		{
			name: "mixed among other args",
			args: []string{"-m", "3", "--cmux-workspace", "docs/plans/p.md", "--worktree"},
			want: []string{"-m", "3", "docs/plans/p.md", "--worktree"},
		},
		{
			name: "similar flag kept",
			args: []string{"--cmux-workspace-name", "x", "--cmux-workspace"},
			want: []string{"--cmux-workspace-name", "x"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, stripCmuxWorkspaceArg(tc.args))
		})
	}
}

func TestCmuxWorkspaceName(t *testing.T) {
	tests := []struct {
		name string
		o    opts
		want string
	}{
		{name: "no plan file", o: opts{}, want: "loopai"},
		{name: "plan file", o: opts{PlanFile: "docs/plans/20260807-my-feature.md"}, want: "my-feature"},
		{name: "plan file without date", o: opts{PlanFile: "docs/plans/feature.md"}, want: "feature"},
		{
			name: "plan chain uses first plan",
			o: opts{
				PlanFile:  "docs/plans/20260807-first.md",
				PlanFiles: []string{"docs/plans/20260807-first.md", "docs/plans/20260808-second.md"},
			},
			want: "first",
		},
		{name: "branch override wins", o: opts{PlanFile: "docs/plans/p.md", Branch: "custom"}, want: "custom"},
		{name: "blank branch override ignored", o: opts{PlanFile: "p.md", Branch: "  "}, want: "p"},
		// a plan path whose base is nothing but the extension derives an empty branch, which would
		// title the sidebar card with nothing at all.
		{name: "empty derived name falls back", o: opts{PlanFile: "docs/plans/.md"}, want: "loopai"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, cmuxWorkspaceName(tc.o))
		})
	}
}

// clearCmuxEnvOptions removes the environment-provided options for the duration of the test, so
// hand-off argv assertions do not depend on the environment the suite happens to run in.
func clearCmuxEnvOptions(t *testing.T) {
	t.Helper()
	for _, key := range cmuxEnvOptions {
		value, ok := os.LookupEnv(key)
		if !ok {
			continue
		}
		require.NoError(t, os.Unsetenv(key))
		t.Cleanup(func() { require.NoError(t, os.Setenv(key, value)) })
	}
}

// chdirWithPlan moves into a fresh directory holding rel, so hand-off sees a plan file that
// resolves exactly as the plan selector resolves it in the workspace the run is handed to.
func chdirWithPlan(t *testing.T, rel string) {
	t.Helper()
	chdirRepoRoot(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(rel), 0o750))
	require.NoError(t, os.WriteFile(rel, []byte("# plan\n"), 0o600))
}

// chdirRepoRoot moves into an empty directory carrying the .git marker the hand-off requires,
// so a test exercises the check it is about rather than the repository-root guard.
func chdirRepoRoot(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir(".git", 0o750))
}

// cmuxSpawnStub installs a cmux binary in PATH recording every argument on its own line and
// returns the log path. exitCode lets a test make the spawn fail.
func cmuxSpawnStub(t *testing.T, exitCode int) string {
	t.Helper()
	clearCmuxEnvOptions(t)
	binDir := t.TempDir()
	argvLog := filepath.Join(binDir, "cmux-argv.log")
	writeExecutable(t, filepath.Join(binDir, "cmux"),
		fmt.Sprintf("#!/bin/sh\nfor a in \"$@\"; do printf '%%s\\n' \"$a\" >> \"$CMUX_ARGV_LOG\"; done\nexit %d\n", exitCode))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_ARGV_LOG", argvLog)
	return argvLog
}

// cmuxAutoStub installs a cmux binary that serves list-status output and records all commands.
// It lets auto-mode tests exercise the public WorkspaceBusy query without a live cmux socket.
func cmuxAutoStub(t *testing.T, statusOutput string, queryExitCode int) string {
	return cmuxAutoSpawnStub(t, statusOutput, queryExitCode, 0)
}

func cmuxAutoSpawnStub(t *testing.T, statusOutput string, queryExitCode, spawnExitCode int) string {
	t.Helper()
	clearCmuxEnvOptions(t)
	binDir := t.TempDir()
	argvLog := filepath.Join(binDir, "cmux-argv.log")
	writeExecutable(t, filepath.Join(binDir, "cmux"), fmt.Sprintf(`#!/bin/sh
for a in "$@"; do printf '%%s\n' "$a" >> "$CMUX_ARGV_LOG"; done
if [ "$1" = "list-status" ]; then
  printf '%%s' "$CMUX_STATUS_OUTPUT"
  exit %d
fi
exit %d
`, queryExitCode, spawnExitCode))
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_ARGV_LOG", argvLog)
	t.Setenv("CMUX_STATUS_OUTPUT", statusOutput)
	return argvLog
}

// handOffStops runs the hand-off and returns its stop verdict, asserting it did not stop with an
// error. only the ambiguous-spawn case does, and it has its own test.
func handOffStops(t *testing.T, o opts, args []string, stdout, stderr io.Writer) bool {
	t.Helper()
	stop, err := handOffToCmuxWorkspace(o, args, stdout, stderr)
	require.NoError(t, err)
	return stop
}

func TestExecutableHandOffRefusal(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	missing := filepath.Join(t.TempDir(), "gone")

	tests := []struct {
		name string
		exe  string
		err  error
		want string
	}{
		{name: "resolvable executable is handed off", exe: exe},
		{name: "resolution failure", err: errors.New("boom"), want: "resolve executable: boom"},
		{name: "missing path", exe: missing, want: "executable not found: " + missing},
		// os.Executable reads /proc/self/exe on Linux, which keeps naming an unlinked binary with
		// this suffix. a "go run" binary is still on disk while this runs and is not covered.
		{name: "deleted binary", exe: exe + " (deleted)", want: "executable not found: " + exe + " (deleted)"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, executableHandOffRefusal(tc.exe, tc.err))
		})
	}
}

func TestHandOffToCmuxWorkspace(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)

	// a key inherited from the developer's own shell would make the pass-through warning depend on
	// their environment, and answering it from config would read their real configuration directory.
	// the subtest that exercises the warning sets the variable itself, overriding this baseline.
	t.Setenv(anthropicAPIKeyEnv, "")

	t.Run("hands off inside cmux", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirWithPlan(t, "docs/plans/20260807-my feature.md")
		cwd, wdErr := os.Getwd()
		require.NoError(t, wdErr)

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		o := opts{CmuxWorkspace: "always", PlanFile: "docs/plans/20260807-my feature.md"}
		args := []string{"--cmux-workspace", "docs/plans/20260807-my feature.md", "--worktree"}
		require.True(t, handOffStops(t, o, args, stdout, stderr))

		assert.Contains(t, stdout.String(), "handed off to cmux workspace my feature")
		assert.Empty(t, stderr.String())
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.Equal(t, []string{
			"new-workspace", "--name", "my feature", "--cwd", cwd, "--focus", "true", "--command",
			fmt.Sprintf("'%s' 'docs/plans/20260807-my feature.md' '--worktree'", exe),
		}, strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n"))
	})

	t.Run("bare flag remains unconditional", func(t *testing.T) {
		o := parseTestOpts(t, "--cmux-workspace")
		argvLog := cmuxAutoStub(t, "loopai=done in 3h39m icon=bolt\n", 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirRepoRoot(t)

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		require.True(t, handOffStops(t, o, []string{"--cmux-workspace"}, stdout, stderr))
		assert.Contains(t, stdout.String(), "handed off to cmux workspace")
		assert.Empty(t, stderr.String())
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.NotContains(t, string(recorded), "list-status", "always mode must not query workspace state")
		assert.Contains(t, string(recorded), "new-workspace")
	})

	t.Run("auto hands off when workspace is busy", func(t *testing.T) {
		argvLog := cmuxAutoStub(t, "loopai=external review (gpt-5.6-sol:high) · iteration 2 icon=person.2\n", 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirRepoRoot(t)

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		o := opts{CmuxWorkspace: "auto"}
		require.True(t, handOffStops(t, o, []string{"--cmux-workspace=auto"}, stdout, stderr))
		assert.Contains(t, stdout.String(), "handed off to cmux workspace")
		assert.Empty(t, stderr.String())
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.Contains(t, string(recorded), "list-status")
		assert.Contains(t, string(recorded), "new-workspace")
		assert.NotContains(t, string(recorded), "cmux-workspace", "the child must not re-evaluate hand-off")
	})

	t.Run("auto busy spawn failure stops instead of running locally", func(t *testing.T) {
		argvLog := cmuxAutoSpawnStub(t, "loopai=task icon=hammer\n", 0, 1)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirWithPlan(t, "p.md")

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		stop, handOffErr := handOffToCmuxWorkspace(
			opts{CmuxWorkspace: "auto", PlanFile: "p.md"}, []string{"--cmux-workspace=auto", "p.md"}, stdout, stderr)
		assert.True(t, stop)
		require.ErrorContains(t, handOffErr, "required because the current workspace is busy")
		assert.Contains(t, handOffErr.Error(), "not running here")
		assert.Empty(t, stdout.String())
		assert.Empty(t, stderr.String())
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.Contains(t, string(recorded), "list-status")
		assert.Contains(t, string(recorded), "new-workspace")
	})

	t.Run("auto busy pre-spawn refusal stops instead of running locally", func(t *testing.T) {
		argvLog := cmuxAutoStub(t, "loopai=task icon=hammer\n", 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirRepoRoot(t)

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		stop, handOffErr := handOffToCmuxWorkspace(
			opts{CmuxWorkspace: "auto", PlanFile: "docs/plans/missing.md"}, nil, stdout, stderr)
		assert.True(t, stop)
		require.ErrorContains(t, handOffErr, "required because the current workspace is busy")
		assert.Contains(t, handOffErr.Error(), "plan file not found")
		assert.Empty(t, stdout.String())
		assert.Empty(t, stderr.String())
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.Contains(t, string(recorded), "list-status")
		assert.NotContains(t, string(recorded), "new-workspace")
	})

	for _, tc := range []struct {
		name   string
		status string
	}{
		{name: "final pill", status: "loopai=done in 3h39m icon=bolt\n"},
		{name: "no pill", status: "other-agent=working icon=hammer\n"},
	} {
		t.Run("auto stays local with "+tc.name, func(t *testing.T) {
			argvLog := cmuxAutoStub(t, tc.status, 0)
			t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
			chdirRepoRoot(t)

			stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
			assert.False(t, handOffStops(t, opts{CmuxWorkspace: "auto"}, []string{"--cmux-workspace=auto"}, stdout, stderr))
			assert.Empty(t, stdout.String())
			assert.Empty(t, stderr.String())
			recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
			require.NoError(t, readErr)
			assert.Contains(t, string(recorded), "list-status")
			assert.NotContains(t, string(recorded), "new-workspace")
		})
	}

	t.Run("auto outside cmux stays local without warning", func(t *testing.T) {
		argvLog := cmuxAutoStub(t, "loopai=task\n", 0)
		t.Setenv("CMUX_WORKSPACE_ID", "")
		chdirRepoRoot(t)

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		assert.False(t, handOffStops(t, opts{CmuxWorkspace: "auto"}, nil, stdout, stderr))
		assert.Empty(t, stdout.String())
		assert.Empty(t, stderr.String())
		_, statErr := os.Stat(argvLog)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("auto query failure is debug-only", func(t *testing.T) {
		argvLog := cmuxAutoStub(t, "", 1)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirRepoRoot(t)

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		assert.False(t, handOffStops(t, opts{CmuxWorkspace: "auto"}, nil, stdout, stderr))
		assert.Empty(t, stdout.String())
		assert.Empty(t, stderr.String())

		assert.False(t, handOffStops(t, opts{CmuxWorkspace: "auto", Debug: true}, nil, stdout, stderr))
		assert.Contains(t, stderr.String(), "debug: cmux workspace auto query failed, running here")
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.NotContains(t, string(recorded), "new-workspace")
	})

	t.Run("outside cmux continues locally", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "")
		chdirRepoRoot(t)

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		assert.False(t, handOffStops(t, opts{CmuxWorkspace: "always"}, nil, stdout, stderr))
		assert.Empty(t, stdout.String())
		assert.Contains(t, stderr.String(), "hand-off failed, running here")
		assert.Contains(t, stderr.String(), "not running inside cmux")
		_, statErr := os.Stat(argvLog)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("spawn failure continues locally", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 1)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirWithPlan(t, "p.md")

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		assert.False(t, handOffStops(t, opts{CmuxWorkspace: "always", PlanFile: "p.md"}, nil, stdout, stderr))
		assert.Empty(t, stdout.String())
		assert.Contains(t, stderr.String(), "hand-off failed, running here")
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.Contains(t, string(recorded), "new-workspace")
	})

	t.Run("flag unset is a no-op", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		assert.False(t, handOffStops(t, opts{PlanFile: "p.md"}, nil, stdout, stderr))
		assert.Empty(t, stdout.String())
		assert.Empty(t, stderr.String())
		_, statErr := os.Stat(argvLog)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("unresolvable working directory continues locally", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")

		// the new workspace needs a --cwd, so a working directory that no longer exists is the same
		// kind of unusable environment as a missing executable: warn and run here instead.
		dir := filepath.Join(t.TempDir(), "gone")
		require.NoError(t, os.Mkdir(dir, 0o750))
		t.Chdir(dir)
		// removing the current directory is refused on some platforms and left resolvable on others,
		// so the branch is only exercised where the environment actually becomes unusable.
		if err := os.Remove(dir); err != nil {
			t.Skipf("platform keeps the working directory: %v", err)
		}
		if _, err := os.Getwd(); err == nil {
			t.Skip("platform resolves the working directory of a removed directory")
		}

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		assert.False(t, handOffStops(t, opts{CmuxWorkspace: "always", PlanFile: "p.md"}, nil, stdout, stderr))
		assert.Empty(t, stdout.String())
		assert.Contains(t, stderr.String(), "hand-off skipped, running here: resolve working directory")
		_, statErr := os.Stat(argvLog)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("api key passthrough warns about the fresh environment", func(t *testing.T) {
		cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		t.Setenv(anthropicAPIKeyEnv, "sk-ant-secret")
		chdirWithPlan(t, "p.md")

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		o := opts{CmuxWorkspace: "always", PlanFile: "p.md", PreserveAnthropicAPIKey: true}
		require.True(t, handOffStops(t, o, nil, stdout, stderr))

		assert.Contains(t, stdout.String(), "handed off to cmux workspace")
		assert.Contains(t, stderr.String(), "the API key pass-through applies there only if")
		assert.NotContains(t, stderr.String(), "sk-ant-secret", "the key itself must never be echoed")
	})

	t.Run("environment-provided options travel with the command", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		t.Setenv("LOOPAI_CONFIG_DIR", "/custom/config dir")
		chdirWithPlan(t, "p.md")

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		o := opts{CmuxWorkspace: "always", PlanFile: "p.md"}
		require.True(t, handOffStops(t, o, []string{"p.md"}, stdout, stderr))

		assert.Empty(t, stderr.String())
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		lines := strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n")
		assert.Equal(t, fmt.Sprintf("'env' 'LOOPAI_CONFIG_DIR=/custom/config dir' '%s' 'p.md'", exe), lines[len(lines)-1],
			"the new workspace shell does not inherit this process's environment")
	})

	t.Run("reset preceding a run is handed off", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")

		chdirWithPlan(t, "docs/plans/p.md")

		// --reset alone is a standalone command, but combined with a run it is part of that run and
		// must happen once, in the workspace the run lands in.
		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		o := opts{CmuxWorkspace: "always", Reset: true, PlanFile: "docs/plans/p.md"}
		require.True(t, handOffStops(t, o, []string{"--reset", "docs/plans/p.md"}, stdout, stderr))

		assert.Empty(t, stderr.String())
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.Contains(t, string(recorded), "--reset")
	})

	t.Run("missing plan file continues locally", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirRepoRoot(t)

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		o := opts{CmuxWorkspace: "always", PlanFile: "docs/plans/typo.md"}
		assert.False(t, handOffStops(t, o, []string{"docs/plans/typo.md"}, stdout, stderr))
		assert.Empty(t, stdout.String())
		assert.Contains(t, stderr.String(), "hand-off skipped, running here: plan file not found: docs/plans/typo.md")
		_, statErr := os.Stat(argvLog)
		require.ErrorIs(t, statErr, os.ErrNotExist, "the local run reports the missing plan itself")
	})

	t.Run("plan chain validates every file before spawning", func(t *testing.T) {
		tests := []struct {
			name       string
			prepareBad func(t *testing.T, path string)
			want       string
		}{
			{
				name: "missing successor",
				prepareBad: func(_ *testing.T, _ string) {
					// Leave the path absent.
				},
				want: "plan file not found",
			},
			{
				name: "successor is a directory",
				prepareBad: func(t *testing.T, path string) {
					require.NoError(t, os.MkdirAll(path, 0o750))
				},
				want: "plan file is not a regular file",
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				argvLog := cmuxSpawnStub(t, 0)
				t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
				first, second := "docs/plans/first.md", "docs/plans/second.md"
				chdirWithPlan(t, first)
				tc.prepareBad(t, second)

				stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
				o := opts{CmuxWorkspace: "always", PlanFile: first, PlanFiles: []string{first, second}}
				assert.False(t, handOffStops(t, o, []string{first + "," + second}, stdout, stderr))
				assert.Empty(t, stdout.String())
				assert.Contains(t, stderr.String(), tc.want+": "+second)
				_, statErr := os.Stat(argvLog)
				require.ErrorIs(t, statErr, os.ErrNotExist, "no workspace may spawn for a partially valid chain")
			})
		}
	})

	t.Run("plan file that is a directory continues locally", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirWithPlan(t, "docs/plans/p.md")

		// "loopai docs/plans" with the filename forgotten stats fine, so only this check stands
		// between the user and a workspace whose run dies once it tries to read the plan.
		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		o := opts{CmuxWorkspace: "always", PlanFile: "docs/plans"}
		assert.False(t, handOffStops(t, o, []string{"docs/plans"}, stdout, stderr))
		assert.Empty(t, stdout.String())
		assert.Contains(t, stderr.String(), "hand-off skipped, running here: plan file is not a regular file: docs/plans")
		_, statErr := os.Stat(argvLog)
		require.ErrorIs(t, statErr, os.ErrNotExist, "the local run reports the unusable plan itself")
	})

	t.Run("unreadable plan file continues locally", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("os.Chmod doesn't restrict read access on Windows")
		}
		if os.Geteuid() == 0 {
			t.Skip("root bypasses file permissions, can't simulate unreadable file")
		}
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirWithPlan(t, "docs/plans/p.md")
		require.NoError(t, os.Chmod("docs/plans/p.md", 0o000))
		t.Cleanup(func() { _ = os.Chmod("docs/plans/p.md", 0o600) }) // restore for cleanup

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		o := opts{CmuxWorkspace: "always", PlanFile: "docs/plans/p.md"}
		assert.False(t, handOffStops(t, o, []string{"docs/plans/p.md"}, stdout, stderr))
		assert.Empty(t, stdout.String())
		assert.Contains(t, stderr.String(), "hand-off skipped, running here: plan file not readable: docs/plans/p.md")
		_, statErr := os.Stat(argvLog)
		require.ErrorIs(t, statErr, os.ErrNotExist, "the local run reports the unusable plan itself")
	})

	t.Run("symlinked plan file is handed off", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirWithPlan(t, "docs/plans/p.md")
		require.NoError(t, os.Symlink("p.md", filepath.Join("docs", "plans", "link.md")))

		// the readability checks resolve the link like the child's own read does, so a plan the
		// run could execute is not refused.
		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		o := opts{CmuxWorkspace: "always", PlanFile: "docs/plans/link.md"}
		require.True(t, handOffStops(t, o, []string{"docs/plans/link.md"}, stdout, stderr))
		assert.Empty(t, stderr.String())
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.Contains(t, string(recorded), "new-workspace")
	})

	t.Run("plan creation without a plan file is handed off", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirRepoRoot(t)

		// --plan has no plan file yet, so the existence check must not apply to it.
		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		o := opts{CmuxWorkspace: "always", PlanDescription: "add a feature"}
		require.True(t, handOffStops(t, o, []string{"--plan", "add a feature"}, stdout, stderr))
		assert.Empty(t, stderr.String())
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.Contains(t, string(recorded), "new-workspace")
	})

	t.Run("subdirectory of a repository continues locally", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirWithPlan(t, "docs/plans/p.md")
		t.Chdir("docs")

		// the plan path still resolves from here, so only the repository-root check stands between
		// the user and a focused workspace whose run dies on "must run from repository root".
		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		// a subdirectory has no .git, so the refusal consults read-only config; ConfigDir keeps that
		// lookup off the developer's real ~/.config/loopai, whose vcs_command would decide this test.
		o := opts{CmuxWorkspace: "always", ConfigDir: t.TempDir(), PlanFile: "plans/p.md"}
		assert.False(t, handOffStops(t, o, []string{"plans/p.md"}, stdout, stderr))
		assert.Empty(t, stdout.String())
		assert.Contains(t, stderr.String(), "hand-off skipped, running here: not a repository root")
		_, statErr := os.Stat(argvLog)
		require.ErrorIs(t, statErr, os.ErrNotExist, "the local run reports the wrong directory itself")
	})

	t.Run("custom vcs backend without a git marker is handed off", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		t.Chdir(t.TempDir())
		require.NoError(t, os.WriteFile("p.md", []byte("# plan\n"), 0o600))

		// a non-git backend has no .git to find, and the run skips the marker check for it too.
		configDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(configDir, "config"), []byte("vcs_command = jj\n"), 0o600))

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		o := opts{CmuxWorkspace: "always", ConfigDir: configDir, PlanFile: "p.md"}
		require.True(t, handOffStops(t, o, []string{"p.md"}, stdout, stderr))
		assert.Empty(t, stderr.String())
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.Contains(t, string(recorded), "new-workspace")
	})

	t.Run("watch-only serve outside a repository is handed off", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		watched := t.TempDir()
		t.Chdir(t.TempDir())

		// watch-only --serve never reaches the repository-root check, it runs from any directory.
		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		o := opts{CmuxWorkspace: "always", Serve: true, Watch: []string{watched}, ConfigDir: t.TempDir()}
		require.True(t, handOffStops(t, o, []string{"--serve", "--watch", watched}, stdout, stderr))
		assert.Empty(t, stderr.String())
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.Contains(t, string(recorded), "new-workspace")
	})

	t.Run("watch-only serve from configured watch dirs is handed off", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		watched := t.TempDir()
		t.Chdir(t.TempDir())

		// watch dirs reach the dashboard from config just as well as from the CLI.
		configDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(configDir, "config"),
			fmt.Appendf(nil, "watch_dirs = %s\n", watched), 0o600))

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		o := opts{CmuxWorkspace: "always", Serve: true, ConfigDir: configDir}
		require.True(t, handOffStops(t, o, []string{"--serve"}, stdout, stderr))
		assert.Empty(t, stderr.String())
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.Contains(t, string(recorded), "new-workspace")
	})

	t.Run("serve without watch dirs outside a repository continues locally", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		t.Chdir(t.TempDir())

		// bare --serve with no watch dirs anywhere is a normal run, not a dashboard: it does reach
		// the repository-root check and would die there, leaving an orphan card behind.
		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		o := opts{CmuxWorkspace: "always", Serve: true, ConfigDir: t.TempDir()}
		assert.False(t, handOffStops(t, o, []string{"--serve"}, stdout, stderr))
		assert.Empty(t, stdout.String())
		assert.Contains(t, stderr.String(), "hand-off skipped, running here: not a repository root")
		_, statErr := os.Stat(argvLog)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("ambiguous spawn stops instead of running here", func(t *testing.T) {
		// cmux may already have created the workspace and started the plan there, so the local
		// fallback every other failure takes would give two agents one checkout.
		stderr := &bytes.Buffer{}
		stop, err := handOffSpawnFailure(fmt.Errorf("create cmux workspace: %w", cmux.ErrSpawnAmbiguous), false, stderr)
		assert.True(t, stop)
		require.Error(t, err)
		require.ErrorIs(t, err, cmux.ErrSpawnAmbiguous)
		assert.Contains(t, err.Error(), "not running here")
		assert.Empty(t, stderr.String(), "the error carries the message, it is not a warning")
	})

	t.Run("clean spawn refusal continues here", func(t *testing.T) {
		stderr := &bytes.Buffer{}
		stop, err := handOffSpawnFailure(errors.New("cmux refused"), false, stderr)
		assert.False(t, stop)
		require.NoError(t, err)
		assert.Contains(t, stderr.String(), "hand-off failed, running here: cmux refused")
	})

	t.Run("standalone commands are not handed off", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")

		stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
		for _, mode := range []string{"always", "auto"} {
			for _, o := range []opts{
				{CmuxWorkspace: mode, mergeSet: true},
				{CmuxWorkspace: mode, prSet: true},
				{CmuxWorkspace: mode, Clear: true},
				{CmuxWorkspace: mode, Init: true},
				{CmuxWorkspace: mode, DumpDefaults: t.TempDir()},
				{CmuxWorkspace: mode, Reset: true},
			} {
				assert.False(t, handOffStops(t, o, nil, stdout, stderr))
			}
		}
		assert.Empty(t, stdout.String())
		assert.Empty(t, stderr.String())
		_, statErr := os.Stat(argvLog)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})
}

func TestRunHandsOffBeforeConfigLoad(t *testing.T) {
	badConfigDir := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(badConfigDir, []byte("x"), 0o600))

	t.Run("successful hand-off exits before config load", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirWithPlan(t, "p.md")

		require.NoError(t, run(t.Context(), opts{CmuxWorkspace: "always", ConfigDir: badConfigDir, PlanFile: "p.md"}))
		recorded, err := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, err)
		assert.Contains(t, string(recorded), "new-workspace")
		assert.Contains(t, string(recorded), "\np\n") // workspace named after the plan branch
		assert.NotContains(t, string(recorded), "clear-status",
			"the run happens in the new workspace, so this one's completion pill stays")
	})

	t.Run("interactive plan creation is handed off too", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirRepoRoot(t)

		o := opts{CmuxWorkspace: "always", ConfigDir: badConfigDir, PlanDescription: "add a feature"}
		require.NoError(t, run(t.Context(), o))
		recorded, err := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, err)
		assert.Contains(t, string(recorded), "new-workspace")
		assert.Contains(t, string(recorded), "\nloopai\n") // no plan file yet, falls back to the app name
	})

	for _, tc := range []struct {
		name      string
		status    string
		queryCode int
	}{
		{name: "auto free workspace reserves before config load", status: "loopai=done in 1m icon=bolt\n"},
		{name: "auto query failure still reserves when status updates work", queryCode: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argvLog := cmuxAutoStub(t, tc.status, tc.queryCode)
			t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
			chdirWithPlan(t, "p.md")

			err := run(t.Context(), opts{CmuxWorkspace: "auto", ConfigDir: badConfigDir, PlanFile: "p.md"})
			require.ErrorContains(t, err, "load config", "auto fallback must continue normal startup")
			recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
			require.NoError(t, readErr)
			commands := string(recorded)
			queryAt := strings.Index(commands, "list-status")
			reserveAt := strings.Index(commands, "set-status\nloopai\nstarting")
			assert.GreaterOrEqual(t, queryAt, 0)
			assert.Greater(t, reserveAt, queryAt, "the local run must publish its reservation after the query")
			assert.Contains(t, commands, "clear-status", "startup failure must clear the reservation")
			assert.NotContains(t, commands, "new-workspace")
		})
	}

	t.Run("auto reservation failure continues without clearing unowned status", func(t *testing.T) {
		argvLog := cmuxAutoSpawnStub(t, "loopai=done in 1m icon=bolt\n", 0, 1)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirWithPlan(t, "p.md")

		err := run(t.Context(), opts{CmuxWorkspace: "auto", ConfigDir: badConfigDir, PlanFile: "p.md"})
		require.ErrorContains(t, err, "load config", "a failed reservation remains best-effort")
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		commands := string(recorded)
		assert.Contains(t, commands, "list-status")
		assert.Contains(t, commands, "set-status\nloopai\nstarting")
		assert.NotContains(t, commands, "new-workspace")
		assert.NotContains(t, commands, "clear-status",
			"a process whose reservation failed never owned the existing pill")
	})

	t.Run("failed hand-off continues the normal run", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 1)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirWithPlan(t, "p.md")

		err := run(t.Context(), opts{CmuxWorkspace: "always", ConfigDir: badConfigDir, PlanFile: "p.md"})
		require.ErrorContains(t, err, "load config")
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.Contains(t, string(recorded), "clear-status",
			"the run stayed here after all, so it takes over the stale pill even though startup failed")
	})

	t.Run("auto busy hand-off failure preserves the live run pill", func(t *testing.T) {
		argvLog := cmuxAutoSpawnStub(t, "loopai=task icon=hammer\n", 0, 1)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirWithPlan(t, "p.md")

		err := run(t.Context(), opts{CmuxWorkspace: "auto", ConfigDir: badConfigDir, PlanFile: "p.md"})
		require.ErrorContains(t, err, "hand-off required because the current workspace is busy")
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		commands := string(recorded)
		assert.Contains(t, commands, "list-status")
		assert.Contains(t, commands, "new-workspace")
		assert.NotContains(t, commands, "clear-status",
			"this process never owned the active pill that made hand-off mandatory")
	})

	t.Run("auto validation failure preserves unowned status", func(t *testing.T) {
		argvLog := cmuxAutoStub(t, "loopai=task icon=hammer\n", 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")

		err := run(t.Context(), opts{CmuxWorkspace: "auto", Wait: -time.Second})
		require.ErrorContains(t, err, "--wait must be non-negative")
		_, statErr := os.Stat(argvLog)
		require.ErrorIs(t, statErr, os.ErrNotExist,
			"validation runs before query and must not clear a pill whose ownership is unknown")
	})

	t.Run("outside cmux continues the normal run", func(t *testing.T) {
		cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "")
		chdirWithPlan(t, "p.md")

		err := run(t.Context(), opts{CmuxWorkspace: "always", ConfigDir: badConfigDir, PlanFile: "p.md"})
		require.ErrorContains(t, err, "load config")
	})

	t.Run("unresolvable plan file continues the normal run", func(t *testing.T) {
		argvLog := cmuxSpawnStub(t, 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirRepoRoot(t) // the marker keeps the repository-root guard from refusing first

		// handing off would create and focus a workspace whose run dies on the same missing file,
		// while this terminal reported success and exited 0.
		err := run(t.Context(), opts{CmuxWorkspace: "always", ConfigDir: badConfigDir, PlanFile: "docs/plans/typo.md"})
		require.ErrorContains(t, err, "load config")
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, readErr)
		assert.NotContains(t, string(recorded), "new-workspace",
			"no workspace is created for an invocation that cannot run")
		assert.Contains(t, string(recorded), "clear-status",
			"the run stayed here, so it takes over the stale pill")
	})
}

func TestCmuxWorkspaceEligible(t *testing.T) {
	tests := []struct {
		name string
		o    opts
		want bool
	}{
		{name: "no flag", o: opts{PlanFile: "p.md"}},
		{name: "always", o: opts{CmuxWorkspace: "always", PlanFile: "p.md"}, want: true},
		{name: "auto", o: opts{CmuxWorkspace: "auto", PlanFile: "p.md"}, want: true},
		{name: "standalone command", o: opts{CmuxWorkspace: "auto", Init: true}},
		{name: "journal dir with always", o: opts{CmuxWorkspace: "always", PlanFile: "p.md", JournalDir: "/j"}},
		{name: "journal dir with auto", o: opts{CmuxWorkspace: "auto", PlanFile: "p.md", JournalDir: "/j"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, cmuxWorkspaceEligible(tc.o))
		})
	}
}

func TestJournalDirRunStaysInThisProcess(t *testing.T) {
	t.Run("hand-off is skipped even in a busy workspace", func(t *testing.T) {
		argvLog := cmuxAutoStub(t, "loopai=task 1/3 icon=bolt\n", 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		chdirWithPlan(t, "p.md")

		for _, mode := range []string{"always", "auto"} {
			stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
			o := opts{CmuxWorkspace: mode, PlanFile: "p.md", JournalDir: t.TempDir()}
			stop, err := handOffToCmuxWorkspace(o, []string{"--cmux-workspace=" + mode, "p.md"}, stdout, stderr)
			require.NoError(t, err)
			assert.False(t, stop, mode)
			assert.Empty(t, stdout.String(), mode)
			assert.Empty(t, stderr.String(), mode)
		}
		_, statErr := os.Stat(argvLog)
		assert.ErrorIs(t, statErr, fs.ErrNotExist, "cmux must not be queried or spawned")
	})

	t.Run("auto reservation is skipped", func(t *testing.T) {
		argvLog := cmuxAutoStub(t, "", 0)
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		cmuxStop := &cleanupHolder{}

		reserved := ensureAutoWorkspaceReservation(
			opts{CmuxWorkspace: "auto", PlanFile: "p.md", JournalDir: t.TempDir()}, true, false, cmuxStop, io.Discard)

		assert.False(t, reserved)
		_, statErr := os.Stat(argvLog)
		assert.ErrorIs(t, statErr, fs.ErrNotExist, "no starting pill may be written")
	})
}

func TestEnsureAutoWorkspaceReservationReportsWriteFailureInDebugMode(t *testing.T) {
	argvLog := cmuxAutoSpawnStub(t, "", 0, 1)
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	stderr := &bytes.Buffer{}
	cmuxStop := &cleanupHolder{}

	reserved := ensureAutoWorkspaceReservation(
		opts{CmuxWorkspace: "auto", Debug: true}, true, false, cmuxStop, stderr)

	assert.False(t, reserved)
	assert.Contains(t, stderr.String(), "debug: cmux workspace auto reservation failed")
	cmuxStop.call()
	recorded, err := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
	require.NoError(t, err)
	assert.Contains(t, string(recorded), "set-status\nloopai\nstarting")
	assert.NotContains(t, string(recorded), "clear-status",
		"a failed reservation must not install cleanup ownership")
}

func TestRunAutoReservesBeforeCombinedResetPrompt(t *testing.T) {
	argvLog := cmuxAutoStub(t, "loopai=done in 1m icon=bolt\n", 0)
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	chdirWithPlan(t, "p.md")

	stdinReader, stdinWriter, err := os.Pipe()
	require.NoError(t, err)
	originalStdin := os.Stdin
	os.Stdin = stdinReader
	t.Cleanup(func() {
		os.Stdin = originalStdin
		_ = stdinReader.Close()
		_ = stdinWriter.Close()
	})

	done := make(chan error, 1)
	configDir := t.TempDir()
	go func() {
		done <- run(t.Context(), opts{
			CmuxWorkspace: "auto",
			Reset:         true,
			ConfigDir:     configDir,
			PlanFile:      "p.md",
		})
	}()

	require.Eventually(t, func() bool {
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		return readErr == nil && strings.Contains(string(recorded), "set-status\nloopai\nstarting")
	}, 2*time.Second, 10*time.Millisecond,
		"the starting reservation must be visible while reset is still blocked on stdin")

	_, err = stdinWriter.WriteString("n\nn\nn\n")
	require.NoError(t, err)
	require.NoError(t, stdinWriter.Close())

	select {
	case runErr := <-done:
		require.Error(t, runErr, "the synthetic .git marker is not a usable repository")
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after reset input was released")
	}
}

func TestRunAutoReservesBeforeAmbiguousResetServePrompt(t *testing.T) {
	argvLog := cmuxAutoStub(t, "loopai=done in 1m icon=bolt\n", 0)
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	chdirRepoRoot(t)

	stdinReader, stdinWriter, err := os.Pipe()
	require.NoError(t, err)
	originalStdin := os.Stdin
	os.Stdin = stdinReader
	t.Cleanup(func() {
		os.Stdin = originalStdin
		_ = stdinReader.Close()
		_ = stdinWriter.Close()
	})

	done := make(chan error, 1)
	configDir := t.TempDir()
	go func() {
		done <- run(t.Context(), opts{
			CmuxWorkspace: "auto",
			Reset:         true,
			Serve:         true,
			ConfigDir:     configDir,
			NoColor:       true,
		})
	}()

	require.Eventually(t, func() bool {
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // test-owned temporary path
		return readErr == nil && strings.Contains(string(recorded), "set-status\nloopai\nstarting")
	}, 2*time.Second, 10*time.Millisecond,
		"bare --serve may become a normal run, so reset must reserve before blocking")

	_, err = stdinWriter.WriteString("n\nn\nn\n")
	require.NoError(t, err)
	require.NoError(t, stdinWriter.Close())

	select {
	case runErr := <-done:
		require.Error(t, runErr, "the synthetic .git marker is not a usable repository")
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return after reset input was released")
	}
}

func TestRunAutoReservesAfterBareServeConfigConfirmsExecution(t *testing.T) {
	argvLog := cmuxAutoStub(t, "loopai=done in 1m icon=bolt\n", 0)
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	chdirRepoRoot(t)

	err := run(t.Context(), opts{
		CmuxWorkspace: "auto",
		Serve:         true,
		ConfigDir:     t.TempDir(),
		NoColor:       true,
	})
	require.Error(t, err, "the synthetic .git marker is not a usable repository")

	recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // test-owned temporary path
	require.NoError(t, readErr)
	commands := string(recorded)
	queryAt := strings.Index(commands, "list-status")
	reserveAt := strings.Index(commands, "set-status\nloopai\nstarting")
	clearAt := strings.Index(commands, "clear-status\nloopai")
	assert.GreaterOrEqual(t, queryAt, 0)
	assert.Greater(t, reserveAt, queryAt,
		"bare --serve must reserve after config confirms that execution will follow")
	assert.Greater(t, clearAt, reserveAt,
		"startup failure must clear the deferred reservation")
	assert.NotContains(t, commands, "new-workspace")
}

func TestRunAutoDoesNotReserveForConfirmedWatchOnlyMode(t *testing.T) {
	argvLog := cmuxAutoStub(t, "loopai=done in 1m icon=bolt\n", 0)
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	t.Chdir(t.TempDir())

	configDir := t.TempDir()
	watchDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config"),
		fmt.Appendf(nil, "watch_dirs = %s\n", watchDir), 0o600))

	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	require.NoError(t, run(ctx, opts{
		CmuxWorkspace: "auto",
		Serve:         true,
		Port:          0,
		ConfigDir:     configDir,
		NoColor:       true,
	}))

	recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // test-owned temporary path
	require.NoError(t, readErr)
	commands := string(recorded)
	assert.Contains(t, commands, "list-status")
	assert.NotContains(t, commands, "set-status\nloopai\nstarting",
		"bare --serve must not reserve before config confirms that execution will follow")
	assert.NotContains(t, commands, "new-workspace")
}

func TestRunAutoReleasesResetReservationForConfirmedWatchOnlyMode(t *testing.T) {
	argvLog := cmuxAutoStub(t, "loopai=done in 1m icon=bolt\n", 0)
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	t.Chdir(t.TempDir())

	configDir := t.TempDir()
	watchDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config"),
		fmt.Appendf(nil, "watch_dirs = %s\n", watchDir), 0o600))

	stdinReader, stdinWriter, err := os.Pipe()
	require.NoError(t, err)
	originalStdin := os.Stdin
	os.Stdin = stdinReader
	t.Cleanup(func() {
		os.Stdin = originalStdin
		_ = stdinReader.Close()
		_ = stdinWriter.Close()
	})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, opts{
			CmuxWorkspace: "auto",
			Reset:         true,
			Serve:         true,
			Port:          0,
			ConfigDir:     configDir,
			NoColor:       true,
		})
	}()

	require.Eventually(t, func() bool {
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // test-owned temporary path
		return readErr == nil && strings.Contains(string(recorded), "set-status\nloopai\nstarting")
	}, 2*time.Second, 10*time.Millisecond)
	_, err = stdinWriter.WriteString("n\nn\nn\n")
	require.NoError(t, err)
	require.NoError(t, stdinWriter.Close())

	require.Eventually(t, func() bool {
		recorded, readErr := os.ReadFile(argvLog) //nolint:gosec // test-owned temporary path
		return readErr == nil && strings.Contains(string(recorded), "clear-status\nloopai")
	}, 3*time.Second, 10*time.Millisecond,
		"the temporary reset reservation must be cleared once config proves the run is dashboard-only")
	cancel()

	select {
	case runErr := <-done:
		require.NoError(t, runErr)
	case <-time.After(5 * time.Second):
		t.Fatal("watch-only run did not stop after cancellation")
	}
}

func TestCmuxEnvOptionsCoversOptionTags(t *testing.T) {
	var tagged []string
	for field := range reflect.TypeFor[opts]().Fields() {
		if key := field.Tag.Get("env"); key != "" {
			tagged = append(tagged, key)
		}
	}

	require.NotEmpty(t, tagged, "the reflection walk must find the env-backed options")
	assert.ElementsMatch(t, tagged, cmuxEnvOptions,
		"an option readable from the environment is lost on hand-off unless cmuxEnvOptions lists it")
}

func TestWarnAPIKeyNotCarried(t *testing.T) {
	tests := []struct {
		name     string
		preserve bool
		config   string
		key      string
		wantWarn bool
	}{
		{name: "flag passthrough with a key set here warns", preserve: true, key: "sk-ant-1", wantWarn: true},
		{name: "flag passthrough without a key stays quiet", preserve: true, key: "", wantWarn: false},
		{name: "key without passthrough stays quiet", preserve: false, key: "sk-ant-1", wantWarn: false},
		{name: "neither stays quiet", preserve: false, key: "", wantWarn: false},
		{
			name:   "config passthrough with a key set here warns",
			config: "preserve_anthropic_api_key = true\n", key: "sk-ant-1", wantWarn: true,
		},
		{
			name:   "config passthrough turned off stays quiet",
			config: "preserve_anthropic_api_key = false\n", key: "sk-ant-1", wantWarn: false,
		},
		{
			name:     "config passthrough plus the flag still warns",
			preserve: true, config: "preserve_anthropic_api_key = true\n", key: "sk-ant-1", wantWarn: true,
		},
		{
			name:   "unparsable config falls back to the flag",
			config: "preserve_anthropic_api_key = notabool\n", key: "sk-ant-1", wantWarn: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(anthropicAPIKeyEnv, tt.key)

			// an empty ConfigDir would resolve to the real user configuration directory
			configDir := t.TempDir()
			if tt.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(configDir, "config"), []byte(tt.config), 0o600))
			}

			stderr := &bytes.Buffer{}
			warnAPIKeyNotCarried(opts{PreserveAnthropicAPIKey: tt.preserve, ConfigDir: configDir}, stderr)
			if !tt.wantWarn {
				assert.Empty(t, stderr.String())
				return
			}
			assert.Contains(t, stderr.String(), "ANTHROPIC_API_KEY is not carried into the new cmux workspace")
		})
	}
}

func TestCmuxHandOffArgv(t *testing.T) {
	t.Run("no environment options", func(t *testing.T) {
		clearCmuxEnvOptions(t)
		argv := cmuxHandOffArgv("/bin/loopai", []string{"--cmux-workspace", "p.md"})
		assert.Equal(t, []string{"/bin/loopai", "p.md"}, argv)
	})

	t.Run("empty value is still forwarded", func(t *testing.T) {
		clearCmuxEnvOptions(t)
		t.Setenv("LOOPAI_CONFIG_DIR", "")
		argv := cmuxHandOffArgv("/bin/loopai", nil)
		assert.Equal(t, []string{"env", "LOOPAI_CONFIG_DIR=", "/bin/loopai"}, argv,
			"an explicitly empty value means something different than an unset one")
	})

	t.Run("every environment option is forwarded", func(t *testing.T) {
		clearCmuxEnvOptions(t)
		t.Setenv("LOOPAI_CONFIG_DIR", "/cfg")
		t.Setenv("LOOPAI_ORCA", "true")
		t.Setenv("LOOPAI_WEB_HOST", "0.0.0.0")
		argv := cmuxHandOffArgv("/bin/loopai", []string{"--serve"})
		assert.Equal(t, []string{
			"env", "LOOPAI_CONFIG_DIR=/cfg", "LOOPAI_ORCA=true", "LOOPAI_WEB_HOST=0.0.0.0",
			"/bin/loopai", "--serve",
		}, argv)
	})
}

func TestHandOffSucceeded(t *testing.T) {
	tests := []struct {
		name     string
		o        opts
		earlyErr error
		want     bool
	}{
		{name: "hand-off with no error", o: opts{CmuxWorkspace: "always"}, want: true},
		{name: "hand-off flag with an error", o: opts{CmuxWorkspace: "always"}, earlyErr: errors.New("reset failed")},
		{name: "flag unset", o: opts{}},
		{name: "flag unset with an error", o: opts{}, earlyErr: errors.New("init failed")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, handOffSucceeded(tc.o, tc.earlyErr))
		})
	}
}

func TestPrepareStaleCmuxStatusDefersForHandOff(t *testing.T) {
	// cmux stub shared by the subtests, each gets its own log through CMUX_ARGV_LOG.
	stub := func(t *testing.T) string {
		t.Helper()
		binDir := t.TempDir()
		argvLog := filepath.Join(binDir, "cmux-argv.log")
		writeExecutable(t, filepath.Join(binDir, "cmux"), "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CMUX_ARGV_LOG\"\n")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
		t.Setenv("CMUX_ARGV_LOG", argvLog)
		return argvLog
	}

	t.Run("without the flag the clear is immediate", func(t *testing.T) {
		argvLog := stub(t)
		prepareStaleCmuxStatus(opts{PlanFile: "plan.md"})
		recorded, err := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
		require.NoError(t, err)
		assert.Equal(t, "clear-status loopai\n", string(recorded))
	})

	for _, mode := range []string{"always", "auto"} {
		t.Run(mode+" preserved state never clears", func(t *testing.T) {
			argvLog := stub(t)
			resolve := prepareStaleCmuxStatus(opts{CmuxWorkspace: mode, PlanFile: "plan.md"})
			_, err := os.Stat(argvLog)
			require.ErrorIs(t, err, os.ErrNotExist, "the hand-off or reservation verdict is not known yet")

			resolve(true)
			_, err = os.Stat(argvLog)
			require.ErrorIs(t, err, os.ErrNotExist, "the run moved or owns a reservation")
		})

		t.Run(mode+" unpreserved state resolves with correct ownership", func(t *testing.T) {
			argvLog := stub(t)
			resolve := prepareStaleCmuxStatus(opts{CmuxWorkspace: mode, PlanFile: "plan.md"})
			resolve(false)
			if mode == "auto" {
				_, err := os.Stat(argvLog)
				require.ErrorIs(t, err, os.ErrNotExist,
					"auto mode cannot clear before it owns a reservation or reporter")
				return
			}
			recorded, err := os.ReadFile(argvLog) //nolint:gosec // path built from t.TempDir
			require.NoError(t, err)
			assert.Equal(t, "clear-status loopai\n", string(recorded))
		})
	}
}

func TestFormatByteSize(t *testing.T) {
	tests := []struct {
		name string
		size int64
		want string
	}{
		{"zero", 0, "0B"},
		{"bytes below one kib", 999, "999B"},
		{"exactly one kib", 1024, "1.0K"},
		{"kibibytes", 630784, "616.0K"},
		{"mebibytes", 5 * 1024 * 1024, "5.0M"},
		{"gibibytes", 3 * 1024 * 1024 * 1024, "3.0G"},
		{"tebibytes stay the largest unit", 2 * 1024 * 1024 * 1024 * 1024, "2.0T"},
		{"beyond tebibytes does not overflow the unit table", 5 * 1024 * 1024 * 1024 * 1024 * 1024, "5120.0T"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, formatByteSize(tt.size))
		})
	}
}

func TestDirByteSize(t *testing.T) {
	t.Run("sums regular files across subdirectories", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "nested", "deeper"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "top.bin"), make([]byte, 100), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "nested", "mid.bin"), make([]byte, 20), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "nested", "deeper", "low.bin"), make([]byte, 3), 0o600))
		assert.Equal(t, int64(123), dirByteSize(dir))
	})

	t.Run("missing root reports zero instead of failing", func(t *testing.T) {
		assert.Equal(t, int64(0), dirByteSize(filepath.Join(t.TempDir(), "absent")))
	})

	t.Run("symlinks are not followed into their target size", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(t.TempDir(), "big.bin")
		require.NoError(t, os.WriteFile(target, make([]byte, 4096), 0o600))
		require.NoError(t, os.Symlink(target, filepath.Join(dir, "link.bin")))
		assert.Equal(t, int64(0), dirByteSize(dir), "a symlink is not a regular file")
	})
}

func TestWorktreePathRegistered(t *testing.T) {
	dir := setupTestRepo(t)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)

	linked := filepath.Join(t.TempDir(), "linked")
	runGit(t, dir, "worktree", "add", "-b", "linked-branch", linked)
	t.Cleanup(func() { _ = gitSvc.RemoveWorktree(linked) })

	t.Run("registered linked worktree", func(t *testing.T) {
		registered, regErr := worktreePathRegistered(gitSvc, linked)
		require.NoError(t, regErr)
		assert.True(t, registered)
	})

	t.Run("plain directory is not registered", func(t *testing.T) {
		plain := filepath.Join(dir, ".loopai", "worktrees", "leftover")
		require.NoError(t, os.MkdirAll(plain, 0o750))
		registered, regErr := worktreePathRegistered(gitSvc, plain)
		require.NoError(t, regErr)
		assert.False(t, registered)
	})

	t.Run("source checkout itself is not a linked worktree", func(t *testing.T) {
		registered, regErr := worktreePathRegistered(gitSvc, dir)
		require.NoError(t, regErr)
		assert.False(t, registered, "the source root must never be mistaken for a resumable worktree")
	})
}

func TestDiscardLeftoverWorktreePath(t *testing.T) {
	discard := func(t *testing.T, path string) error {
		t.Helper()
		info, statErr := os.Lstat(path)
		require.NoError(t, statErr)
		var buf bytes.Buffer
		return discardLeftoverWorktreePath(path, info, testColors(), &buf)
	}

	t.Run("leftover directory is removed and reported", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "field-items-drop")
		require.NoError(t, os.MkdirAll(filepath.Join(path, "Client", "Library", "BurstCache"), 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(path, "Client", "Library", "BurstCache", "manifest.cm"), make([]byte, 2048), 0o600))

		info, statErr := os.Lstat(path)
		require.NoError(t, statErr)
		var buf bytes.Buffer
		require.NoError(t, discardLeftoverWorktreePath(path, info, testColors(), &buf))

		assert.NoDirExists(t, path)
		assert.Contains(t, buf.String(), "is not a registered git worktree")
		assert.Contains(t, buf.String(), "2.0K", "the warning must name what it deleted")
	})

	t.Run("symlink is refused", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "link")
		target := t.TempDir()
		require.NoError(t, os.Symlink(target, path))

		require.ErrorContains(t, discard(t, path), "is a symlink")
		assert.DirExists(t, target, "refusing must not delete through the link")
		_, statErr := os.Lstat(path)
		require.NoError(t, statErr, "the link itself must survive")
	})

	t.Run("regular file is refused", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "not-a-dir")
		require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))

		require.ErrorContains(t, discard(t, path), "is a file")
		assert.FileExists(t, path)
	})

	t.Run("directory holding a git checkout is refused", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "checkout")
		require.NoError(t, os.MkdirAll(filepath.Join(path, ".git"), 0o750))

		require.ErrorContains(t, discard(t, path), "holds a git checkout")
		assert.DirExists(t, path)
	})
}

// A worktree removed on failure can be recreated on disk by a process that outlives the
// run - a Unity or Burst daemon writing its cache is the observed case. The path then
// exists without being a registered worktree, and before this was classified as a resume
// target the retry died in validation with the plan branch intact but unreachable.
func TestPrepareWorktreeRunReplacesLeftoverPath(t *testing.T) {
	dir := setupTestRepo(t)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)

	runGit(t, dir, "checkout", "-b", "field-items-drop")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "task-work.txt"), []byte("committed task\n"), 0o600))
	runGit(t, dir, "add", "task-work.txt")
	runGit(t, dir, "commit", "-m", "feat: work completed before the run failed")
	branchHead := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD"))
	runGit(t, dir, "checkout", "master")

	planPath := filepath.Join(dir, "docs", "plans", "field-items-drop.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(planPath), 0o750))
	require.NoError(t, os.WriteFile(planPath, []byte("# Field items drop\n"), 0o600))
	runGit(t, dir, "add", "docs/plans/field-items-drop.md")
	runGit(t, dir, "commit", "-m", "add plan")

	leftover := filepath.Join(dir, ".loopai", "worktrees", "field-items-drop")
	burstCache := filepath.Join(leftover, "Client", "Library", "BurstCache", "manifest.cm")
	require.NoError(t, os.MkdirAll(filepath.Dir(burstCache), 0o750))
	require.NoError(t, os.WriteFile(burstCache, make([]byte, 1024), 0o600))

	wt, err := prepareWorktreeRun(opts{Worktree: true}, executePlanRequest{
		PlanFile: planPath, GitSvc: gitSvc, Config: &config.Config{}, Colors: testColors(),
		DefaultBranch: "master", WtCleanup: &cleanupHolder{},
	}, "field-items-drop")
	require.NoError(t, err, "a leftover directory must not block recreating the worktree")
	t.Cleanup(func() { _ = gitSvc.RemoveWorktree(wt.path) })

	assert.False(t, wt.resumed, "an unregistered path is not a resumable worktree")
	assert.NoFileExists(t, burstCache, "the leftover cache must be gone, not carried into the new checkout")

	registered, regErr := worktreePathRegistered(gitSvc, wt.path)
	require.NoError(t, regErr)
	assert.True(t, registered, "the replacement must be a real registered worktree")

	assert.Equal(t, "field-items-drop", strings.TrimSpace(gitOutput(t, wt.path, "branch", "--show-current")))
	runGit(t, wt.path, "merge-base", "--is-ancestor", branchHead, "HEAD")
	assert.FileExists(t, filepath.Join(wt.path, "task-work.txt"), "committed task work must survive the recreation")
	assert.FileExists(t, filepath.Join(wt.path, "docs", "plans", "field-items-drop.md"))
}

func TestValidateModelSpec(t *testing.T) {
	tests := []struct {
		name    string
		spec    string
		cfg     config.Config
		wantErr string
	}{
		{name: "empty spec uses executor defaults", spec: ""},
		{name: "provider only", spec: "claude"},
		{name: "claude model", spec: "claude:opus"},
		{name: "codex model with effort", spec: "codex:gpt-6.2-astra:high"},
		{name: "default model with explicit effort", spec: "codex::medium"},
		{name: "trailing colon is no effort at all", spec: "claude:opus:"},
		{name: "provider and effort matching is case-insensitive", spec: "Claude:opus:XHigh"},
		{name: "claude-only max stays accepted so codex keeps warning and downgrading", spec: "codex:gpt-6.2-astra:max"},
		{name: "unknown model name under a known provider", spec: "codex:my-alias:high"},
		{
			name:    "bare claude model names the prefixed rewrite",
			spec:    "opus:high",
			wantErr: `"opus:high" is missing a provider prefix; write "claude:opus:high"`,
		},
		{
			name:    "bare codex model names the prefixed rewrite",
			spec:    "gpt-6.2-astra:medium",
			wantErr: `"gpt-6.2-astra:medium" is missing a provider prefix; write "codex:gpt-6.2-astra:medium"`,
		},
		{
			name:    "bare unknown model gets no suggestion",
			spec:    "my-alias",
			wantErr: `names unknown provider "my-alias"; expected claude, codex, or custom`,
		},
		{
			name:    "unknown provider",
			spec:    "gemini:pro:high",
			wantErr: `names unknown provider "gemini"`,
		},
		{
			name:    "effort-only spec names both provider rewrites",
			spec:    ":medium",
			wantErr: `":medium" is missing a provider prefix; write "claude::medium" or "codex::medium"`,
		},
		{
			name:    "effort in the model segment",
			spec:    "codex:high",
			wantErr: `puts reasoning effort "high" in the model segment; write "codex::high"`,
		},
		{
			name:    "effort in the model segment is matched case-insensitively",
			spec:    "claude:MAX",
			wantErr: `puts reasoning effort "MAX" in the model segment; write "claude::MAX"`,
		},
		{
			name:    "wrapper claude command keeps a bare codex model on the wrapper",
			spec:    "gpt-5:high",
			cfg:     config.Config{ClaudeCommand: "pi-as-claude.sh"},
			wantErr: `"gpt-5:high" is missing a provider prefix; write "claude:gpt-5:high" to keep running it through claude_command "pi-as-claude.sh"`,
		},
		{
			name:    "wrapper claude command keeps a bare wrapper-only model on the wrapper",
			spec:    "kimi-k2",
			cfg:     config.Config{ClaudeCommand: "pi-as-claude.sh"},
			wantErr: `write "claude:kimi-k2" to keep running it through claude_command`,
		},
		{
			name:    "wrapper claude command gets no rewrite that would exceed three segments",
			spec:    "gemini:pro:high",
			cfg:     config.Config{ClaudeCommand: "pi-as-claude.sh"},
			wantErr: `names unknown provider "gemini"`,
		},
		{
			name:    "four segments",
			spec:    "codex:gpt-6.2-astra:high:extra",
			wantErr: "too many ':' separators",
		},
		{
			name:    "custom is reviewer-only",
			spec:    "custom:my-model",
			wantErr: "valid only in external_reviewers",
		},
		{
			name:    "misspelled effort",
			spec:    "claude:opus:hgih",
			wantErr: `unknown reasoning effort "hgih" (valid: low, medium, high, xhigh, max)`,
		},
		{
			name:    "codex provider naming a claude model",
			spec:    "codex:opus",
			wantErr: `"codex:opus" names a claude model under the codex provider`,
		},
		{
			name:    "claude provider naming a codex model",
			spec:    "claude:gpt-6.2-astra:high",
			wantErr: `"claude:gpt-6.2-astra:high" names a codex model under the claude provider`,
		},
		{
			name: "codex wrapper maps its own model names",
			spec: "codex:opus",
			cfg:  config.Config{CodexCommand: "my-codex-wrapper"},
		},
		{
			name: "claude wrapper maps its own model names",
			spec: "claude:gpt-6.2-astra:high",
			cfg:  config.Config{ClaudeCommand: "scripts/pi-as-claude/pi-as-claude.sh"},
		},
		{
			name:    "claude wrapper does not exempt the codex provider",
			spec:    "codex:fable",
			cfg:     config.Config{ClaudeCommand: "scripts/pi-as-claude/pi-as-claude.sh"},
			wantErr: "names a claude model under the codex provider",
		},
		{
			name:    "codex wrapper does not exempt the claude provider",
			spec:    "claude:gpt-5",
			cfg:     config.Config{CodexCommand: "my-codex-wrapper"},
			wantErr: "names a codex model under the claude provider",
		},
		{
			name:    "wrapper does not exempt the effort check",
			spec:    "codex:opus:hgih",
			cfg:     config.Config{CodexCommand: "my-codex-wrapper"},
			wantErr: `unknown reasoning effort "hgih"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateModelSpec("--review-model / review_model", tt.spec, &tt.cfg)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Contains(t, err.Error(), "--review-model / review_model", "the error must name the offending option")
		})
	}
}

func TestValidateModelSpecs(t *testing.T) {
	t.Run("every spec source is checked", func(t *testing.T) {
		tests := []struct {
			name string
			o    opts
			cfg  *config.Config
			want string
		}{
			{
				name: "plan model from cli",
				o:    opts{PlanModel: "opus:high"},
				cfg:  &config.Config{},
				want: `--plan-model / plan_model "opus:high" is missing a provider prefix; write "claude:opus:high"`,
			},
			{
				name: "task model from config",
				cfg:  &config.Config{TaskModel: "gpt-6.2-astra:medium"},
				want: `--task-model / task_model "gpt-6.2-astra:medium" is missing a provider prefix; write "codex:gpt-6.2-astra:medium"`,
			},
			{
				name: "review model from config",
				cfg:  &config.Config{ReviewModel: "codex:opus"},
				want: "--review-model / review_model",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				require.ErrorContains(t, validateModelSpecs(tt.o, tt.cfg), tt.want)
			})
		}
	})

	t.Run("cli overrides a bad config value instead of tripping over it", func(t *testing.T) {
		o := opts{ReviewModel: "codex:gpt-5.6-sol:high"}
		cfg := &config.Config{ReviewModel: "gpt-6.2-astra:high"}
		require.NoError(t, validateModelSpecs(o, cfg), "resolution order must match what the executors receive")
	})

	t.Run("unset specs are valid", func(t *testing.T) {
		require.NoError(t, validateModelSpecs(opts{}, &config.Config{}))
	})

	t.Run("an inherited bad task model is reported once under its own name", func(t *testing.T) {
		err := validateModelSpecs(opts{}, &config.Config{TaskModel: "opus"})
		require.ErrorContains(t, err, "--task-model / task_model")
		assert.NotContains(t, err.Error(), "plan_model")
		assert.NotContains(t, err.Error(), "review_model")
	})

	t.Run("the migrated working configuration passes", func(t *testing.T) {
		cfg := &config.Config{TaskModel: "codex:gpt-5.6-sol:medium", ReviewModel: "codex:gpt-5.6-sol:high"}
		require.NoError(t, validateModelSpecs(opts{}, cfg))
	})
}

func TestPhaseSpecsInheritTaskModel(t *testing.T) {
	cfg := &config.Config{TaskModel: "codex:gpt-6.2-astra:high"}
	assert.Equal(t, "codex:gpt-6.2-astra:high", resolvePlanSpec(opts{}, cfg), "plan_model inherits task_model whole")
	assert.Equal(t, "codex:gpt-6.2-astra:high", resolveReviewSpec(opts{}, cfg), "review_model inherits task_model whole")
	assert.Equal(t, config.ExternalReviewToolCodex, specProvider(resolveReviewSpec(opts{}, cfg)))
	assert.Equal(t, config.ExternalReviewToolClaude, specProvider(""), "an unset task_model means claude")

	o := opts{TaskModel: "claude:opus"}
	assert.Equal(t, "claude:opus", resolvePlanSpec(o, cfg), "a cli task model is what the phases inherit")
	assert.Equal(t, "claude:opus", resolveReviewSpec(o, cfg))
}

func TestValidateReviewerEfforts(t *testing.T) {
	t.Run("valid chain passes", func(t *testing.T) {
		selection := externalReviewSelection{Reviewers: []resolvedReviewer{
			{Provider: config.ExternalReviewToolClaude, Model: "opus", Effort: "high"},
			{Provider: config.ExternalReviewToolCodex, Model: "gpt-6.2-astra", Effort: "xhigh"},
		}}
		require.NoError(t, validateReviewerEfforts(selection))
	})

	t.Run("empty effort inherits the executor default", func(t *testing.T) {
		selection := externalReviewSelection{Reviewers: []resolvedReviewer{
			{Provider: config.ExternalReviewToolCodex, Model: "gpt-6.2-astra"},
			{Provider: config.ExternalReviewToolCustom},
		}}
		require.NoError(t, validateReviewerEfforts(selection))
	})

	t.Run("claude-only max is accepted so codex keeps its downgrade warning", func(t *testing.T) {
		selection := externalReviewSelection{Reviewers: []resolvedReviewer{
			{Provider: config.ExternalReviewToolCodex, Model: "gpt-6.2-astra", Effort: "max"},
		}}
		require.NoError(t, validateReviewerEfforts(selection))
	})

	t.Run("typo is named with its position in the chain", func(t *testing.T) {
		selection := externalReviewSelection{Reviewers: []resolvedReviewer{
			{Provider: config.ExternalReviewToolClaude, Model: "opus", Effort: "high"},
			{Provider: config.ExternalReviewToolClaude, Model: "fable", Effort: "hgih"},
		}}
		err := validateReviewerEfforts(selection)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "external reviewer entry 2 (claude)")
		assert.Contains(t, err.Error(), `unknown reasoning effort "hgih"`)
	})
}

// The unit test for validateReviewerEfforts passes even when the call is wired into a
// branch the chain path never reaches, so this exercises the resolver itself.
func TestResolveExternalReviewSelectionValidatesEfforts(t *testing.T) {
	t.Run("chain entry with a bad effort is rejected", func(t *testing.T) {
		_, err := resolveExternalReviewSelection(
			&config.Config{ExternalReviewers: "claude:opus:hgih", ExternalReviewersSet: true},
			processor.ModeFull,
		)
		require.ErrorContains(t, err, `external reviewer entry 1 (claude) has unknown reasoning effort "hgih"`)
	})

	t.Run("chain entry with an effort in the model segment is rejected", func(t *testing.T) {
		_, err := resolveExternalReviewSelection(
			&config.Config{ExternalReviewers: "claude:opus,codex:high", ExternalReviewersSet: true},
			processor.ModeFull,
		)
		require.ErrorContains(t, err, `external reviewer entry 2 (codex) puts reasoning effort "high" in the model segment; write "codex::high"`)
	})

	t.Run("bad effort later in the chain is rejected with its position", func(t *testing.T) {
		chain := "claude:opus:high,claude:fable:sky-high"
		_, err := resolveExternalReviewSelection(
			&config.Config{ExternalReviewers: chain, ExternalReviewersSet: true},
			processor.ModeFull,
		)
		require.ErrorContains(t, err, "external reviewer entry 2 (claude)")
	})

	t.Run("valid chain still resolves", func(t *testing.T) {
		chain := "claude:opus:high,claude:fable:max"
		selection, err := resolveExternalReviewSelection(
			&config.Config{ExternalReviewers: chain, ExternalReviewersSet: true},
			processor.ModeFull,
		)
		require.NoError(t, err)
		require.Len(t, selection.Reviewers, 2)
		assert.Equal(t, "high", selection.Reviewers[0].Effort)
	})
}

// awakeProbe counts sleep-inhibitor acquisitions so wiring tests can prove activity reached the
// keep-awake holder without spawning a real inhibitor.
type awakeProbe struct {
	acquires atomic.Int32
	releases atomic.Int32
}

func (p *awakeProbe) Acquire() error { p.acquires.Add(1); return nil }
func (p *awakeProbe) Release()       { p.releases.Add(1) }

func TestBuildRunnerLoggerRenewsKeepAwake(t *testing.T) {
	probe := &awakeProbe{}
	keep := awake.NewWithBackend(probe, time.Hour)
	t.Cleanup(keep.Stop)
	inner := &runnerLoggerRecorder{}

	out, _ := buildRunnerLogger(nil, nil, keep, inner, nil)
	out.PrintAligned("executor output")

	assert.Equal(t, int32(1), probe.acquires.Load())
	assert.Equal(t, []string{"aligned: executor output"}, inner.calls)
}

func TestExecutePlanRenewsKeepAwake(t *testing.T) {
	dir := setupTestRepo(t)
	originalDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { require.NoError(t, os.Chdir(originalDir)) })
	planPath := filepath.Join(dir, "docs", "plans", "awake.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(planPath), 0o750))
	require.NoError(t, os.WriteFile(planPath,
		[]byte("# Plan\n\n### Task 1: Done\n\n- [x] already complete\n"), 0o600))
	fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
	writeExecutable(t, fakeClaude, `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"content_block_delta","delta":{"type":"text_delta","text":"<<<RALPHEX:ALL_TASKS_DONE>>>"}}'
printf '%s\n' '{"type":"result","result":""}'
`)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	probe := &awakeProbe{}
	keep := awake.NewWithBackend(probe, time.Hour)
	t.Cleanup(keep.Stop)

	err = executePlan(t.Context(), opts{TasksOnly: true, MaxIterations: 1, NoColor: true}, executePlanRequest{
		PlanFile: planPath, Mode: processor.ModeTasksOnly, GitSvc: gitSvc,
		Config: &config.Config{ClaudeCommand: fakeClaude}, Colors: testColors(), BaseRef: "master",
		KeepAwake: keep, Outcome: &planExecutionOutcome{},
	})
	require.NoError(t, err)

	assert.Equal(t, int32(1), probe.acquires.Load(), "execution activity must renew the hold")
	assert.Equal(t, int32(0), probe.releases.Load(), "the holder outlives one plan so a chain can reuse it")
}

func TestRunGenAgentsModeRenewsKeepAwake(t *testing.T) {
	dir := setupTestRepo(t)
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(origDir) })
	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "claude"), "#!/bin/sh\ncat >/dev/null\n")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg, err := config.LoadReadOnly(filepath.Join(t.TempDir(), "global"))
	require.NoError(t, err)
	probe := &awakeProbe{}
	keep := awake.NewWithBackend(probe, time.Hour)
	t.Cleanup(keep.Stop)

	err = runGenAgentsMode(t.Context(), opts{NoColor: true}, cfg, testColors(), nil, keep)
	require.NoError(t, err)

	assert.Equal(t, int32(1), probe.acquires.Load())
}

func TestRunResolvesKeepAwakeFromConfig(t *testing.T) {
	tests := []struct {
		name   string
		config string
		want   bool
	}{
		{name: "default is enabled", config: "", want: true},
		{name: "explicit false disables", config: "keep_awake = false\n", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupTestRepo(t)
			origDir, err := os.Getwd()
			require.NoError(t, err)
			require.NoError(t, os.Chdir(dir))
			t.Cleanup(func() { _ = os.Chdir(origDir) })
			configDir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(configDir, "config"), []byte(
				tc.config+"claude_command = missing-loopai-claude-command\n"), 0o600))

			original := newAwakeHolder
			t.Cleanup(func() { newAwakeHolder = original })
			var enabledCalls []bool
			newAwakeHolder = func(enabled bool) *awake.Holder {
				enabledCalls = append(enabledCalls, enabled)
				return nil
			}

			err = run(t.Context(), opts{Review: true, ConfigDir: configDir, NoColor: true})
			require.ErrorContains(t, err, "nothing to review")
			assert.Equal(t, []bool{tc.want}, enabledCalls)
		})
	}
}

func TestValidateReviewerProviders(t *testing.T) {
	for _, tt := range []struct {
		name      string
		reviewers []resolvedReviewer
		want      string
	}{
		{"codex mismatch", []resolvedReviewer{{Provider: "codex", Model: "fable", Effort: "high"}}, `external reviewer entry 1 (codex) names a claude model "fable:high"`},
		{"claude mismatch later in chain", []resolvedReviewer{{Provider: "claude", Model: "opus"}, {Provider: "claude", Model: "gpt-6.2-astra"}}, `external reviewer entry 2 (claude) names a codex model "gpt-6.2-astra"`},
		{"matching", []resolvedReviewer{{Provider: "claude", Model: "opus", Effort: "high"}, {Provider: "codex", Model: "gpt-6.2-astra", Effort: "high"}}, ""},
		{"custom", []resolvedReviewer{{Provider: "custom", Model: "gpt-5"}}, ""},
		{"unknown", []resolvedReviewer{{Provider: "codex", Model: "my-alias"}}, ""},
		{"empty model", []resolvedReviewer{{Provider: "claude", Effort: "high"}}, ""},
		{"empty selection", nil, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validateReviewerProviders(externalReviewSelection{Reviewers: tt.reviewers}, &config.Config{ExternalReviewersSet: true})
			if tt.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.want)
			}
		})
	}
}

func TestResolveExternalReviewSelectionValidatesProviders(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  config.Config
		want string
	}{
		{
			name: "chain",
			cfg:  config.Config{ExternalReviewersSet: true, ExternalReviewers: "claude:gpt-6.2-astra:high"},
			want: `external reviewer entry 1 (claude) names a codex model "gpt-6.2-astra:high"`,
		},
		{
			name: "chain codex without model takes the codex reviewer default",
			cfg:  config.Config{ExternalReviewersSet: true, ExternalReviewers: "codex, codex::high"},
		},
		{
			name: "chain explicit codex model names entry",
			cfg:  config.Config{ExternalReviewersSet: true, ExternalReviewers: "codex:fable"},
			want: `external reviewer entry 1 (codex) names a claude model "fable"`,
		},
		{
			name: "chain explicit claude model names entry without the filled effort",
			cfg:  config.Config{ExternalReviewersSet: true, ExternalReviewers: "claude:gpt-5"},
			want: `external reviewer entry 1 (claude) names a codex model "gpt-5"`,
		},
		{
			name: "claude wrapper chain",
			cfg:  config.Config{ClaudeCommand: "scripts/codex-as-claude/codex-as-claude.sh", ExternalReviewersSet: true, ExternalReviewers: "claude:gpt-5"},
		},
		{
			name: "codex wrapper chain",
			cfg:  config.Config{CodexCommand: "my-codex-wrapper", ExternalReviewersSet: true, ExternalReviewers: "codex:fable:high"},
		},
		{
			name: "claude wrapper does not exempt real codex later in chain",
			cfg:  config.Config{ClaudeCommand: "pi-as-claude.sh", ExternalReviewersSet: true, ExternalReviewers: "claude:gpt-5,codex:fable:high"},
			want: `external reviewer entry 2 (codex) names a claude model "fable:high"`,
		},
		{
			name: "codex wrapper does not exempt real claude later in chain",
			cfg:  config.Config{CodexCommand: "my-codex-wrapper", ExternalReviewersSet: true, ExternalReviewers: "codex:fable,claude:gpt-5:high"},
			want: `external reviewer entry 2 (claude) names a codex model "gpt-5:high"`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, applyCLIOverrides(opts{}, &tt.cfg))
			_, err := resolveExternalReviewSelection(&tt.cfg, processor.ModeFull)
			if tt.want == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tt.want)
			}
		})
	}
}

func TestValidateModelSpecs_PhaseCombinations(t *testing.T) {
	t.Run("syntax checked first", func(t *testing.T) {
		err := validateModelSpecs(opts{}, &config.Config{TaskModel: "codex:gpt-5:hgih", ReviewModel: "claude:opus"})
		require.ErrorContains(t, err, "unknown reasoning effort")
	})
	t.Run("provider/model mismatch", func(t *testing.T) {
		err := validateModelSpecs(opts{}, &config.Config{TaskModel: "claude:gpt-5:high"})
		require.ErrorContains(t, err, "names a codex model under the claude provider")
	})
	t.Run("mixed phase providers pass", func(t *testing.T) {
		require.NoError(t, validateModelSpecs(opts{}, &config.Config{
			PlanModel: "claude:opus", TaskModel: "codex:gpt-5", ReviewModel: "claude:opus:high"}))
		require.NoError(t, validateModelSpecs(opts{}, &config.Config{TaskModel: "claude:opus", ReviewModel: "codex:gpt-5"}))
	})
	t.Run("matching provider passes", func(t *testing.T) {
		require.NoError(t, validateModelSpecs(opts{}, &config.Config{TaskModel: "claude:fable:high"}))
	})
}

func TestWorktreeExecuteRequestForwardsChainNotLast(t *testing.T) {
	// a worktree chain member other than the last must not sync with the base: its branch is the
	// next member's start, so the flag has to survive the request rebuilt inside the worktree
	for _, notLast := range []bool{true, false} {
		got := worktreeExecuteRequest(executePlanRequest{PlanFile: "main.md", ChainNotLast: notLast},
			worktreeRun{planFile: "wt.md"}, nil, nil, nil)
		assert.Equal(t, notLast, got.ChainNotLast)
		assert.Equal(t, "wt.md", got.PlanFile)
		assert.Equal(t, "main.md", got.MainPlanFile)
	}
}

func TestWorktreeExecuteRequestForwardsDetachedKnobs(t *testing.T) {
	// a knob the rebuilt request drops would make a detached run archive into the invoking checkout
	// or lose its worktree without any error
	hookCalls := 0
	hook := func(attemptStart) error { hookCalls++; return nil }
	usageCalls := 0
	usageHook := func(processor.SessionUsage) { usageCalls++ }
	tests := []struct {
		name   string
		req    executePlanRequest
		assert func(t *testing.T, got executePlanRequest)
	}{
		{name: "keep worktree on failure", req: executePlanRequest{KeepWorktreeOnFailure: true},
			assert: func(t *testing.T, got executePlanRequest) { assert.True(t, got.KeepWorktreeOnFailure) }},
		{name: "archive on run branch", req: executePlanRequest{ArchiveOnRunBranch: true},
			assert: func(t *testing.T, got executePlanRequest) { assert.True(t, got.ArchiveOnRunBranch) }},
		{name: "attempt started", req: executePlanRequest{AttemptStarted: hook},
			assert: func(t *testing.T, got executePlanRequest) {
				require.NotNil(t, got.AttemptStarted)
				before := hookCalls
				require.NoError(t, got.AttemptStarted(attemptStart{}))
				assert.Equal(t, before+1, hookCalls, "the copied hook is the caller's")
			}},
		{name: "usage handler", req: executePlanRequest{UsageHandler: usageHook},
			assert: func(t *testing.T, got executePlanRequest) {
				require.NotNil(t, got.UsageHandler)
				before := usageCalls
				got.UsageHandler(processor.SessionUsage{})
				assert.Equal(t, before+1, usageCalls, "the copied usage handler is the caller's")
			}},
		{name: "in-place attempt hook is not copied", req: executePlanRequest{InPlaceAttemptStarted: hook},
			assert: func(t *testing.T, got executePlanRequest) {
				assert.Nil(t, got.InPlaceAttemptStarted, "a worktree run records its start through AttemptStarted only")
			}},
		{name: "unset knobs stay unset", req: executePlanRequest{},
			assert: func(t *testing.T, got executePlanRequest) {
				assert.False(t, got.KeepWorktreeOnFailure)
				assert.False(t, got.ArchiveOnRunBranch)
				assert.Nil(t, got.AttemptStarted)
				assert.Nil(t, got.UsageHandler)
			}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.assert(t, worktreeExecuteRequest(tc.req, worktreeRun{planFile: "wt.md"}, nil, nil, nil))
		})
	}
}

func TestFinalizeModeFor(t *testing.T) {
	tests := []struct {
		name         string
		mode         processor.Mode
		finalize     string
		chainNotLast bool
		want         string
		wantWarning  string
	}{
		{name: "unset is none", mode: processor.ModeFull, want: config.FinalizeNone},
		{name: "full keeps merge", mode: processor.ModeFull, finalize: config.FinalizeMerge, want: config.FinalizeMerge},
		{name: "full keeps pr", mode: processor.ModeFull, finalize: config.FinalizePR, want: config.FinalizePR},
		{name: "review degrades pr to sync", mode: processor.ModeReview, finalize: config.FinalizePR,
			want: config.FinalizeSync, wantWarning: "--review and --external-only sync with the base only"},
		{name: "external-only degrades merge to sync", mode: processor.ModeCodexOnly, finalize: config.FinalizeMerge,
			want: config.FinalizeSync, wantWarning: "finalize = merge opens a pull request only for plan execution"},
		{name: "review keeps sync", mode: processor.ModeReview, finalize: config.FinalizeSync, want: config.FinalizeSync},
		{name: "tasks-only has no finalize", mode: processor.ModeTasksOnly, finalize: config.FinalizePR,
			want: config.FinalizeNone, wantWarning: "finalize = pr has no effect under --tasks-only"},
		{name: "tasks-only with none is silent", mode: processor.ModeTasksOnly, finalize: config.FinalizeNone,
			want: config.FinalizeNone},
		{name: "non-last chain member", mode: processor.ModeFull, finalize: config.FinalizeMerge, chainNotLast: true,
			want: config.FinalizeNone},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := executePlanRequest{Mode: tc.mode, ChainNotLast: tc.chainNotLast, Config: &config.Config{Finalize: tc.finalize}}
			assert.Equal(t, tc.want, finalizeModeFor(req))
			warning := finalizeStartupWarning(req)
			if tc.wantWarning == "" {
				assert.Empty(t, warning)
				return
			}
			assert.Contains(t, warning, tc.wantWarning)
		})
	}

	t.Run("nil config", func(t *testing.T) {
		assert.Equal(t, config.FinalizeNone, finalizeModeFor(executePlanRequest{Mode: processor.ModeFull}))
		assert.Empty(t, finalizeStartupWarning(executePlanRequest{Mode: processor.ModeFull}))
	})
}

func TestReviewCadenceFor(t *testing.T) {
	chain := externalReviewSelection{Resolved: true, Explicit: true,
		Reviewers: []resolvedReviewer{{Provider: "codex", Model: "gpt-6.2-astra"}}}
	tests := []struct {
		name        string
		mode        processor.Mode
		cadence     string
		selection   externalReviewSelection
		want        string
		wantWarning string
	}{
		{name: "unset is end", mode: processor.ModeFull, selection: chain, want: config.ReviewCadenceEnd},
		{name: "explicit end", mode: processor.ModeFull, cadence: config.ReviewCadenceEnd, selection: chain,
			want: config.ReviewCadenceEnd},
		{name: "full keeps task", mode: processor.ModeFull, cadence: config.ReviewCadenceTask, selection: chain,
			want: config.ReviewCadenceTask},
		{name: "full with empty chain", mode: processor.ModeFull, cadence: config.ReviewCadenceTask,
			selection: externalReviewSelection{Resolved: true}, want: config.ReviewCadenceEnd,
			wantWarning: "review_cadence = task has no external reviewers to run"},
		{name: "review ignores task", mode: processor.ModeReview, cadence: config.ReviewCadenceTask, selection: chain,
			want: config.ReviewCadenceEnd, wantWarning: "review_cadence = task has no effect under --review,"},
		{name: "external-only ignores task", mode: processor.ModeCodexOnly, cadence: config.ReviewCadenceTask,
			selection: chain, want: config.ReviewCadenceEnd,
			wantWarning: "review_cadence = task has no effect under --external-only"},
		{name: "tasks-only ignores task", mode: processor.ModeTasksOnly, cadence: config.ReviewCadenceTask,
			selection: chain, want: config.ReviewCadenceEnd,
			wantWarning: "review_cadence = task has no effect under --tasks-only"},
		{name: "tasks-only with end is silent", mode: processor.ModeTasksOnly, cadence: config.ReviewCadenceEnd,
			selection: chain, want: config.ReviewCadenceEnd},
		{name: "review with empty chain and end is silent", mode: processor.ModeReview, want: config.ReviewCadenceEnd},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := executePlanRequest{Mode: tc.mode, ExternalReview: tc.selection, Config: &config.Config{ReviewCadence: tc.cadence}}
			assert.Equal(t, tc.want, reviewCadenceFor(req))
			warning := reviewCadenceStartupWarning(req)
			if tc.wantWarning == "" {
				assert.Empty(t, warning)
				return
			}
			assert.Contains(t, warning, tc.wantWarning)
		})
	}

	t.Run("nil config", func(t *testing.T) {
		req := executePlanRequest{Mode: processor.ModeFull, ExternalReview: chain}
		assert.Equal(t, config.ReviewCadenceEnd, reviewCadenceFor(req))
		assert.Empty(t, reviewCadenceStartupWarning(req))
	})
}

func TestFinalizeResultRendering(t *testing.T) {
	merged := processor.FinalizeOutcome{Status: processor.FinalizeResolved, Base: "origin/master", Files: []string{"a.go", "b.go"}}
	tests := []struct {
		name       string
		res        finalizeResult
		wantLines  []string
		wantNote   string
		wantNotify string
	}{
		{name: "nothing", res: finalizeResult{mode: config.FinalizeNone, sync: processor.FinalizeOutcome{Status: processor.FinalizeSkipped}}},
		{name: "sync only", res: finalizeResult{mode: config.FinalizeSync, sync: merged},
			wantLines: []string{"finalize: merged origin/master (2 files resolved)"}, wantNote: "synced",
			wantNotify: "merged origin/master (2 files resolved)"},
		{name: "PR opened", res: finalizeResult{mode: config.FinalizePR, sync: merged, prOpened: true,
			prURL: "https://github.com/acme/repo/pull/7"},
			wantLines:  []string{"finalize: merged origin/master (2 files resolved)", "PR: https://github.com/acme/repo/pull/7"},
			wantNote:   "PR opened",
			wantNotify: "merged origin/master (2 files resolved); PR opened"},
		{name: "PR opened without URL", res: finalizeResult{mode: config.FinalizePR, sync: merged, prOpened: true},
			wantLines: []string{"finalize: merged origin/master (2 files resolved)", "PR opened"}, wantNote: "PR opened",
			wantNotify: "merged origin/master (2 files resolved); PR opened"},
		{name: "PR merged", res: finalizeResult{mode: config.FinalizeMerge, sync: merged, prOpened: true, merged: true,
			prURL: "https://github.com/acme/repo/pull/7"},
			wantLines: []string{"finalize: merged origin/master (2 files resolved)", "PR: https://github.com/acme/repo/pull/7",
				"PR merged"},
			wantNote: "PR merged", wantNotify: "merged origin/master (2 files resolved); PR merged"},
		{name: "checks failed", res: finalizeResult{mode: config.FinalizeMerge, sync: merged, prOpened: true,
			prURL: "https://github.com/acme/repo/pull/7", incomplete: errors.New("PR checks failed: build fail")},
			wantLines:  []string{"finalize: merged origin/master (2 files resolved)", "PR: https://github.com/acme/repo/pull/7"},
			wantNote:   "finalize incomplete",
			wantNotify: "merged origin/master (2 files resolved); PR opened; incomplete: PR checks failed: build fail"},
		{name: "blocked sync", res: finalizeResult{mode: config.FinalizePR,
			sync:       processor.FinalizeOutcome{Status: processor.FinalizeBlocked, Reason: "needs a decision"},
			incomplete: errors.New("base sync blocked: needs a decision")},
			wantNote: "finalize incomplete", wantNotify: "incomplete: base sync blocked: needs a decision"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantLines, tc.res.summaryLines())
			assert.Equal(t, tc.wantNote, tc.res.statusNote())
			assert.Equal(t, tc.wantNotify, tc.res.notifyText())
			result := tc.res.annotate(notify.Result{Status: "success"})
			assert.Equal(t, tc.wantNotify, result.Finalize)
			assert.Equal(t, tc.res.prURL, result.PRURL)
		})
	}
}

func TestDisplayStatsFinalize(t *testing.T) {
	chdirTemp(t)
	colors := testColors()
	baseLog, err := progress.NewLogger(progress.Config{
		PlanFile: "x.md", Mode: "full", Branch: "main", NoColor: true,
	}, colors, &status.PhaseHolder{})
	require.NoError(t, err)
	defer func() { _ = baseLog.Close() }()

	fin := finalizeResult{mode: config.FinalizeMerge,
		sync:     processor.FinalizeOutcome{Status: processor.FinalizeMerged, Base: "origin/master"},
		prOpened: true, prURL: "https://github.com/acme/repo/pull/7",
		incomplete: errors.New("PR checks failed: build fail")}
	req := executePlanRequest{PlanFile: "docs/plans/feature.md", Colors: colors}
	output := captureStdout(t, func() {
		displayStats(req, baseLog, git.DiffStats{}, "1s", "main", false, errors.New("move feature.md: hook rejected"), fin)
	})
	assert.Contains(t, output, "  finalize: merged origin/master\n  PR: https://github.com/acme/repo/pull/7\n")
	assert.True(t, strings.HasSuffix(output, "  finalize incomplete: PR checks failed: build fail\n"),
		"the finalize stop must be the last summary line, got %q", output)
	assert.Greater(t, strings.Index(output, "finalize incomplete"), strings.Index(output, "plan archive incomplete"))
	assert.Greater(t, strings.Index(output, "finalize: merged"), strings.Index(output, "progress log:"))
}

// recordingFinalizeLog captures the progress lines runFinalizeCloseout writes.
type recordingFinalizeLog struct{ prints, warns []string }

func (l *recordingFinalizeLog) Print(format string, args ...any) {
	l.prints = append(l.prints, fmt.Sprintf(format, args...))
}

func (l *recordingFinalizeLog) Warn(format string, args ...any) {
	l.warns = append(l.warns, fmt.Sprintf(format, args...))
}

// finalizeGHStub answers gh the way finalize calls it. GH_CHECKS selects the checks behavior
// (pass, fail, nochecks, late, hang, slow), GH_MERGE=refuse makes the merge fail, GH_MERGE=queue
// leaves the PR open after a successful merge call as a merge queue does, and GH_PR_URL=none
// makes pr create print no URL; the PR body is saved to GH_PR_BODY and every call is appended to
// GH_ARGS_LOG as one line.
const finalizeGHStub = `#!/bin/sh
printf '%s\n' "$*" >> "$GH_ARGS_LOG"
case "$1 $2" in
"repo view") printf '%s\n' 'acme/repo'; exit 0 ;;
"pr create")
  cat > "$GH_PR_BODY"
  if [ "$GH_PR_URL" != none ]; then printf '%s\n' 'https://github.com/acme/repo/pull/7'; fi
  exit 0 ;;
"pr checks")
  n=$(cat "$GH_CHECKS_COUNT" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$GH_CHECKS_COUNT"
  case "$GH_CHECKS" in
  pass) printf 'build\tpass\t1m\thttps://ci.example/1\n'; exit 0 ;;
  fail) printf 'lint\tpass\t1m\thttps://ci.example/2\nbuild\tfail\t1m\thttps://ci.example/1\n'; exit 1 ;;
  nochecks) printf "no checks reported on the 'feature' branch\n" >&2; exit 1 ;;
  late) if [ "$n" -lt 2 ]; then printf "no checks reported on the 'feature' branch\n" >&2; exit 1; fi; exit 0 ;;
  hang) exec sleep 5 ;;
  slow) sleep 0.3; exit 0 ;;
  esac ;;
"pr merge")
  if [ "$GH_MERGE" = refuse ]; then printf 'X Pull request acme/repo#7 is not mergeable: the base branch policy prohibits the merge.\n' >&2; exit 1; fi
  exit 0 ;;
"pr view")
  if [ "$GH_MERGE" = queue ]; then printf 'OPEN\n'; else printf 'MERGED\n'; fi
  exit 0 ;;
esac
exit 3
`

type finalizePRFixture struct {
	dir, remote, argsLog, prBodyFile string
	svc                              *git.Service
}

// prBody returns the body the last gh pr create received on stdin.
func (f finalizePRFixture) prBody(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(f.prBodyFile)
	require.NoError(t, err)
	return string(data)
}

// advanceOriginBase commits name to origin's master through a separate clone, leaving the local
// master and refs/remotes/origin/master behind, and returns origin's new master commit.
func (f finalizePRFixture) advanceOriginBase(t *testing.T, name, content string) string {
	t.Helper()
	clone := filepath.Join(t.TempDir(), "upstream")
	runGit(t, filepath.Dir(clone), "clone", "--branch", "master", f.remote, clone)
	runGit(t, clone, "config", "user.email", "upstream@test.com")
	runGit(t, clone, "config", "user.name", "upstream")
	runGit(t, clone, "config", "commit.gpgsign", "false")
	runGit(t, clone, "config", "core.autocrlf", "false")
	require.NoError(t, os.WriteFile(filepath.Join(clone, name), []byte(content), 0o600))
	runGit(t, clone, "add", name)
	runGit(t, clone, "commit", "-m", "base moved")
	runGit(t, clone, "push", "origin", "master")
	return strings.TrimSpace(gitOutput(t, clone, "rev-parse", "HEAD"))
}

func (f finalizePRFixture) ghCalls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(f.argsLog)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (f finalizePRFixture) request(finalize string) executePlanRequest {
	return executePlanRequest{
		Mode: processor.ModeFull, GitSvc: f.svc, BaseRef: "master",
		Config: &config.Config{Finalize: finalize, FinalizeMergeMethod: "squash", FinalizeChecksTimeout: time.Minute},
	}
}

func setupFinalizePRFixture(t *testing.T) finalizePRFixture {
	t.Helper()
	return setupFinalizeFixture(t, nil)
}

// setupFinalizeFixture builds a feature branch one commit ahead of master, with baseFiles
// committed on master first. origin is a GitHub URL, as PR creation requires; a git wrapper
// redirects its fetches and pushes to a local bare repository that starts with master.
func setupFinalizeFixture(t *testing.T, baseFiles map[string]string) finalizePRFixture {
	t.Helper()
	dir := setupTestRepo(t)
	runGit(t, dir, "config", "core.autocrlf", "false")
	if len(baseFiles) > 0 {
		for name, content := range baseFiles {
			path := filepath.Join(dir, filepath.FromSlash(name))
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			runGit(t, dir, "add", name)
		}
		runGit(t, dir, "commit", "-m", "base files")
	}
	remote := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, filepath.Dir(remote), "init", "--bare", remote)
	runGit(t, dir, "push", remote, "master")
	runGit(t, dir, "remote", "add", "origin", "https://github.com/acme/repo.git")
	runGit(t, dir, "update-ref", "refs/remotes/origin/master", "master")
	runGit(t, dir, "checkout", "-b", "feature")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("feature\n"), 0o600))
	runGit(t, dir, "add", "feature.txt")
	runGit(t, dir, "commit", "-m", "feature")
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	t.Setenv("PR_TEST_REAL_GIT", realGit)
	t.Setenv("PR_TEST_REMOTE", remote)
	gitWrapper := filepath.Join(t.TempDir(), "git-wrapper")
	// push runs as "push -u origin <refspec>", the finalize fetch as
	// "fetch --no-tags origin <refspec>"
	writeExecutable(t, gitWrapper, `#!/bin/sh
if [ "$1" = push ]; then
  refspec=$4
  "$PR_TEST_REAL_GIT" push "$PR_TEST_REMOTE" "$refspec" || exit $?
  exit 0
fi
if [ "$1" = fetch ] && [ "$3" = origin ]; then
  exec "$PR_TEST_REAL_GIT" fetch "$2" "$PR_TEST_REMOTE" "$4"
fi
exec "$PR_TEST_REAL_GIT" "$@"
`)
	svc, err := git.NewService(dir, noopLogger(), gitWrapper)
	require.NoError(t, err)

	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "gh"), finalizeGHStub)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	argsLog := filepath.Join(binDir, "gh-args.log")
	prBodyFile := filepath.Join(binDir, "pr-body.md")
	t.Setenv("GH_ARGS_LOG", argsLog)
	t.Setenv("GH_PR_BODY", prBodyFile)
	t.Setenv("GH_PR_URL", "")
	t.Setenv("GH_CHECKS_COUNT", filepath.Join(binDir, "checks-count"))
	t.Setenv("GH_CHECKS", "pass")
	t.Setenv("GH_MERGE", "")
	return finalizePRFixture{dir: dir, remote: remote, argsLog: argsLog, prBodyFile: prBodyFile, svc: svc}
}

func shortenFinalizeChecksGrace(t *testing.T, grace time.Duration) {
	t.Helper()
	origGrace, origRetry := finalizeNoChecksGrace, finalizeNoChecksRetry
	finalizeNoChecksGrace, finalizeNoChecksRetry = grace, 10*time.Millisecond
	t.Cleanup(func() { finalizeNoChecksGrace, finalizeNoChecksRetry = origGrace, origRetry })
}

func TestRunFinalizeCloseout(t *testing.T) {
	synced := processor.FinalizeOutcome{Status: processor.FinalizeMerged, Base: "origin/master"}
	const prURL = "https://github.com/acme/repo/pull/7"

	t.Run("pr opens the pull request against the synced base", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		log := &recordingFinalizeLog{}

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizePR), synced, "", log)

		require.NoError(t, res.incomplete)
		assert.True(t, res.prOpened)
		assert.Equal(t, prURL, res.prURL)
		assert.False(t, res.merged)
		calls := f.ghCalls(t)
		require.Len(t, calls, 2)
		assert.Equal(t, "repo view acme/repo --json nameWithOwner --jq .nameWithOwner", calls[0])
		assert.Contains(t, calls[1], "pr create --repo acme/repo --base master --head feature")
		head := strings.TrimSpace(gitOutput(t, f.dir, "rev-parse", "feature"))
		assert.Equal(t, head, strings.TrimSpace(gitOutput(t, f.remote, "rev-parse", "refs/heads/feature")))
		assert.Equal(t, []string{"finalize: opened pull request " + prURL}, log.prints)
		assert.Empty(t, log.warns)
	})

	t.Run("in-memory report survives worktree archival outside the branch", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		// The run checkout still has the active plan, but no archived report sidecar.
		planDir := filepath.Join(f.dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(planDir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(planDir, "20261005-feature.md"),
			[]byte("# Feature title\n## Overview\nLegacy overview."), 0o600))
		// joined under the resolved root: ShowFile cannot resolve symlinks in a directory that is absent
		_, err := f.svc.ShowFile("refs/heads/feature",
			filepath.Join(f.svc.Root(), "docs", "plans", "completed", "20261005-feature.report.md"))
		require.ErrorIs(t, err, git.ErrPathNotFound)

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizePR), synced, prReportFixture, &recordingFinalizeLog{})

		require.NoError(t, res.incomplete)
		assert.True(t, res.prOpened)
		body := f.prBody(t)
		assert.Contains(t, body, "Delivered report-backed PRs.")
		assert.NotContains(t, body, "Legacy overview.")
		assert.Contains(t, body, "## Merge danger")
		assert.Contains(t, body, "<details><summary>External review</summary>")
		assert.Contains(t, body, "<details><summary>Validation</summary>")
		assert.Contains(t, body, "- Files changed: 1\n- Additions: 1\n- Deletions: 0")
	})

	t.Run("pr body stats exclude the base changes the sync merged in", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		f.advanceOriginBase(t, "base.txt", "one\ntwo\nthree\n")
		runGit(t, f.dir, "fetch", f.remote, "+refs/heads/master:refs/remotes/origin/master")
		runGit(t, f.dir, "merge", "--no-edit", "origin/master")
		behind, err := f.svc.BranchDiffStats("master", "feature")
		require.NoError(t, err)
		require.Equal(t, git.DiffStats{Files: 2, Additions: 4}, behind,
			"the local base must lag origin/master for this case to tell the two bases apart")

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizePR), synced, "", &recordingFinalizeLog{})

		require.NoError(t, res.incomplete)
		assert.Contains(t, f.prBody(t), "- Files changed: 1\n- Additions: 1\n- Deletions: 0")
	})

	t.Run("merge waits for green checks and merges with the configured method", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		log := &recordingFinalizeLog{}
		head := strings.TrimSpace(gitOutput(t, f.dir, "rev-parse", "HEAD"))
		baseHead := strings.TrimSpace(gitOutput(t, f.dir, "rev-parse", "master"))

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizeMerge), synced, "", log)

		require.NoError(t, res.incomplete)
		assert.True(t, res.merged)
		calls := f.ghCalls(t)
		require.Len(t, calls, 5)
		assert.Equal(t, "pr checks "+prURL+" --watch --fail-fast", calls[2])
		assert.Equal(t, "pr merge "+prURL+" --squash --match-head-commit "+head, calls[3])
		assert.Equal(t, "pr view "+prURL+" --json state --jq .state", calls[4])
		assert.Contains(t, log.prints, "finalize: merged pull request "+prURL)
		assert.Equal(t, baseHead, strings.TrimSpace(gitOutput(t, f.dir, "rev-parse", "master")),
			"the local base branch is never touched")
		assert.Equal(t, "feature", currentGitBranch(t, f.dir))
	})

	t.Run("failing checks stop before the merge", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		t.Setenv("GH_CHECKS", "fail")
		log := &recordingFinalizeLog{}

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizeMerge), synced, "", log)

		require.Error(t, res.incomplete)
		assert.Contains(t, res.incomplete.Error(),
			"PR checks failed: lint pass 1m https://ci.example/2; build fail 1m https://ci.example/1")
		assert.True(t, res.prOpened)
		assert.False(t, res.merged)
		for _, call := range f.ghCalls(t) {
			assert.NotContains(t, call, "pr merge")
		}
		require.Len(t, log.warns, 1)
		assert.Contains(t, log.warns[0], "finalize incomplete: PR checks failed")
	})

	t.Run("checks timeout stops before the merge", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		t.Setenv("GH_CHECKS", "hang")
		req := f.request(config.FinalizeMerge)
		req.Config.FinalizeChecksTimeout = 300 * time.Millisecond

		start := time.Now()
		res := runFinalizeCloseout(t.Context(), req, synced, "", &recordingFinalizeLog{})

		require.Error(t, res.incomplete)
		assert.Equal(t, "PR checks did not finish within 300ms", res.incomplete.Error())
		assert.Less(t, time.Since(start), 4*time.Second, "the timeout must stop gh pr checks --watch")
		assert.False(t, res.merged)
	})

	t.Run("no checks after the grace period merges", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		t.Setenv("GH_CHECKS", "nochecks")
		shortenFinalizeChecksGrace(t, 0)

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizeMerge), synced, "", &recordingFinalizeLog{})

		require.NoError(t, res.incomplete)
		assert.True(t, res.merged)
	})

	t.Run("checks deadline during the no-checks retry stops before the merge", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		t.Setenv("GH_CHECKS", "nochecks")
		shortenFinalizeChecksGrace(t, time.Minute)
		finalizeNoChecksRetry = time.Minute // the deadline must expire inside the retry sleep
		req := f.request(config.FinalizeMerge)
		req.Config.FinalizeChecksTimeout = 300 * time.Millisecond

		start := time.Now()
		res := runFinalizeCloseout(t.Context(), req, synced, "", &recordingFinalizeLog{})

		require.Error(t, res.incomplete)
		assert.Equal(t, "PR checks did not finish within 300ms", res.incomplete.Error())
		assert.Less(t, time.Since(start), 4*time.Second)
		assert.False(t, res.merged)
	})

	t.Run("checks registered late are waited for", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		t.Setenv("GH_CHECKS", "late")
		shortenFinalizeChecksGrace(t, time.Minute)

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizeMerge), synced, "", &recordingFinalizeLog{})

		require.NoError(t, res.incomplete)
		assert.True(t, res.merged)
		checks := 0
		for _, call := range f.ghCalls(t) {
			if strings.HasPrefix(call, "pr checks") {
				checks++
			}
		}
		assert.Equal(t, 2, checks)
	})

	t.Run("refused merge is incomplete", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		t.Setenv("GH_MERGE", "refuse")

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizeMerge), synced, "", &recordingFinalizeLog{})

		require.Error(t, res.incomplete)
		assert.Contains(t, res.incomplete.Error(), "merge pull request: X Pull request acme/repo#7 is not mergeable")
		assert.True(t, res.prOpened)
		assert.False(t, res.merged)
	})

	t.Run("checks wait keeps the keep-awake hold past its idle window", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		t.Setenv("GH_CHECKS", "slow")
		probe := &awakeProbe{}
		keep := awake.NewWithBackend(probe, 20*time.Millisecond)
		t.Cleanup(keep.Stop)
		req := f.request(config.FinalizeMerge)
		req.KeepAwake = keep

		res := runFinalizeCloseout(t.Context(), req, synced, "", &recordingFinalizeLog{})

		require.NoError(t, res.incomplete)
		assert.Equal(t, int32(1), probe.acquires.Load(),
			"an expiry during the wait would release the hold and reacquire it afterwards")
	})

	t.Run("merge queued but not merged is incomplete", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		t.Setenv("GH_MERGE", "queue")

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizeMerge), synced, "", &recordingFinalizeLog{})

		require.Error(t, res.incomplete)
		assert.Equal(t, "gh pr merge left the pull request OPEN; a merge queue or auto-merge may still merge it",
			res.incomplete.Error())
		assert.True(t, res.prOpened)
		assert.False(t, res.merged)
		assert.Equal(t, "finalize incomplete", res.statusNote())
	})

	t.Run("blocked sync opens no pull request", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		blocked := processor.FinalizeOutcome{Status: processor.FinalizeBlocked, Reason: "conflict needs a product decision"}

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizeMerge), blocked, "", &recordingFinalizeLog{})

		require.Error(t, res.incomplete)
		assert.Equal(t, "base sync blocked: conflict needs a product decision", res.incomplete.Error())
		assert.Empty(t, f.ghCalls(t))
		assert.False(t, res.prOpened)
		cmd := exec.Command("git", "rev-parse", "--verify", "refs/heads/feature")
		cmd.Dir = f.remote
		require.Error(t, cmd.Run(), "a blocked sync must not push the branch")
	})

	t.Run("a sync that did not run opens no pull request", func(t *testing.T) {
		f := setupFinalizePRFixture(t)

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizePR),
			processor.FinalizeOutcome{Status: processor.FinalizeSkipped}, "", &recordingFinalizeLog{})

		require.EqualError(t, res.incomplete, "base sync did not run")
		assert.Empty(t, f.ghCalls(t))
	})

	t.Run("sync mode stops after the base sync", func(t *testing.T) {
		f := setupFinalizePRFixture(t)

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizeSync), synced, "", &recordingFinalizeLog{})

		require.NoError(t, res.incomplete)
		assert.Equal(t, "synced", res.statusNote())
		assert.Empty(t, f.ghCalls(t))
	})

	t.Run("review-only modes never open a pull request", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		req := f.request(config.FinalizeMerge)
		req.Mode = processor.ModeReview

		res := runFinalizeCloseout(t.Context(), req, synced, "", &recordingFinalizeLog{})

		require.NoError(t, res.incomplete)
		assert.Equal(t, config.FinalizeSync, res.mode)
		assert.Empty(t, f.ghCalls(t))
	})

	t.Run("finalize off does nothing", func(t *testing.T) {
		f := setupFinalizePRFixture(t)

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizeNone),
			processor.FinalizeOutcome{Status: processor.FinalizeSkipped}, "", &recordingFinalizeLog{})

		require.NoError(t, res.incomplete)
		assert.Empty(t, res.statusNote())
		assert.Empty(t, f.ghCalls(t))
	})

	t.Run("missing gh is incomplete", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		t.Setenv("PATH", t.TempDir())

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizePR), synced, "", &recordingFinalizeLog{})

		require.Error(t, res.incomplete)
		assert.Contains(t, res.incomplete.Error(), "finalize = pr requires GitHub CLI (gh) in PATH")
		assert.False(t, res.prOpened)
	})

	t.Run("push rejection is incomplete", func(t *testing.T) {
		f := setupFinalizePRFixture(t)
		t.Setenv("PR_TEST_REMOTE", filepath.Join(t.TempDir(), "missing.git"))

		res := runFinalizeCloseout(t.Context(), f.request(config.FinalizePR), synced, "", &recordingFinalizeLog{})

		require.Error(t, res.incomplete)
		assert.Contains(t, res.incomplete.Error(), "open pull request: push PR branch")
		assert.False(t, res.prOpened)
	})
}

func TestOpenFinalizePRStops(t *testing.T) {
	synced := processor.FinalizeOutcome{Status: processor.FinalizeMerged, Base: "origin/master"}
	tests := []struct {
		name string
		mode string
		// setup prepares the fixture and returns the context runFinalizeCloseout runs under
		setup        func(t *testing.T, f finalizePRFixture) context.Context
		wantErr      string
		wantCalls    []string // prefixes of the gh calls, in order
		wantPROpened bool
	}{
		{name: "detached HEAD", mode: config.FinalizePR,
			setup: func(t *testing.T, f finalizePRFixture) context.Context {
				runGit(t, f.dir, "checkout", "--detach")
				return t.Context()
			},
			wantErr: "the plan checkout is on a detached HEAD"},
		{name: "checkout on the base branch", mode: config.FinalizeMerge,
			setup: func(t *testing.T, f finalizePRFixture) context.Context {
				runGit(t, f.dir, "checkout", "master")
				return t.Context()
			},
			wantErr: `plan branch "master" is the base branch`},
		{name: "merge without a PR URL", mode: config.FinalizeMerge,
			setup: func(t *testing.T, _ finalizePRFixture) context.Context {
				t.Setenv("GH_PR_URL", "none")
				return t.Context()
			},
			wantErr:   "gh printed no pull request URL, so the PR was not merged",
			wantCalls: []string{"repo view", "pr create"}, wantPROpened: true},
		{name: "canceled while waiting for checks", mode: config.FinalizeMerge,
			setup: func(t *testing.T, _ finalizePRFixture) context.Context {
				t.Setenv("GH_CHECKS", "hang")
				ctx, cancel := context.WithCancel(t.Context())
				t.Cleanup(cancel)
				// the stub records the checks call before it hangs
				cancelWhenPathExists(cancel, os.Getenv("GH_CHECKS_COUNT"))
				return ctx
			},
			wantErr:   "wait for PR checks: context canceled",
			wantCalls: []string{"repo view", "pr create", "pr checks"}, wantPROpened: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := setupFinalizePRFixture(t)
			ctx := tc.setup(t, f)
			log := &recordingFinalizeLog{}

			start := time.Now()
			res := runFinalizeCloseout(ctx, f.request(tc.mode), synced, "", log)

			require.EqualError(t, res.incomplete, tc.wantErr)
			assert.Less(t, time.Since(start), 4*time.Second, "a stop must not wait out a hanging gh call")
			assert.Equal(t, tc.wantPROpened, res.prOpened)
			assert.False(t, res.merged)
			calls := f.ghCalls(t)
			require.Len(t, calls, len(tc.wantCalls), "gh calls: %q", calls)
			for i, prefix := range tc.wantCalls {
				assert.True(t, strings.HasPrefix(calls[i], prefix), "gh call %d = %q, want prefix %q", i, calls[i], prefix)
			}
			assert.Equal(t, []string{"finalize incomplete: " + tc.wantErr}, log.warns)
		})
	}
}

// finalizeFakeClaude answers each session by its prompt: FINALIZE_DONE for the finalize prompt,
// ALL_TASKS_DONE for the task prompt, and REVIEW_DONE for every review prompt. The session kind
// is appended to the file named by the %SESSIONS% placeholder.
const finalizeFakeClaude = `#!/bin/sh
prompt=$(cat)
case "$prompt" in
*FINALIZE-PROMPT*) kind=finalize; signal='<<<RALPHEX:FINALIZE_DONE>>>' ;;
*TASK-PROMPT*) kind=task; signal='<<<RALPHEX:ALL_TASKS_DONE>>>' ;;
*) kind=review; signal='<<<RALPHEX:REVIEW_DONE>>>' ;;
esac
printf '%s\n' "$kind" >> '%SESSIONS%'
printf '{"type":"content_block_delta","delta":{"type":"text_delta","text":"%s"}}\n' "$signal"
printf '%s\n' '{"type":"result","result":""}'
`

// finalizePlanRun is a completed full-mode run of a finished plan with finalize enabled.
type finalizePlanRun struct {
	f          finalizePRFixture
	preHead    string // feature HEAD before the run
	originHead string // origin's master, ahead of the local master
	output     string // captured stdout
	sessions   []string
	notified   string // completion notification JSON the custom notify script received
}

// runFinalizePlan executes a finished plan through executePlan on a feature branch whose origin
// master moved ahead of the local master with an unrelated three-line file.
func runFinalizePlan(t *testing.T, finalize string) finalizePlanRun {
	t.Helper()
	return runFinalizePlanIn(t, finalize, false)
}

// runFinalizePlanIn is runFinalizePlan with worktree selecting a single-plan --worktree run, which
// cuts the "finalize" branch from the feature HEAD.
func runFinalizePlanIn(t *testing.T, finalize string, worktree bool) finalizePlanRun {
	t.Helper()
	return runFinalizePlanWithReport(t, finalize, worktree, "", "")
}

// runFinalizePlanWithReport also enables the report phase when a prompt is supplied.
func runFinalizePlanWithReport(t *testing.T, finalize string, worktree bool, reportPrompt, report string) finalizePlanRun {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir reads USERPROFILE on windows
	f := setupFinalizeFixture(t, map[string]string{
		"docs/plans/finalize.md": "# Finalize\n\n### Task 1: Done\n- [x] complete\n",
	})
	originHead := f.advanceOriginBase(t, "base.txt", "one\ntwo\nthree\n")
	preHead := strings.TrimSpace(gitOutput(t, f.dir, "rev-parse", "HEAD"))
	t.Chdir(f.dir)
	sessionsLog := filepath.Join(t.TempDir(), "sessions")
	fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
	script := strings.ReplaceAll(finalizeFakeClaude, "%SESSIONS%", sessionsLog)
	if reportPrompt != "" {
		script = strings.ReplaceAll(withFinalizeReport(t, script, reportPrompt, report), "%SESSIONS%", sessionsLog)
	}
	writeExecutable(t, fakeClaude, script)
	notifiedFile := filepath.Join(t.TempDir(), "notified.json")
	notifyScript := filepath.Join(t.TempDir(), "notify.sh")
	writeExecutable(t, notifyScript, "#!/bin/sh\ncat > '"+notifiedFile+"'\n")
	notifySvc, err := notify.New(notify.Params{
		Channels: []string{"custom"}, CustomScript: notifyScript, OnComplete: true, TimeoutMs: 10000,
	}, stderrLog{})
	require.NoError(t, err)

	req := executePlanRequest{
		PlanFile: filepath.Join(f.dir, "docs", "plans", "finalize.md"), Mode: processor.ModeFull, GitSvc: f.svc,
		Config: &config.Config{
			ClaudeCommand: fakeClaude, Finalize: finalize, MovePlanOnCompletion: true, WorktreeEnabled: worktree,
			FinalizeMergeMethod: "squash", FinalizeChecksTimeout: time.Minute,
			TaskPrompt: "TASK-PROMPT", ReviewFirstPrompt: "REVIEW-PROMPT", ReviewSecondPrompt: "REVIEW-PROMPT",
			FinalizePrompt: "FINALIZE-PROMPT", ReportEnabled: reportPrompt != "", ReportPrompt: reportPrompt,
		},
		Colors: testColors(), BaseRef: "master", Outcome: &planExecutionOutcome{}, NotifySvc: notifySvc,
	}
	var runErr error
	output := captureStdout(t, func() {
		if worktree {
			req.WtCleanup = &cleanupHolder{}
			runErr = runWithWorktree(t.Context(), opts{MaxIterations: 1, NoColor: true}, req)
			return
		}
		runErr = executePlan(t.Context(), opts{MaxIterations: 1, NoColor: true}, req)
	})
	require.NoError(t, runErr, output)
	sessions, err := os.ReadFile(sessionsLog) //nolint:gosec // test-owned temporary path
	require.NoError(t, err)
	notified, err := os.ReadFile(notifiedFile) //nolint:gosec // test-owned temporary path
	require.NoError(t, err)
	return finalizePlanRun{f: f, preHead: preHead, originHead: originHead, output: output,
		sessions: strings.Fields(string(sessions)), notified: string(notified)}
}

// assertFinalizeMergeBelowArchive checks that the branch tip is the plan-archive commit and that
// its parent is the finalize merge of origin/master into the pre-run feature HEAD.
func assertFinalizeMergeBelowArchive(t *testing.T, run finalizePlanRun) {
	t.Helper()
	dir := run.f.dir
	assert.Equal(t, "feature", currentGitBranch(t, dir))
	assert.Equal(t, "move completed plan: finalize.md",
		strings.TrimSpace(gitOutput(t, dir, "log", "-1", "--format=%s", "HEAD")))
	mergeCommit := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "HEAD^"))
	assert.Equal(t, []string{mergeCommit, run.preHead, run.originHead},
		strings.Fields(gitOutput(t, dir, "rev-list", "--parents", "-n", "1", mergeCommit)),
		"finalize must merge origin/master into the pre-merge HEAD")
	assert.Equal(t, "one\ntwo\nthree\n", gitOutput(t, dir, "show", "HEAD:base.txt"))
	assert.NotEqual(t, run.originHead, strings.TrimSpace(gitOutput(t, dir, "rev-parse", "master")),
		"the local base branch is never touched")
	assert.Equal(t, 1, strings.Count(strings.Join(run.sessions, " "), "finalize"),
		"one finalize validation session, got %q", run.sessions)
	// measured against origin/master: only feature.txt, not base.txt the sync merged in
	assert.Contains(t, run.output, "(1 files, +1/-0 lines)")
	assert.Contains(t, run.output, "\n  finalize: merged origin/master\n")
	assert.NotContains(t, run.output, "finalize incomplete")
}

func TestExecutePlanFinalize(t *testing.T) {
	t.Run("sync merges the moved origin base and keeps it out of the stats", func(t *testing.T) {
		run := runFinalizePlan(t, config.FinalizeSync)

		assertFinalizeMergeBelowArchive(t, run)
		assert.Empty(t, run.f.ghCalls(t), "finalize = sync opens no pull request")
		cmd := exec.Command("git", "rev-parse", "--verify", "refs/heads/feature")
		cmd.Dir = run.f.remote
		require.Error(t, cmd.Run(), "finalize = sync must not push the branch")
	})

	t.Run("pr pushes the archived plan and measures the body against origin", func(t *testing.T) {
		run := runFinalizePlan(t, config.FinalizePR)

		assertFinalizeMergeBelowArchive(t, run)
		head := strings.TrimSpace(gitOutput(t, run.f.dir, "rev-parse", "HEAD"))
		assert.Equal(t, head, strings.TrimSpace(gitOutput(t, run.f.remote, "rev-parse", "refs/heads/feature")),
			"the pushed head must include the plan-archive commit")
		runGit(t, run.f.remote, "cat-file", "-e", head+":docs/plans/completed/finalize.md")
		calls := run.f.ghCalls(t)
		require.Len(t, calls, 2)
		assert.Contains(t, calls[1], "pr create --repo acme/repo --base master --head feature")
		assert.Contains(t, run.output, "\n  PR: https://github.com/acme/repo/pull/7\n")
		assert.Contains(t, run.notified, `"finalize":"merged origin/master; PR opened"`)
		assert.Contains(t, run.notified, `"pr_url":"https://github.com/acme/repo/pull/7"`)

		fromOrigin, err := run.f.svc.BranchDiffStats("origin/master", "feature")
		require.NoError(t, err)
		fromLocal, err := run.f.svc.BranchDiffStats("master", "feature")
		require.NoError(t, err)
		require.NotEqual(t, fromOrigin, fromLocal)
		assert.Contains(t, run.f.prBody(t), fmt.Sprintf("- Files changed: %d\n- Additions: %d\n- Deletions: %d",
			fromOrigin.Files, fromOrigin.Additions, fromOrigin.Deletions))
	})

	t.Run("merge waits for the checks and merges the pushed head", func(t *testing.T) {
		run := runFinalizePlan(t, config.FinalizeMerge)

		assertFinalizeMergeBelowArchive(t, run)
		head := strings.TrimSpace(gitOutput(t, run.f.dir, "rev-parse", "HEAD"))
		calls := run.f.ghCalls(t)
		require.Len(t, calls, 5, "gh calls: %q", calls)
		assert.True(t, strings.HasPrefix(calls[2], "pr checks https://github.com/acme/repo/pull/7 --watch"), calls[2])
		assert.Equal(t, "pr merge https://github.com/acme/repo/pull/7 --squash --match-head-commit "+head, calls[3])
		assert.Contains(t, run.output, "PR merged")
	})

	t.Run("worktree run syncs and pushes the worktree branch", func(t *testing.T) {
		run := runFinalizePlanIn(t, config.FinalizePR, true)
		dir := run.f.dir

		tip := strings.TrimSpace(gitOutput(t, dir, "rev-parse", "refs/heads/finalize"))
		assert.Equal(t, []string{tip, run.preHead, run.originHead},
			strings.Fields(gitOutput(t, dir, "rev-list", "--parents", "-n", "1", tip)),
			"the sync merges origin/master into the worktree branch")
		assert.Equal(t, tip, strings.TrimSpace(gitOutput(t, run.f.remote, "rev-parse", "refs/heads/finalize")),
			"the PR head is the worktree branch tip, pushed before the worktree is removed")
		assert.Equal(t, "feature", currentGitBranch(t, dir))
		cmd := exec.Command("git", "merge-base", "--is-ancestor", run.originHead, "feature")
		cmd.Dir = dir
		require.Error(t, cmd.Run(), "the sync must not merge into the source checkout")
		assert.NoDirExists(t, filepath.Join(dir, ".loopai", "worktrees", "finalize"))
		calls := run.f.ghCalls(t)
		require.Len(t, calls, 2, "gh calls: %q", calls)
		assert.Contains(t, calls[1], "pr create --repo acme/repo --base master --head finalize")
		assert.Equal(t, 1, strings.Count(strings.Join(run.sessions, " "), "finalize"))
		assert.NotContains(t, run.output, "finalize incomplete")
	})
}

func TestGHFailureDetail(t *testing.T) {
	assert.Equal(t, "exit status 1", ghFailureDetail(" \n", errors.New("exit status 1")))
	assert.Equal(t, "a b; c", ghFailureDetail("a\tb\n\n c \n", nil))
	many := strings.Repeat("line\n", 10) + "last"
	assert.Equal(t, "line; line; line; line; line; last", ghFailureDetail(many, nil))
	long := ghFailureDetail(strings.Repeat("x", ghFailureDetailLimit+50), nil)
	assert.Len(t, []rune(long), ghFailureDetailLimit+1)
	assert.True(t, strings.HasPrefix(long, "…"))
}

// sectionRecordingLogger is a concurrency-safe LogDecorator target: it forwards every call and
// records section labels, since executor output can reach the logger from several goroutines.
type sectionRecordingLogger struct {
	processor.Logger
	mu       sync.Mutex
	sections []string
}

func (l *sectionRecordingLogger) PrintSection(section status.Section) {
	l.Logger.PrintSection(section)
	l.mu.Lock()
	l.sections = append(l.sections, section.Label)
	l.mu.Unlock()
}

func (l *sectionRecordingLogger) labels() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.sections)
}

func TestBuildRunnerLoggerAppliesDecoratorBelowSectionTimer(t *testing.T) {
	inner := &runnerLoggerRecorder{}
	var decorated *sectionRecordingLogger
	out, timer := buildRunnerLogger(nil, nil, nil, inner, func(l processor.Logger) processor.Logger {
		decorated = &sectionRecordingLogger{Logger: l}
		return decorated
	})

	out.PrintSection(status.NewTaskIterationSection(1))
	timer.FinishRun()

	require.NotNil(t, decorated)
	assert.Equal(t, []string{"task iteration 1"}, decorated.labels())
	assert.Same(t, timer, out, "the decorator sits below the timer, not above it")
	require.Len(t, inner.calls, 3)
	assert.Equal(t, "section: task iteration 1", inner.calls[0], "the decorator forwards to the inner logger")
	assert.Regexp(t, `^print: task iteration 1 took .+$`, inner.calls[1],
		"section timing lines pass through the decorator to the inner logger")
}

func TestExecutePlanNonInteractiveRoutesOutputAndHooks(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	dir := setupTestRepo(t)
	t.Chdir(dir)
	planPath := filepath.Join(dir, "docs", "plans", "acp.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(planPath), 0o750))
	require.NoError(t, os.WriteFile(planPath, []byte("# ACP\n\n### Task 1: Done\n- [x] complete\n"), 0o600))
	fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
	writeExecutable(t, fakeClaude, `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"content_block_delta","delta":{"type":"text_delta","text":"<<<RALPHEX:REVIEW_DONE>>>"}}'
printf '%s\n' '{"type":"result","result":"","total_cost_usd":0.25,"usage":{"input_tokens":12,"output_tokens":3}}'
`)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)

	var out bytes.Buffer
	var decorated *sectionRecordingLogger
	var usageMu sync.Mutex
	var usages []processor.SessionUsage
	var phasesMu sync.Mutex
	var phases []status.Phase
	outcome := &planExecutionOutcome{}
	stdout := captureStdout(t, func() {
		err = executePlan(t.Context(), opts{Review: true, MaxIterations: 1, NoColor: true}, executePlanRequest{
			PlanFile: planPath, Mode: processor.ModeReview, GitSvc: gitSvc,
			Config: &config.Config{ClaudeCommand: fakeClaude, ReportEnabled: true, Orca: true},
			Colors: testColors(), BaseRef: "master", Outcome: outcome,
			Out: &out, NonInteractive: true,
			LogDecorator: func(l processor.Logger) processor.Logger {
				decorated = &sectionRecordingLogger{Logger: l}
				return decorated
			},
			PhaseObserver: func(_, cur status.Phase) {
				phasesMu.Lock()
				phases = append(phases, cur)
				phasesMu.Unlock()
			},
			UsageHandler: func(u processor.SessionUsage) {
				usageMu.Lock()
				usages = append(usages, u)
				usageMu.Unlock()
			},
		})
	})
	require.NoError(t, err)

	assert.Empty(t, stdout, "a non-interactive run must not write to stdout")
	assert.Contains(t, out.String(), "starting loopai loop")
	assert.Contains(t, out.String(), "completed in")
	assert.Contains(t, out.String(), "REVIEW_DONE", "the progress logger's console copy goes to Out")
	require.NotNil(t, decorated)
	assert.True(t, slices.ContainsFunc(decorated.labels(), func(label string) bool {
		return strings.Contains(label, "review")
	}), "the decorator receives review sections: %v", decorated.labels())
	phasesMu.Lock()
	assert.Contains(t, phases, status.PhaseReview)
	phasesMu.Unlock()
	assert.True(t, outcome.succeeded)
	require.NoError(t, outcome.failure)
	assert.Contains(t, outcome.report, "| internal review |", "the outcome carries the completion report")
	usageMu.Lock()
	defer usageMu.Unlock()
	require.NotEmpty(t, usages, "every session's usage reaches the request's handler")
	assert.Equal(t, "claude", usages[0].Provider)
	assert.Equal(t, status.PhaseReview, usages[0].Phase)
	assert.Equal(t, int64(12), usages[0].Usage.InputTokens)
	assert.Equal(t, int64(3), usages[0].Usage.OutputTokens)
	require.NotNil(t, usages[0].Usage.CostUSD)
	assert.InDelta(t, 0.25, *usages[0].Usage.CostUSD, 1e-9)
}

// TestStartRunReportersNonInteractive enables both reporters the way a cmux terminal and orca
// config would, and checks that only NonInteractive keeps them off.
func TestStartRunReportersNonInteractive(t *testing.T) {
	binDir := t.TempDir()
	writeExecutable(t, filepath.Join(binDir, "cmux"), "#!/bin/sh\nexit 0\n")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CMUX_WORKSPACE_ID", "ws-1")
	original := newOrcaReporter
	t.Cleanup(func() { newOrcaReporter = original })
	orcaCalls := 0
	newOrcaReporter = func(bool, string, string) *orca.Reporter {
		orcaCalls++
		return nil
	}
	dir := setupTestRepo(t)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	req := executePlanRequest{PlanFile: filepath.Join(dir, "plan.md"), Mode: processor.ModeFull, GitSvc: gitSvc,
		Config: &config.Config{Orca: true}, NonInteractive: true}

	rep, titles := startRunReporters(opts{}, req)
	assert.Nil(t, rep, "no cmux reporter")
	assert.Nil(t, titles, "no orca reporter")
	assert.Zero(t, orcaCalls, "the orca reporter is never constructed")

	req.NonInteractive = false
	rep, _ = startRunReporters(opts{}, req)
	assert.NotNil(t, rep, "an interactive run in the same environment builds a cmux reporter")
	assert.Equal(t, 1, orcaCalls, "an interactive run in the same environment builds an orca reporter")
}

func TestExecutePlanRecordsFailureInOutcome(t *testing.T) {
	dir := setupTestRepo(t)
	t.Chdir(dir)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	outcome := &planExecutionOutcome{}
	var out bytes.Buffer

	err = executePlan(t.Context(), opts{TasksOnly: true, NoColor: true}, executePlanRequest{
		PlanFile: filepath.Join(dir, "docs", "plans", "missing.md"), Mode: processor.ModeTasksOnly,
		GitSvc: gitSvc, Config: &config.Config{}, Colors: testColors(), BaseRef: "master",
		Outcome: outcome, Out: &out, NonInteractive: true,
	})

	require.Error(t, err)
	assert.False(t, outcome.succeeded)
	require.Error(t, outcome.failure)
	assert.Equal(t, err.Error(), outcome.failure.Error())
}

func TestInstallBreakSignalSkipsNonInteractive(t *testing.T) {
	// a nil runner panics as soon as either half is installed, so this fails wherever the
	// platform supports the break signal and the non-interactive guard is lost
	assert.NotPanics(t, func() { installBreakSignal(nil, executePlanRequest{NonInteractive: true}, nil) })
}

func TestRecordPlanFailure(t *testing.T) {
	first, second := errors.New("first"), errors.New("second")
	outcome := &planExecutionOutcome{}

	recordPlanFailure(nil, first)
	recordPlanFailure(outcome, nil)
	require.NoError(t, outcome.failure)
	recordPlanFailure(outcome, first)
	recordPlanFailure(outcome, second)
	assert.Same(t, first, outcome.failure, "the first reason wins, so a recorded abort is never replaced")
}

func TestSelectAndExecutePlanNonInteractiveRequiresPlan(t *testing.T) {
	dir := setupTestRepo(t)
	t.Chdir(dir)
	plansDir := filepath.Join(dir, "docs", "plans")
	require.NoError(t, os.MkdirAll(plansDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(plansDir, "candidate.md"), []byte("# Plan\n"), 0o600))
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	selector := plan.NewSelector(plansDir, testColors())
	selector.SetInputWait(func(func() bool) bool {
		t.Error("a non-interactive run must not reach interactive plan selection")
		return false
	})

	for _, o := range []opts{{}, {TasksOnly: true}} {
		err = selectAndExecutePlan(t.Context(), o, executePlanRequest{
			Mode: determineMode(o), GitSvc: gitSvc, Config: &config.Config{PlansDir: plansDir},
			Colors: testColors(), NonInteractive: true,
		}, selector)
		require.ErrorIs(t, err, errNonInteractivePlanRequired)
	}
}

func TestSelectAndExecutePlanNonInteractiveSkipsAutoPlanMode(t *testing.T) {
	dir := setupTestRepo(t)
	t.Chdir(dir)
	gitSvc, err := git.NewService(dir, noopLogger())
	require.NoError(t, err)
	missing := filepath.Join(dir, "docs", "plans", "missing.md")

	err = selectAndExecutePlan(t.Context(), opts{PlanFile: missing}, executePlanRequest{
		Mode: processor.ModeFull, GitSvc: gitSvc, Config: &config.Config{}, Colors: testColors(),
		DefaultBranch: "master", NonInteractive: true,
	}, plan.NewSelector(filepath.Join(dir, "docs", "plans"), testColors()))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "select plan: plan file not found")
}

func TestEnsureRepoHasCommitsNonInteractive(t *testing.T) {
	t.Run("empty repository fails without prompting", func(t *testing.T) {
		dir := initEmptyRepo(t)
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		err = ensureRepoHasCommits(t.Context(), gitSvc, nil, nil, nil)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "repository has no commits")
		assert.Contains(t, err.Error(), "create an initial commit first")
		head, headErr := exec.Command("git", "-C", dir, "rev-parse", "--verify", "HEAD").CombinedOutput()
		require.Error(t, headErr, "no commit may be created: %s", head)
	})

	t.Run("repository with commits passes", func(t *testing.T) {
		dir := setupTestRepo(t)
		gitSvc, err := git.NewService(dir, noopLogger())
		require.NoError(t, err)

		require.NoError(t, ensureRepoHasCommits(t.Context(), gitSvc, nil, nil, nil))
	})
}

func TestPrepareNonInteractiveRequest(t *testing.T) {
	fakeClaude := filepath.Join(t.TempDir(), "fake-claude")
	writeExecutable(t, fakeClaude, `#!/bin/sh
cat >/dev/null
printf '%s\n' '{"type":"content_block_delta","delta":{"type":"text_delta","text":"<<<RALPHEX:ALL_TASKS_DONE>>>"}}'
printf '%s\n' '{"type":"result","result":""}'
`)

	t.Run("rejects modes other than full and tasks-only", func(t *testing.T) {
		for _, o := range []opts{{Review: true, PlanFile: "p.md"}, {ExternalOnly: true, PlanFile: "p.md"}, {PlanDescription: "x"}} {
			_, _, _, err := prepareNonInteractiveRequest(t.Context(), o, &config.Config{Colors: testColorConfig()}, io.Discard)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "non-interactive execution supports full and tasks-only modes")
		}
	})

	t.Run("requires a plan file", func(t *testing.T) {
		_, _, _, err := prepareNonInteractiveRequest(t.Context(), opts{}, &config.Config{Colors: testColorConfig()}, io.Discard)
		require.ErrorIs(t, err, errNonInteractivePlanRequired)
	})

	t.Run("empty repository fails instead of prompting", func(t *testing.T) {
		dir := initEmptyRepo(t)
		t.Chdir(dir)
		var out bytes.Buffer

		_, _, _, err := prepareNonInteractiveRequest(t.Context(), opts{TasksOnly: true, PlanFile: "plan.md"},
			&config.Config{ClaudeCommand: fakeClaude, Colors: testColorConfig()}, &out)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "repository has no commits")
	})

	t.Run("builds and executes a request without touching stdout", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("USERPROFILE", t.TempDir())
		dir := setupTestRepo(t)
		t.Chdir(dir)
		planPath := filepath.Join(dir, "docs", "plans", "headless.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planPath), 0o750))
		require.NoError(t, os.WriteFile(planPath, []byte("# Headless\n\n### Task 1: Done\n- [x] complete\n"), 0o600))
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-m", "add plan")
		cfg := &config.Config{ClaudeCommand: fakeClaude, PlansDir: filepath.Join(dir, "docs", "plans"), Colors: testColorConfig()}
		o := opts{TasksOnly: true, PlanFile: planPath, MaxIterations: 1, NoColor: true}
		var out bytes.Buffer
		var succeeded bool

		stdout := captureStdout(t, func() {
			req, selector, release, err := prepareNonInteractiveRequest(t.Context(), o, cfg, &out)
			require.NoError(t, err)
			assert.True(t, req.NonInteractive)
			assert.Same(t, &out, req.Out)
			require.NotNil(t, req.Outcome)
			assert.Equal(t, "master", req.DefaultBranch)
			require.NoError(t, selectAndExecutePlan(t.Context(), o, req, selector))
			require.NoError(t, release())
			succeeded = req.Outcome.succeeded
		})

		assert.True(t, succeeded)
		assert.Empty(t, stdout, "only the explicit writer may receive human-readable output")
		assert.Contains(t, out.String(), "starting loopai loop")
		assert.Contains(t, out.String(), "completed in")
		branch, err := exec.Command("git", "-C", dir, "branch", "--show-current").Output()
		require.NoError(t, err)
		assert.Equal(t, "headless", strings.TrimSpace(string(branch)), "the plan branch is created in place")
	})
}
