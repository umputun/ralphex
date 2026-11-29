// Package main provides loopai - autonomous plan execution with Claude Code.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/fatih/color"
	"github.com/jessevdk/go-flags"

	"github.com/umputun/ralphex/pkg/awake"
	"github.com/umputun/ralphex/pkg/claudeswap"
	"github.com/umputun/ralphex/pkg/cmux"
	"github.com/umputun/ralphex/pkg/config"
	"github.com/umputun/ralphex/pkg/git"
	"github.com/umputun/ralphex/pkg/input"
	"github.com/umputun/ralphex/pkg/limits"
	"github.com/umputun/ralphex/pkg/notify"
	"github.com/umputun/ralphex/pkg/orca"
	"github.com/umputun/ralphex/pkg/plan"
	"github.com/umputun/ralphex/pkg/processor"
	"github.com/umputun/ralphex/pkg/progress"
	"github.com/umputun/ralphex/pkg/status"
	"github.com/umputun/ralphex/pkg/web"
)

// opts holds all command-line options.
type opts struct {
	MaxIterations           int           `short:"m" long:"max-iterations" description:"maximum task iterations (default: 50)"`
	MaxExternalIterations   int           `long:"max-external-iterations" default:"0" description:"override external review iteration limit (0 = auto)"`
	ReviewPatience          int           `long:"review-patience" default:"0" description:"terminate external review after N unchanged rounds (0 = disabled)"`
	PlanModel               string        `long:"plan-model" description:"model for plan creation as provider[:model[:effort]] (falls back to --task-model)"`
	TaskModel               string        `long:"task-model" description:"model for task execution as provider[:model[:effort]] (e.g., claude:opus:high, codex:gpt-6.2-astra, codex::medium)"`
	ReviewModel             string        `long:"review-model" description:"model for review phases as provider[:model[:effort]] (falls back to --task-model)"`
	ClaudeCommand           string        `long:"claude-command" description:"override claude-compatible command for this run"`
	ClaudeArgs              string        `long:"claude-args" description:"override claude-compatible command args for this run"`
	CodexArgs               string        `long:"codex-args" description:"extra arguments appended to every codex invocation (additive; explicit -c values override loopai's)"`
	ExternalReviewTool      string        `long:"external-review-tool" hidden:"true" description:"removed; use --external-reviewers"`
	ExternalReviewModel     string        `long:"external-review-model" hidden:"true" description:"removed; use --external-reviewers"`
	ExternalReviewers       string        `long:"external-reviewers" description:"ordered external reviewers as provider[:model[:effort]],..."`
	CustomReviewScript      string        `long:"custom-review-script" description:"override custom external review script for this run"`
	Review                  bool          `short:"r" long:"review" description:"skip task execution, run full review pipeline"`
	ExternalOnly            bool          `short:"e" long:"external-only" description:"skip tasks and first review; run external review, conditional post-review, and finalize"`
	CodexOnly               bool          `long:"codex-only" hidden:"true" description:"removed; use --external-only"`
	TasksOnly               bool          `short:"t" long:"tasks-only" description:"run only task phase, skip all reviews"`
	BaseRef                 string        `short:"b" long:"base-ref" description:"override the base for review diffs; a branch name also becomes the base for non-worktree branch creation and the base finalize merges from origin (branch name or commit hash)"`
	Wait                    time.Duration `long:"wait" description:"wait duration on rate limit before retry (default: 10m; 0 disables retries)"`
	SessionTimeout          time.Duration `long:"session-timeout" description:"per-session timeout (e.g. 30m, 1h); external codex/custom review excluded unless a task or review phase runs codex"`
	IdleTimeout             time.Duration `long:"idle-timeout" description:"kill claude/codex executor session after no output for this duration (e.g. 5m, 10m)"`
	Finalize                string        `long:"finalize" choice:"none" choice:"sync" choice:"pr" choice:"merge" description:"close out the plan branch after a successful run: sync = merge origin/<base> and validate, pr = sync and open a pull request, merge = pr and merge it after its checks pass"`
	SkipFinalize            bool          `long:"skip-finalize" description:"skip finalize for this run, overriding --finalize and the finalize config key"`
	ReviewCadence           string        `long:"review-cadence" choice:"end" choice:"task" description:"when external review runs in full mode: end = once after the task phase, task = also after every completed task"`
	PreserveAnthropicAPIKey bool          `long:"preserve-anthropic-api-key" description:"pass ANTHROPIC_API_KEY through to claude (for users authenticating Claude Code via API key rather than OAuth/keychain)"`
	NoClaudeSwap            bool          `long:"no-claude-swap" description:"disable automatic claude-swap account rotation for this run"`
	Codex                   bool          `long:"codex" hidden:"true" description:"removed; set the provider in --task-model"`
	PassClaudeMd            bool          `long:"pass-claude-md" description:"pass project CLAUDE.md to codex via project_doc_fallback_filenames; user-level ~/.claude/CLAUDE.md is NOT auto-passed but a one-time setup hint is shown (requires codex as the task or review provider)"`
	Worktree                bool          `long:"worktree" description:"run in isolated git worktree"`
	Commit                  bool          `short:"c" long:"commit" description:"auto-commit the dirty source checkout before creating the worktree (requires --worktree)"`
	Branch                  string        `long:"branch" description:"override branch name for worktree/branch creation (default: derived from plan filename)"`
	PlanDescription         string        `long:"plan" description:"create plan interactively (enter plan description)"`
	GenAgents               bool          `long:"gen-agents" description:"generate project-specific review agents into .loopai/agents/ and exit"`
	Debug                   bool          `short:"d" long:"debug" description:"enable debug logging"`
	NoColor                 bool          `long:"no-color" description:"disable color output"`
	Orca                    bool          `long:"orca" env:"LOOPAI_ORCA" description:"emit terminal title status for orca"`
	T3                      bool          `long:"t3" hidden:"true" description:"removed; use loopai --detach --t3-thread <thread-id> or the loopai-t3 skill"`
	NoT3                    bool          `long:"no-t3" hidden:"true" description:"removed; omit it"`
	T3ProgressThread        string        `long:"t3-progress-thread" hidden:"true" description:"removed; use loopai --detach --t3-thread <thread-id>"`
	T3Launch                string        `long:"t3-launch" optional:"true" optional-value:"auto" hidden:"true" description:"removed; use the loopai-t3 skill"`
	Version                 bool          `short:"v" long:"version" description:"print version and exit"`
	SkillContract           bool          `long:"skill-contract" description:"print the skill contract number and exit"`
	Serve                   bool          `short:"s" long:"serve" description:"start web dashboard for real-time streaming"`
	Port                    int           `short:"p" long:"port" default:"8080" description:"web dashboard port"`
	Host                    string        `long:"host" default:"127.0.0.1" env:"LOOPAI_WEB_HOST" description:"web dashboard listen address"`
	Watch                   []string      `short:"w" long:"watch" description:"directories to watch for progress files (repeatable)"`
	Init                    bool          `long:"init" description:"initialize local .loopai/ config directory in current project"`
	Reset                   bool          `long:"reset" description:"interactively reset global config to embedded defaults"`
	Clear                   bool          `long:"clear" description:"remove loopai cmux status pill"`
	CmuxWorkspace           string        `long:"cmux-workspace" optional:"true" optional-value:"always" choice:"always" choice:"auto" description:"relaunch in a new cmux workspace: bare/always = unconditionally, auto = only when the current workspace already runs loopai"`
	Merge                   string        `long:"merge" optional:"true" optional-value:"" value-name:"base" description:"merge feature branch into base branch; positional argument names the feature (branch or plan), default current branch"`
	PR                      string        `long:"pr" optional:"true" optional-value:"" value-name:"base" description:"push feature branch and create a GitHub pull request; positional argument names the feature (branch or plan), default current branch"`
	Report                  bool          `long:"report" description:"print the completion report for a plan or branch; positional argument names the feature (branch or plan), default current branch"`
	DumpDefaults            string        `long:"dump-defaults" description:"extract raw embedded defaults to specified directory"`
	ConfigDir               string        `long:"config-dir" env:"LOOPAI_CONFIG_DIR" description:"custom config directory"`
	Detach                  bool          `long:"detach" description:"start the plan as a detached run in its own worktree, print the run id, and return; launching a plan whose last run did not succeed resumes it"`
	DetachedRun             string        `long:"detached-run" hidden:"true" description:"internal: run as the detached child of the given run id"`
	T3Thread                string        `long:"t3-thread" value-name:"thread-id" description:"with --detach: show the run in this T3 Code thread, as a terminal tab following it and a [<state>] title prefix; needs a T3 token in LOOPAI_T3_TOKEN"`
	ACPThread               string        `long:"acp-thread" hidden:"true" description:"internal: with --detach, record the run as started by the loopai T3 Code thread with this id"`
	ACPSession              string        `long:"acp-session" hidden:"true" description:"internal: with --detach, record the run as started by the loopai T3 Code thread's ACP session with this id"`
	Attach                  bool          `long:"attach" description:"follow a detached run: replay its console log, wait for it to end, and exit with its code (0 succeeded, 1 failed, 2 stopped); positional argument names the run (id, plan, or branch), default the single live run, else the newest; Ctrl+C only detaches"`
	Runs                    bool          `long:"runs" description:"list this checkout's detached runs with their status, attempt, and origin"`
	Stop                    bool          `long:"stop" description:"stop a live detached run gracefully, keeping its worktree; positional argument names the run (id, plan, or branch)"`
	ACP                     bool          `long:"acp" description:"serve a T3 Code loopai thread over the Agent Client Protocol on stdin and stdout, as the provider that loopai-acp starts"`
	JournalDir              string        `long:"journal-dir" value-name:"dir" description:"run one plan (full or --tasks-only) in the current checkout, non-interactively, and write its events.jsonl journal and outcome.json into this directory, which must hold neither and be outside the checkout or ignored by git"`

	PlanFile  string   `positional-arg-name:"plan-file" description:"path to one plan file or a comma-separated plan chain (optional, uses fzf if omitted); with --merge/--pr/--report it names the feature to close out, with --attach/--stop the detached run"`
	PlanFiles []string // normalized comma-separated plan chain; PlanFile is always its first entry

	// positional arguments beyond the first, recorded by main so close-out validation can reject
	// them instead of silently acting on the wrong feature
	extraArgs []string

	// set by markFlagsSet after parsing; true when the flag was explicitly provided on the CLI
	waitSet           bool
	sessionTimeoutSet bool
	idleTimeoutSet    bool
	mergeSet          bool
	prSet             bool
	executionModeSet  bool
	detachedRunSet    bool
	t3ThreadSet       bool
	acpThreadSet      bool
	acpSessionSet     bool
	journalDirSet     bool

	claudeCommandSet      bool
	claudeArgsSet         bool
	codexArgsSet          bool
	externalReviewersSet  bool
	customReviewScriptSet bool

	// removed flags are still parsed, as hidden options, so rejectRemovedFlags can name the
	// replacement instead of go-flags answering with a bare "unknown flag". the string flags
	// need a set marker because an explicit empty value is still a use of the removed flag.
	externalReviewToolSet  bool
	externalReviewModelSet bool
	t3ProgressThreadSet    bool
	t3LaunchSet            bool
}

const commandUsage = "[OPTIONS] [plan-file[,plan-file...]]"

// applyPositionalArgs records the parsed positional arguments: the first names a comma-separated
// plan chain, the feature to close out under --merge/--pr/--report, or the detached run under
// --attach/--stop. the rest are kept so close-out and run-command validation can reject them;
// go-flags never fills a positional field beyond the first one declared. Close-out and run
// identifiers are deliberately not split because they do not name plan chains.
func (o *opts) applyPositionalArgs(args []string) error {
	if len(args) == 0 {
		return nil
	}
	o.PlanFile = args[0]
	o.extraArgs = args[1:]
	if closeoutRequested(*o) || runCommandRequested(*o) {
		return nil
	}

	planFiles, err := parsePlanFiles(args[0])
	if err != nil {
		return err
	}
	o.PlanFiles = planFiles
	o.PlanFile = planFiles[0]
	return nil
}

func parsePlanFiles(arg string) ([]string, error) {
	parts := strings.Split(arg, ",")
	result := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for i, part := range parts {
		planFile := strings.TrimSpace(part)
		if planFile == "" {
			return nil, fmt.Errorf("plan chain entry %d is empty", i+1)
		}
		duplicateKey := canonicalPlanPath(planFile)
		if _, exists := seen[duplicateKey]; exists {
			return nil, fmt.Errorf("plan chain contains duplicate entry %q", planFile)
		}
		seen[duplicateKey] = struct{}{}
		result = append(result, planFile)
	}
	return result, nil
}

func canonicalPlanPath(planFile string) string {
	absPath, err := filepath.Abs(planFile)
	if err != nil {
		return filepath.Clean(planFile)
	}
	if resolved, resolveErr := filepath.EvalSymlinks(absPath); resolveErr == nil {
		absPath = resolved
	}
	return filepath.Clean(absPath)
}

// markFlagsSet detects options whose explicit presence matters even when their parsed value is
// zero or empty. This both supports zero-valued config overrides and prevents standalone close-out
// commands from being combined with execution options such as --max-iterations=0.
func (o *opts) markFlagsSet(parser *flags.Parser) {
	if parser == nil {
		return
	}
	o.waitSet = isFlagSet(parser, "wait")
	o.sessionTimeoutSet = isFlagSet(parser, "session-timeout")
	o.idleTimeoutSet = isFlagSet(parser, "idle-timeout")
	o.mergeSet = isFlagSet(parser, "merge")
	o.prSet = isFlagSet(parser, "pr")
	o.claudeCommandSet = isFlagSet(parser, "claude-command")
	o.claudeArgsSet = isFlagSet(parser, "claude-args")
	o.codexArgsSet = isFlagSet(parser, "codex-args")
	o.externalReviewToolSet = isFlagSet(parser, "external-review-tool")
	o.externalReviewModelSet = isFlagSet(parser, "external-review-model")
	o.t3ProgressThreadSet = isFlagSet(parser, "t3-progress-thread")
	o.t3LaunchSet = isFlagSet(parser, "t3-launch")
	o.externalReviewersSet = isFlagSet(parser, "external-reviewers")
	o.customReviewScriptSet = isFlagSet(parser, "custom-review-script")
	o.detachedRunSet = isFlagSet(parser, "detached-run")
	o.t3ThreadSet = isFlagSet(parser, "t3-thread")
	o.acpThreadSet = isFlagSet(parser, "acp-thread")
	o.acpSessionSet = isFlagSet(parser, "acp-session")
	o.journalDirSet = isFlagSet(parser, "journal-dir")
	for _, name := range []string{
		"max-iterations", "max-external-iterations", "review-patience",
		"plan-model", "task-model", "review-model", "claude-command", "claude-args", "codex-args",
		"external-reviewers", "custom-review-script",
		"review", "external-only", "tasks-only", "base-ref", "wait",
		"session-timeout", "idle-timeout", "finalize", "skip-finalize", "review-cadence", "preserve-anthropic-api-key",
		"no-claude-swap", "pass-claude-md", "worktree",
		"branch", "plan", "gen-agents", "serve", "watch", "init", "reset", "dump-defaults", "detach",
		"journal-dir",
	} {
		if isFlagSet(parser, name) {
			o.executionModeSet = true
			break
		}
	}
}

var revision = "unknown"

// resolveVersion returns the best available version string.
// priority: ldflags revision → module version from go install → VCS commit hash → "unknown".
func resolveVersion() string {
	if revision != "unknown" {
		return revision
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return revision
	}
	// go install sets module version to the tag (e.g. v0.10.0)
	if bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	// local build without ldflags — try VCS revision
	for _, s := range bi.Settings {
		if s.Key == "vcs.revision" && len(s.Value) >= 7 {
			return s.Value[:7]
		}
	}
	return revision
}

// stderrLog is a simple logger that writes to stderr.
// satisfies notify.logger interface for use before progress logger is available.
type stderrLog struct{}

func (stderrLog) Print(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}

// startupInfo holds parameters for printing startup information.
type startupInfo struct {
	PlanFile                string
	PlanDescription         string // used for plan mode instead of PlanFile
	Branch                  string
	Mode                    processor.Mode
	MaxIterations           int
	ProgressPath            string
	Phases                  []phaseBanner // one line per phase the mode runs, provider first
	PassClaudeMd            bool
	PreserveAnthropicAPIKey bool   // when true, surfaced in the banner so users can spot wrong-context runs before claude bills the wrong account
	CodexSandbox            string // sandbox of the codex phase executors, printed under the first codex phase
	ExternalReview          externalReviewSelection
	ReviewCadence           string    // effective review cadence; printed only when it is task
	Out                     io.Writer // banner destination; nil = color.Output
}

// executePlanRequest holds parameters for plan execution.
type executePlanRequest struct {
	PlanFile               string
	MainPlanFile           string // original plan path in main repo (worktree mode); empty in normal mode
	Mode                   processor.Mode
	GitSvc                 *git.Service
	MainGitSvc             *git.Service // main repo service for cross-boundary ops (worktree mode); nil in normal mode
	Config                 *config.Config
	Colors                 *progress.Colors
	DefaultBranch          string             // base for non-worktree branch creation; worktrees are created from current HEAD
	BaseRef                string             // base reference for review diffs and templates (--base-ref override or DefaultBranch)
	WorktreeStartRef       string             // immutable predecessor tip for stacked chain worktrees and branch hand-off
	ChainSuccessor         bool               // true for plan N+1; non-worktree runs branch from the current plan N tip
	ChainResume            bool               // true for the first pending member of a resumed chain
	ChainResumePrepared    bool               // retry follows a fully prepared first-member branch/worktree
	ChainResumePreparedTip string             // immutable prepared tip that a resumed first member must contain
	ChainInitialTip        string             // immutable source tip captured before the first chain member
	ChainPlanFiles         []string           // all chain inputs; non-empty only for multi-plan execution
	ChainPrepared          func(string) error // persists the prepared branch tip before execution begins
	ChainFinalizing        func() error       // persists that successful post-processing began before archival
	ChainNotLast           bool               // a chain member other than the last; finalize runs only for the last
	NotifySvc              *notify.Service
	BranchOverride         string                // branch name override (--branch flag); empty = derive from plan filename
	WtCleanup              *cleanupHolder        // worktree cleanup for interrupt handler; nil when not in worktree mode
	CmuxStop               *cleanupHolder        // cmux sidebar reset for interrupt handler; nil when not wired
	OrcaStop               *cleanupHolder        // terminal-title reset for interrupt handler; nil when not wired
	KeepAwake              *awake.Holder         // process-wide sleep inhibitor renewed by activity; nil when disabled
	CmuxHandoff            func()                // releases a quiesced predecessor after this reporter starts
	CmuxPredecessorStop    func()                // clears a retained predecessor on force-exit before hand-off
	CmuxRetain             func(retainedCmuxRun) // keeps a successful chain member busy until its successor starts
	SetupTitles            *orca.Reporter        // setup reporter retained until the phase-specific reporter starts
	BeforeCmuxFinish       func(bool)            // final repository/log cleanup; bool reports execution success
	Outcome                *planExecutionOutcome // explicit completion state; aborts return nil but do not succeed
	ProgressLog            *progress.Logger      // pre-created logger (worktree mode); nil in normal mode
	PhaseHolder            *status.PhaseHolder   // pre-created holder (worktree mode); nil in normal mode
	ExternalReview         externalReviewSelection
	LimitRecovery          limits.Recovery
	ReviewPreflightDone    bool // plan selection and empty-range check already completed in run

	// Out receives the human-readable run output: startup banner, completion stats, worktree
	// notices, and the progress logger's console copy. nil keeps stdout (color.Output).
	Out io.Writer
	// NonInteractive marks a run with no terminal to answer it, as prepareNonInteractiveRequest
	// builds: a missing plan is an error instead of the selector or auto-plan prompt, the pause
	// handler and break signal are not installed, and the cmux and orca reporters are not
	// constructed.
	NonInteractive bool
	// LogDecorator wraps the runner logger at the dashboard's position, below section timing.
	LogDecorator func(processor.Logger) processor.Logger
	// PhaseObserver is subscribed to phase changes beside the status reporters.
	PhaseObserver func(old, cur status.Phase)
	// UsageHandler receives the usage of every finished provider session that reported one.
	UsageHandler func(processor.SessionUsage)

	// KeepWorktreeOnFailure keeps a worktree mode run's worktree on every exit after a successful
	// AttemptStarted except a clean success: a non-success, or a success whose close-out is
	// incomplete or whose worktree is dirty. Without AttemptStarted a fresh worktree is removed as
	// usual; a resumed one, which every non-success keeps anyway, is then also kept after such a
	// success.
	KeepWorktreeOnFailure bool
	// ArchiveOnRunBranch archives a single plan through the run's own Git service and plan copy, as
	// a chain does, so the archive commit lands on the run branch and never in the invoking checkout.
	ArchiveOnRunBranch bool
	// AttemptStarted is called once in worktree mode, after the worktree and the progress logger
	// exist and before execution starts. An error aborts the run before execution.
	AttemptStarted func(attemptStart) error
	// InPlaceAttemptStarted is AttemptStarted for a run in the current checkout: executePlan's
	// setupProgressLogger calls it once the progress logger exists, before the runner is built, and
	// an error ends the run
	// before any provider process starts. worktreeExecuteRequest deliberately does not copy it, so a
	// worktree run never calls it and records its start through AttemptStarted alone.
	InPlaceAttemptStarted func(attemptStart) error
}

// out returns the writer for human-readable run output, read at call time so a redirected
// color.Output is honored.
func (r executePlanRequest) out() io.Writer {
	if r.Out != nil {
		return r.Out
	}
	return color.Output
}

type retainedCmuxRun struct {
	reporter *cmux.Reporter
	planFile string
	branch   string
	elapsed  string
}

type reviewStartup struct {
	planFile       string
	externalReview externalReviewSelection
	limitRecovery  limits.Recovery
	setupTitles    *orca.Reporter
}

// planExecutionOutcome separates a completed plan from a nil command error. executePlan returns
// nil when the user aborts, so chain callers must require this explicit success signal before
// starting a dependent plan.
// report and failure let an in-process caller read the completion report and the reason a run
// did not succeed after executePlan returns.
// The finalize, archive, and worktree fields describe the close-out for a detached run's outcome.
// They are written through the nil-safe record* methods; the pointer is shared with the request
// worktreeExecuteRequest rebuilds, so they reach the caller in worktree mode too.
type planExecutionOutcome struct {
	succeeded bool
	branchTip string
	report    string // runner completion report; empty when no report was produced
	failure   error  // why execution did not succeed, including a user abort executePlan returns as nil
	// why a requested finalize close-out stopped short; nil when it completed or finalize is off
	finalizeIncomplete error

	finalizeMode       string // effective finalize mode: none, sync, pr, or merge
	finalizeStatusNote string // short close-out note, as the cmux and Orca done status shows it
	prURL              string
	prOpened           bool
	merged             bool
	planMoved          bool   // the plan reached completed/
	archiveIncomplete  string // why the plan archive stopped short; empty when it completed or was skipped
	worktreeKept       string // path of a worktree left in place at the end of the run; empty when removed
}

// cleanupHolder holds a cleanup function with mutex for safe cross-goroutine access.
// the interrupt watcher goroutine calls cleanup on force-exit, while the main goroutine populates it.
// used for both worktree removal and the cmux sidebar reset: on the force-exit path defers never
// run, so anything that must not outlive the process has to hang off the interrupt handler.
type cleanupHolder struct {
	mu sync.Mutex
	fn func()
}

func (c *cleanupHolder) set(fn func()) {
	c.mu.Lock()
	c.fn = fn
	c.mu.Unlock()
}

func (c *cleanupHolder) call() {
	c.mu.Lock()
	fn := c.fn
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func main() {
	// the hop starts the detached child and exits before anything reaches its stdout, the console log
	if len(os.Args) > 1 && os.Args[1] == detachHopArg {
		os.Exit(runDetachHop(os.Args[2:], os.Stderr))
	}
	if os.Getenv("GO_FLAGS_COMPLETION") == "" {
		fmt.Fprintf(versionBannerWriter(os.Args[1:]), "loopai %s\n", resolveVersion())
	}

	var o opts
	parser := flags.NewParser(&o, flags.Default)
	parser.Usage = commandUsage

	args, err := parser.Parse()
	if err != nil {
		var flagsErr *flags.Error
		if errors.As(err, &flagsErr) && flagsErr.Type == flags.ErrHelp {
			os.Exit(0)
		}
		os.Exit(1)
	}

	// record explicitly set flags, explicit empty values included; positional handling and
	// validation read the markers.
	o.markFlagsSet(parser)

	// checked before --version: the banner was suppressed, so stdout carries the integer alone
	if o.SkillContract {
		printSkillContract(os.Stdout)
		os.Exit(0)
	}
	if o.Version {
		os.Exit(0)
	}

	// handle positional arguments after marking flags so --merge/--pr/--report identifiers remain opaque.
	if err := o.applyPositionalArgs(args); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	// setup context with signal handling
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if err := run(ctx, o); err != nil {
		os.Exit(reportRunError(err, os.Stderr))
	}
}

// exitCodeError ends the process with code instead of the usual exit status 1. err is printed as
// the usual error line when set; a nil err exits silently, so a run can exit 0 through it.
type exitCodeError struct {
	code int
	err  error
}

func (e *exitCodeError) Error() string {
	if e.err == nil {
		return fmt.Sprintf("exit status %d", e.code)
	}
	return e.err.Error()
}

func (e *exitCodeError) Unwrap() error { return e.err }

// reportRunError prints the error line for err on stderr and returns the process exit status: the
// code an exitCodeError in err's chain carries, with the line printed only when that exitCodeError
// wraps an error, and 1 with the line for every other error.
func reportRunError(err error, stderr io.Writer) int {
	var exitErr *exitCodeError
	if errors.As(err, &exitErr) {
		if exitErr.err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
		}
		return exitErr.code
	}
	fmt.Fprintf(stderr, "error: %v\n", err)
	return 1
}

func run(ctx context.Context, o opts) (runErr error) {
	// --attach only watches a run that lives in a process of its own, so Ctrl+C detaches from it
	// quietly with exit code 0: neither the ^C echo suppression nor the force-exit watcher applies
	if o.Attach {
		return runAttachCommand(ctx, o, os.Stdout)
	}

	// suppress ^C echo in terminal before setting up interrupt watcher
	restoreTerminal := disableCtrlCEcho()
	defer restoreTerminal()

	// worktree cleanup function, populated after worktree creation.
	// synchronized for safe access from the interrupt watcher goroutine.
	wtCleanup := &cleanupHolder{}

	// cmux sidebar reset, populated once the reporter is created. cmux has no TTL on the
	// workspace loading spinner, so a run that exits without clearing it leaves it in the
	// sidebar until cmux itself restarts.
	cmuxStop := &cleanupHolder{}
	defer cmuxStop.call()
	orcaStop := &cleanupHolder{}

	// print immediate feedback when context is canceled (Ctrl+C).
	// returned cleanup ensures goroutine exits when run() returns, avoiding leaks in tests.
	defer startInterruptWatcher(ctx, forceExitCleanup(restoreTerminal, cmuxStop, orcaStop, wtCleanup))()

	// A normal invocation replaces any prior completion outcome even when startup or preflight
	// fails. Auto mode waits until it owns a reservation or reporter, since a pre-validation pill
	// may belong to another live run. Explicit clear and close-out attempts retain the old pill until
	// their own success paths clear it. A possible watch-only invocation waits for config loading so
	// configured watch directories can be considered.
	resolveStaleCmuxStatus := prepareStaleCmuxStatus(o)

	// Validate before querying or spawning so an invalid invocation cannot create an orphan
	// workspace. Auto mode still preserves the existing pill here: this process has not queried it
	// or acquired a reservation, so clearing it could erase another live run's busy marker.
	if err := validateFlags(o); err != nil {
		resolveStaleCmuxStatus(false)
		return err
	}
	var journal *foregroundJournal
	if o.JournalDir != "" {
		journalDir, err := prepareJournalDir(o.JournalDir)
		if err != nil {
			resolveStaleCmuxStatus(false)
			return err
		}
		o.JournalDir = journalDir
		// a failure before the journal is attached, from config loading through the repository checks,
		// still leaves the host a failed startup outcome; once attached, journal.complete records the
		// run. a nil runErr here is a panic unwinding, which records nothing, as a crash does
		defer func() {
			if journal == nil && runErr != nil {
				failForegroundStartup(journalDir, runErr)
			}
		}()
	}

	done, autoWorkspaceReserved, preserveEarlyStatus, err := prepareRunBeforeConfig(o, cmuxStop)
	if err != nil || done {
		resolveStaleCmuxStatus(preserveEarlyStatus)
		return err
	}
	// with --detached-run, nothing before this call may start a process: the handshake pipes on fds
	// 3 and 4 are marked close-on-exec only inside it, so a process started earlier inherits them and
	// keeps the launcher's ack pipe open
	if handled, preConfigErr := runPreConfigCommand(ctx, o); handled {
		return preConfigErr
	}
	// load config first to get custom command paths
	cfg, err := loadRunConfig(o)
	if err != nil {
		resolveStaleCmuxStatus(false)
		return err
	}

	// create colors from config (all colors guaranteed populated via fallback)
	colors := progress.NewColors(cfg.Colors)

	// close-out needs config but no executor or notification dependencies.
	if handled, standaloneErr := runConfiguredStandaloneCommand(ctx, o, cfg, colors); handled {
		return standaloneErr
	}
	watchOnly := isWatchOnlyMode(o, cfg.WatchDirs)
	resolveAutoWorkspaceReservationAfterConfig(
		o, watchOnly, autoWorkspaceReserved, cmuxStop, os.Stderr)
	resolveStaleCmuxStatus(watchOnly)

	// watch-only mode: --serve with watch dirs (CLI or config) and no plan file
	// runs web dashboard without plan execution, can run from any directory
	if watchOnly {
		return runWatchOnly(ctx, o, cfg, colors)
	}

	// keep the machine awake while this process executes. one holder covers every plan of a
	// chain; it is released here rather than per plan, and its idle expiry covers a hung run.
	keepAwake := newAwakeHolder(cfg.KeepAwake)
	defer keepAwake.Stop()

	mode := determineMode(o)
	printWorktreeIgnoredWarning(os.Stderr, o, mode)
	reviewPreflight := modeNeedsReviewPreflight(mode)
	// Startup and setup happen before executePlan or runPlanMode can construct their reporters.
	// Keep a title reporter alive across those boundaries. Review-only modes start it after their
	// empty-range preflight, and standalone agent generation deliberately does not emit titles.
	setupTitles := initialSetupReporter(cfg, mode, reviewPreflight, orcaStop)
	defer func() {
		finishOrcaFailure(setupTitles, runErr)
		setupTitles.Stop()
	}()

	externalReview, limitRecovery, err := resolveExecutionDeps(ctx, o, cfg, mode, reviewPreflight, os.Stderr)
	if err != nil {
		return err
	}

	// agent generation is standalone: it needs the executor and the repository, but no
	// branch, plan selection, or review pipeline. routed after the dependency check so a
	// missing executor fails the same way it does for --plan.
	if mode == processor.ModeGenAgents {
		return runGenAgentsMode(ctx, o, cfg, colors, limitRecovery, keepAwake)
	}
	// specs and the reviewer chain are final here. review-only modes replay no model choice, and
	// plan mode records only once plan creation continues into execution (runPlanMode).
	if modeRequiresBranch(mode) {
		recordLaunchHistory(o, cfg, externalReview, launcherFor(cfg), os.Stderr)
	}

	repo, err := openExecutionRepository(ctx, o, cfg, colors, mode, executionIO{
		stdin: executionStdin(o), stdout: os.Stdout, setupTitles: setupTitles,
	})
	if err != nil {
		return err
	}
	defer func() { runErr = releasePlanChainExecutionLock(runErr, repo.releaseChainLock) }()
	gitSvc, notifySvc, defaultBranch, baseRef := repo.gitSvc, repo.notifySvc, repo.defaultBranch, repo.baseRef

	// create plan selector for use by plan selection and plan mode
	selector := plan.NewSelector(cfg.PlansDir, colors)
	startup, err := completeReviewStartup(ctx, o, cfg, mode, baseRef, gitSvc, selector, orcaStop, os.Stderr,
		reviewStartup{externalReview: externalReview, limitRecovery: limitRecovery, setupTitles: setupTitles})
	if err != nil {
		return err
	}
	selectedReviewPlan := startup.planFile
	externalReview = startup.externalReview
	limitRecovery = startup.limitRecovery
	setupTitles = startup.setupTitles
	setSelectorInputWait(selector, setupTitles)

	// plan mode has different flow - doesn't require plan file selection
	if mode == processor.ModePlan {
		return runPlanMode(ctx, o, executePlanRequest{
			Mode:           processor.ModePlan,
			GitSvc:         gitSvc,
			Config:         cfg,
			Colors:         colors,
			DefaultBranch:  defaultBranch,
			BaseRef:        baseRef,
			NotifySvc:      notifySvc,
			WtCleanup:      wtCleanup,
			CmuxStop:       cmuxStop,
			OrcaStop:       orcaStop,
			KeepAwake:      keepAwake,
			SetupTitles:    setupTitles,
			BranchOverride: o.Branch,
			ExternalReview: externalReview,
			LimitRecovery:  limitRecovery,
		}, selector)
	}

	req := executePlanRequest{
		PlanFile:            selectedReviewPlan,
		Mode:                mode,
		GitSvc:              gitSvc,
		Config:              cfg,
		Colors:              colors,
		DefaultBranch:       defaultBranch,
		BaseRef:             baseRef,
		NotifySvc:           notifySvc,
		WtCleanup:           wtCleanup,
		CmuxStop:            cmuxStop,
		OrcaStop:            orcaStop,
		KeepAwake:           keepAwake,
		SetupTitles:         setupTitles,
		BranchOverride:      o.Branch,
		ExternalReview:      externalReview,
		LimitRecovery:       limitRecovery,
		ReviewPreflightDone: reviewPreflight,
	}
	journal, req, err = attachForegroundJournal(o, cfg, req)
	if err != nil {
		return err
	}
	runErr = runSelectedPlans(ctx, o, req, selector, setupTitles, os.Stdout, selectAndExecutePlan)
	// the journal records the run's outcome but never changes the error the process exits with
	journal.complete(ctx, req.GitSvc, runErr)
	return runErr
}

// resolveExecutionDeps runs the post-config startup checks every execution shares: model specs,
// the external-review chain, executor binaries, cancellation, and the repository-root guard.
func resolveExecutionDeps(
	ctx context.Context, o opts, cfg *config.Config, mode processor.Mode, reviewPreflight bool, warnings io.Writer,
) (externalReviewSelection, limits.Recovery, error) {
	// check every plan, task, and review spec before external-review resolution, so a bad
	// spec fails immediately instead of in the review phase after hours of task work
	if modelErr := validateModelSpecs(o, cfg); modelErr != nil {
		return externalReviewSelection{}, nil, modelErr
	}
	externalReview, resolveErr := resolveExternalReviewSelection(cfg, mode)
	if resolveErr != nil {
		return externalReviewSelection{}, nil, resolveErr
	}
	printExternalReviewWarnings(externalReview, cfg, mode, warnings)
	externalReview, limitRecovery, err := resolveStartupExecutionDeps(
		o, cfg, mode, reviewPreflight, externalReview, warnings,
	)
	if err != nil {
		return externalReviewSelection{}, nil, err
	}

	if depErr := ctx.Err(); depErr != nil {
		return externalReviewSelection{}, nil, fmt.Errorf("execution context: %w", depErr)
	}

	if repoErr := requireRepoRoot(cfg); repoErr != nil {
		return externalReviewSelection{}, nil, repoErr
	}
	return externalReview, limitRecovery, nil
}

// executionIO is the terminal surface of repository setup. A nil stdin makes it
// non-interactive: an empty repository is an error instead of an initial-commit prompt.
type executionIO struct {
	stdin       io.Reader
	stdout      io.Writer // prompt text and the initial-commit notice
	out         io.Writer // git service output; nil keeps color.Output
	setupTitles *orca.Reporter
}

// executionRepository is the repository state a plan execution request is built from.
// releaseChainLock must be called once execution, including any chain lifecycle, has finished.
type executionRepository struct {
	gitSvc           *git.Service
	notifySvc        *notify.Service
	defaultBranch    string
	baseRef          string
	releaseChainLock func() error
}

// openExecutionRepository creates the notification service, opens the repository, ensures it is
// executable, and resolves the branch-creation and review-diff bases.
func openExecutionRepository(
	ctx context.Context, o opts, cfg *config.Config, colors *progress.Colors, mode processor.Mode, eio executionIO,
) (executionRepository, error) {
	// create notification service (nil if no channels configured). notify.New validates the
	// configured channels and fails fast on a misconfigured one, so it runs only on the paths
	// that actually notify: watch-only, the close-out commands, and --gen-agents send nothing,
	// and a half-filled slack or email block must not be what stops them from running.
	notifySvc, err := notify.New(cfg.NotifyParams, stderrLog{})
	if err != nil {
		return executionRepository{}, fmt.Errorf("create notification service: %w", err)
	}

	// open git repository via Service. without an explicit writer the color's own Printf target
	// is kept, so a redirected color.Output is still honored.
	var gitLog git.Logger = colors.Info()
	if eio.out != nil {
		gitLog = writerPrinter{color: colors.Info(), w: eio.out}
	}
	gitSvc, err := git.NewService(".", gitLog, cfg.VcsCommand)
	if err != nil {
		return executionRepository{}, fmt.Errorf("open git repo: new git service: %w", err)
	}
	gitSvc.SetCommitTrailer(cfg.CommitTrailer)

	// Ensure the repository is executable and reject repository-dependent chain problems before
	// resolving branches or creating any plan artifacts. A chain lock returned here is held until
	// the complete lifecycle (including checkpoint removal and inter-plan transitions) finishes.
	releaseChainLock, err := validateExecutionRepository(
		ctx, o, gitSvc, cfg.WorktreeEnabled, cfg.MovePlanOnCompletion, eio,
	)
	if err != nil {
		return executionRepository{}, err
	}

	// defaultBranch is for non-worktree branch creation, baseRef for review diffs and the
	// {{DEFAULT_BRANCH}} template variable. In worktree mode --base-ref stays diff-only because
	// the worktree branch is always cut from the current HEAD.
	creationMode := modeCreatesBranch(mode)
	defaultBranch, baseRef, err := resolveBaseRefs(gitSvc, o.BaseRef, cfg.DefaultBranch,
		creationMode, cfg.WorktreeEnabled && creationMode)
	if err != nil {
		return executionRepository{}, releasePlanChainExecutionLock(err, releaseChainLock)
	}
	return executionRepository{
		gitSvc: gitSvc, notifySvc: notifySvc, defaultBranch: defaultBranch, baseRef: baseRef,
		releaseChainLock: releaseChainLock,
	}, nil
}

// writerPrinter adapts a color to an explicit writer for services that log through Printf.
type writerPrinter struct {
	color *color.Color
	w     io.Writer
}

func (p writerPrinter) Printf(format string, args ...any) (int, error) {
	n, err := p.color.Fprintf(p.w, format, args...)
	if err != nil {
		return n, fmt.Errorf("write output: %w", err)
	}
	return n, nil
}

// prepareNonInteractiveRequest builds a full or tasks-only plan execution request from explicit
// options and loaded config for an in-process driver. Nothing reads stdin, no terminal reporter
// or interrupt watcher is created, and every human-readable line goes to out (stderr when nil,
// never stdout). The caller sets the plan through o.PlanFile, may add LogDecorator and
// PhaseObserver, runs selectAndExecutePlan, and must call the returned release afterwards.
func prepareNonInteractiveRequest(
	ctx context.Context, o opts, cfg *config.Config, out io.Writer,
) (executePlanRequest, *plan.Selector, func() error, error) {
	if out == nil {
		out = os.Stderr
	}
	mode := determineMode(o)
	if mode != processor.ModeFull && mode != processor.ModeTasksOnly {
		return executePlanRequest{}, nil, nil,
			fmt.Errorf("non-interactive execution supports full and tasks-only modes, not %s", mode)
	}
	if strings.TrimSpace(o.PlanFile) == "" {
		return executePlanRequest{}, nil, nil, errNonInteractivePlanRequired
	}
	colors := progress.NewColors(cfg.Colors)
	externalReview, limitRecovery, err := resolveExecutionDeps(ctx, o, cfg, mode, false, out)
	if err != nil {
		return executePlanRequest{}, nil, nil, err
	}
	repo, err := openExecutionRepository(ctx, o, cfg, colors, mode, executionIO{out: out})
	if err != nil {
		return executePlanRequest{}, nil, nil, err
	}
	return executePlanRequest{
		Mode:           mode,
		GitSvc:         repo.gitSvc,
		Config:         cfg,
		Colors:         colors,
		DefaultBranch:  repo.defaultBranch,
		BaseRef:        repo.baseRef,
		NotifySvc:      repo.notifySvc,
		WtCleanup:      &cleanupHolder{},
		BranchOverride: o.Branch,
		ExternalReview: externalReview,
		LimitRecovery:  limitRecovery,
		Outcome:        &planExecutionOutcome{},
		Out:            out,
		NonInteractive: true,
	}, plan.NewSelector(cfg.PlansDir, colors), repo.releaseChainLock, nil
}

// errNonInteractivePlanRequired replaces the plan selector and the auto-plan prompt when no
// terminal is available to answer them.
var errNonInteractivePlanRequired = errors.New("plan file required: interactive plan selection is not available")

func validateExecutionRepository(
	ctx context.Context, o opts, gitSvc *git.Service, worktree, movePlanOnCompletion bool, eio executionIO,
) (func() error, error) {
	if ensureErr := ensureRepoHasCommits(ctx, gitSvc, eio.stdin, eio.stdout, eio.setupTitles); ensureErr != nil {
		return nil, ensureErr
	}
	if len(o.PlanFiles) <= 1 {
		return func() error { return nil }, nil
	}
	lockIdentity := planChainRunLockIdentity()
	releaseChainLock, err := gitSvc.AcquirePlanChainRunLock(lockIdentity)
	if err != nil {
		return nil, fmt.Errorf("acquire plan chain execution lock: %w", err)
	}
	if ignoreErr := gitSvc.EnsureLocalGitignore(); ignoreErr != nil {
		return releasePlanChainLockAfterError(releaseChainLock,
			fmt.Errorf("prepare plan chain runtime state: %w", ignoreErr))
	}
	state, found, err := verifiedPlanChainCheckpoint(ctx, o, gitSvc, worktree, movePlanOnCompletion)
	if err != nil {
		return releasePlanChainLockAfterError(releaseChainLock, err)
	}
	completed := 0
	if found {
		completed = state.Completed
	}
	if validateErr := gitSvc.ValidatePlanChain(o.PlanFiles[completed:]); validateErr != nil {
		return releasePlanChainLockAfterError(releaseChainLock,
			fmt.Errorf("validate plan chain repository state: %w", validateErr))
	}
	return releaseChainLock, nil
}

func releasePlanChainLockAfterError(release func() error, cause error) (func() error, error) {
	return nil, errors.Join(cause, release())
}

func releasePlanChainExecutionLock(runErr error, release func() error) error {
	return errors.Join(runErr, release())
}

// prepareRunBeforeConfig decides hand-off before taking a local reservation: otherwise auto mode
// would see its own "starting" pill and always classify the workspace as busy. Local utilities run
// after reservation because a combined --reset + run may block for input at its first prompt. A
// maybe-watch-only reset also reserves until the post-reset config proves whether execution follows.
func prepareRunBeforeConfig(o opts, cmuxStop *cleanupHolder) (done, reserved, preserve bool, err error) {
	if stop, handOffErr := handOffToCmuxWorkspace(o, os.Args[1:], os.Stdout, os.Stderr); handOffErr != nil || stop {
		return stop, false, handOffSucceeded(o, handOffErr), handOffErr
	}

	reserveBeforeConfig := !mayBeWatchOnlyMode(o) || o.Reset
	reserved = ensureAutoWorkspaceReservation(o, reserveBeforeConfig, false, cmuxStop, os.Stderr)
	if earlyDone, earlyErr := handleEarlyFlags(o); earlyErr != nil || earlyDone {
		return earlyDone, reserved, false, earlyErr
	}
	return false, reserved, false, nil
}

// requireRepoRoot enforces that execution starts at a repository root.
// when using a non-git vcs command, the .git check is skipped — NewService's
// rev-parse --show-toplevel validates the repo instead (pure hg repos have no .git).
func requireRepoRoot(cfg *config.Config) error {
	if cfg.VcsCommand != "" && cfg.VcsCommand != "git" {
		return nil
	}
	if _, err := os.Stat(".git"); err != nil {
		return errors.New("must run from repository root (no .git directory found); run from the repo root or 'git init' for a new project")
	}
	return nil
}

func loadRunConfig(o opts) (*config.Config, error) {
	cfg, err := config.Load(o.ConfigDir)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	// Close-out modes consume VCS/color configuration and reporting overrides, and --runs and --stop
	// only colors. Do not let executor-only semantic checks make an otherwise valid merge, PR, listing,
	// or stop impossible.
	if closeoutRequested(o) || runCommandRequested(o) {
		applyReportingOverrides(o, cfg)
		return cfg, nil
	}
	if overrideErr := applyCLIOverrides(o, cfg); overrideErr != nil {
		return nil, overrideErr
	}
	return cfg, nil
}

func modeNeedsReviewPreflight(mode processor.Mode) bool {
	return mode == processor.ModeReview || mode == processor.ModeCodexOnly
}

func initialSetupReporter(
	cfg *config.Config, mode processor.Mode, reviewPreflight bool, orcaStop *cleanupHolder,
) *orca.Reporter {
	if mode == processor.ModeGenAgents || reviewPreflight {
		return nil
	}
	titles := startOrcaReporter(cfg, "", initialOrcaPhase(mode))
	setOrcaCleanup(orcaStop, titles)
	return titles
}

func resolveStartupExecutionDeps(
	o opts,
	cfg *config.Config,
	mode processor.Mode,
	reviewPreflight bool,
	externalReview externalReviewSelection,
	warnings io.Writer,
) (externalReviewSelection, limits.Recovery, error) {
	if reviewPreflight {
		return externalReview, nil, nil
	}
	resolved, err := checkExecutionDeps(cfg, mode, externalReview, warnings)
	if err != nil {
		return externalReviewSelection{}, nil, err
	}
	return resolved, detectClaudeSwapRecovery(o, cfg, mode, resolved), nil
}

func completeReviewStartup(
	ctx context.Context,
	o opts,
	cfg *config.Config,
	mode processor.Mode,
	baseRef string,
	gitSvc *git.Service,
	selector *plan.Selector,
	orcaStop *cleanupHolder,
	warnings io.Writer,
	startup reviewStartup,
) (reviewStartup, error) {
	if !modeNeedsReviewPreflight(mode) {
		return startup, nil
	}
	selectedPlan, err := selector.Select(ctx, o.PlanFile, true)
	if err != nil {
		return reviewStartup{}, fmt.Errorf("select plan: %w", err)
	}
	if rangeErr := checkReviewDiffRange(ctx, gitSvc, mode, baseRef); rangeErr != nil {
		return reviewStartup{}, rangeErr
	}
	resolved, recovery, err := resolveStartupExecutionDeps(
		o, cfg, mode, false, startup.externalReview, warnings,
	)
	if err != nil {
		return reviewStartup{}, err
	}
	startup.planFile = selectedPlan
	startup.externalReview = resolved
	startup.limitRecovery = recovery
	startup.setupTitles = startOrcaReporter(cfg, selectedPlan, initialOrcaPhase(mode))
	setOrcaCleanup(orcaStop, startup.setupTitles)
	return startup, nil
}

func setSelectorInputWait(selector *plan.Selector, setupTitles *orca.Reporter) {
	if setupTitles != nil {
		selector.SetInputWait(setupTitles.WithInputWait)
	}
}

// selectAndExecutePlan selects a plan file, sets up branch or worktree, and runs execution.
func selectAndExecutePlan(ctx context.Context, o opts, req executePlanRequest, selector *plan.Selector) (runErr error) {
	defer func() { finishOrcaFailure(req.SetupTitles, runErr) }()

	planFile := req.PlanFile
	if !req.ReviewPreflightDone {
		selected, handled, err := selectExecutionPlan(ctx, o, req, selector)
		if handled || err != nil {
			return err
		}
		planFile = selected
	}
	req.PlanFile = planFile

	// worktree mode: create worktree, chdir into it, run execution from there.
	if req.Config.WorktreeEnabled && planFile != "" && modeRequiresBranch(req.Mode) {
		return runWithWorktree(ctx, o, req)
	}

	if err := req.GitSvc.EnsureLocalGitignore(); err != nil {
		return fmt.Errorf("ensure gitignore: %w", err)
	}
	if planFile != "" && modeRequiresBranch(req.Mode) {
		if err := prepareSelectedPlanBranch(ctx, req, planFile); err != nil {
			return err
		}
	}

	return executePlan(ctx, o, req)
}

// selectExecutionPlan resolves the plan to execute and runs the empty-range check. handled is true
// when auto-plan mode took over the invocation, in which case err is its final result.
func selectExecutionPlan(
	ctx context.Context, o opts, req executePlanRequest, selector *plan.Selector,
) (planFile string, handled bool, err error) {
	// plan is optional only for review modes (ModeReview, ModeCodexOnly)
	planOptional := req.Mode == processor.ModeReview || req.Mode == processor.ModeCodexOnly
	if req.NonInteractive && !planOptional && o.PlanFile == "" {
		// the selector would fall back to fzf or a numbered prompt, and auto-plan mode would ask
		// for a description: neither has anyone to answer it
		return "", false, errNonInteractivePlanRequired
	}
	planFile, err = selector.Select(ctx, o.PlanFile, planOptional)
	if err != nil {
		// check for auto-plan-mode: no plans found on default branch
		if !req.NonInteractive {
			if handled, autoPlanErr := tryAutoPlanMode(ctx, err, o, req, selector); handled {
				return "", true, autoPlanErr
			}
		}
		return "", false, fmt.Errorf("select plan: %w", err)
	}

	if err := checkReviewDiffRange(ctx, req.GitSvc, req.Mode, req.BaseRef); err != nil {
		return "", false, err
	}
	return planFile, false, nil
}

// prepareSelectedPlanBranch keeps the historical single-plan behavior while forcing every
// non-worktree chain member onto its own plan-derived branch.
func prepareSelectedPlanBranch(ctx context.Context, req executePlanRequest, planFile string) error {
	if len(req.ChainPlanFiles) > 1 && !req.ChainSuccessor {
		branch := req.GitSvc.EffectiveBranchName(planFile, req.BranchOverride)
		if err := prepareFirstPlanChainBranch(ctx, req, planFile, branch); err != nil {
			return err
		}
		return recordPreparedChainBranch(req, branch)
	}
	if req.ChainSuccessor {
		branch := req.GitSvc.EffectiveBranchName(planFile, req.BranchOverride)
		if req.ChainResumePrepared && req.GitSvc.BranchExists(branch) {
			if err := req.GitSvc.ResumePlanChainBranchContext(ctx, branch, req.WorktreeStartRef); err != nil {
				return fmt.Errorf("resume branch for plan: %w", err)
			}
			return recordPreparedChainBranch(req, branch)
		}
		if err := req.GitSvc.CreateBranchForPlanFromExpectedHEADContext(
			ctx, planFile, req.BranchOverride, req.WorktreeStartRef,
		); err != nil {
			return fmt.Errorf("create branch for plan: %w", err)
		}
		return recordPreparedChainBranch(req, branch)
	}
	if err := req.GitSvc.CreateBranchForPlan(planFile, req.DefaultBranch, req.BranchOverride); err != nil {
		return fmt.Errorf("create branch for plan: %w", err)
	}
	return nil
}

func prepareFirstPlanChainBranch(
	ctx context.Context, req executePlanRequest, planFile, branch string,
) error {
	if req.ChainResumePrepared && req.GitSvc.BranchExists(branch) {
		if err := req.GitSvc.ResumeFirstPlanChainBranchContext(
			ctx, branch, req.ChainPlanFiles, req.ChainResumePreparedTip,
		); err != nil {
			return fmt.Errorf("resume first chain branch for plan: %w", err)
		}
		return nil
	}
	if req.ChainResume {
		if err := req.GitSvc.CreateBranchForPlanChainFromExpectedHEADContext(
			ctx, planFile, req.BranchOverride, req.ChainInitialTip, req.ChainPlanFiles,
		); err != nil {
			return fmt.Errorf("create first chain branch for plan: %w", err)
		}
		return nil
	}
	if err := req.GitSvc.CreateBranchForPlanChainContext(
		ctx, planFile, req.BranchOverride, req.ChainPlanFiles,
	); err != nil {
		return fmt.Errorf("create first chain branch for plan: %w", err)
	}
	return nil
}

func recordPreparedChainBranch(req executePlanRequest, branch string) error {
	if req.ChainPrepared == nil {
		return nil
	}
	tip, err := req.GitSvc.BranchHash(branch)
	if err != nil {
		return fmt.Errorf("capture prepared chain branch tip: %w", err)
	}
	if err := req.ChainPrepared(tip); err != nil {
		return fmt.Errorf("checkpoint prepared chain branch: %w", err)
	}
	return nil
}

type planChainExecutor func(context.Context, opts, executePlanRequest, *plan.Selector) error

func initializePlanChainRun(
	ctx context.Context, o opts, req executePlanRequest,
) (planChainCheckpoint, bool, error) {
	if err := req.GitSvc.EnsureLocalGitignore(); err != nil {
		return planChainCheckpoint{}, false, fmt.Errorf("prepare plan chain runtime state: %w", err)
	}
	state, found, err := verifiedPlanChainCheckpoint(
		ctx, o, req.GitSvc, req.Config.WorktreeEnabled, req.Config.MovePlanOnCompletion,
	)
	if err != nil {
		return planChainCheckpoint{}, false, err
	}
	if found {
		return state, true, nil
	}
	state = planChainCheckpoint{
		Mode: string(req.Mode), Worktree: req.Config.WorktreeEnabled, Commit: o.Commit,
		MovePlanOnCompletion: req.Config.MovePlanOnCompletion,
	}
	state.InitialTip, err = req.GitSvc.HeadHash()
	if err != nil {
		return planChainCheckpoint{}, false, fmt.Errorf("capture initial plan chain tip: %w", err)
	}
	if req.Config.WorktreeEnabled {
		state.InitialPlanStates, err = req.GitSvc.CapturePlanChainSourceState(o.PlanFiles)
		if err != nil {
			return planChainCheckpoint{}, false, fmt.Errorf("capture plan chain source state: %w", err)
		}
		if !o.Commit {
			state.SourcePlans = state.InitialPlanStates
		}
	}
	if err := savePlanChainCheckpoint(req.GitSvc.Root(), o.PlanFiles, state); err != nil {
		return planChainCheckpoint{}, false, err
	}
	return state, false, nil
}

// runSelectedPlans preserves the existing single-plan path and activates chain lifecycle handling
// only for validated comma-separated inputs.
func runSelectedPlans(
	ctx context.Context,
	o opts,
	req executePlanRequest,
	selector *plan.Selector,
	startupTitles *orca.Reporter,
	out io.Writer,
	execute planChainExecutor,
) error {
	if len(o.PlanFiles) <= 1 {
		return execute(ctx, o, req, selector)
	}
	return runPlanChain(ctx, o, req, selector, startupTitles, out, execute)
}

// runPlanChain executes validated plan files in order. Each call must return only after its
// reporter, progress logger, and worktree cwd have been released; the next logger therefore cannot
// contend with the previous plan and the next worktree is always prepared from the source cwd.
func runPlanChain(
	ctx context.Context,
	o opts,
	req executePlanRequest,
	selector *plan.Selector,
	startupTitles *orca.Reporter,
	out io.Writer,
	execute planChainExecutor,
) (runErr error) {
	total := len(o.PlanFiles)
	state, resumed, err := initializePlanChainRun(ctx, o, req)
	if err != nil {
		return err
	}
	completed := state.Completed
	startIndex := state.Completed
	previousTip := state.PreviousTip
	if startIndex > 0 && startIndex < total {
		fmt.Fprintf(out, "\nresuming plan chain at plan %d/%d from %s\n", startIndex+1, total, previousTip)
	}
	var retained *retainedCmuxRun
	defer func() {
		finishRetainedChainCmux(retained, runErr, completed == total)
		if completed == total {
			fmt.Fprintf(out, "\nplan chain complete: %d/%d plans succeeded\n", completed, total)
			return
		}
		fmt.Fprintf(out, "\nplan chain stopped: %d/%d plans succeeded\n", completed, total)
	}()

	for i := startIndex; i < total; i++ {
		planFile := o.PlanFiles[i]
		if cancelErr := ctx.Err(); cancelErr != nil {
			return fmt.Errorf("plan chain canceled before plan %d/%d: %w", i+1, total, cancelErr)
		}
		fmt.Fprintf(out, "\nplan %d/%d: %s\n", i+1, total, planFile)
		state.Active = i + 1
		state.ActiveStartTip = ""
		state.ActivePrepared = false
		state.ActiveFinalizing = false
		activeBranch := req.GitSvc.EffectiveBranchName(planFile, "")
		if req.GitSvc.BranchExists(activeBranch) {
			state.ActiveStartTip, err = req.GitSvc.BranchHash(activeBranch)
			if err != nil {
				return fmt.Errorf("capture active plan branch tip: %w", err)
			}
		}
		if err := savePlanChainCheckpoint(req.GitSvc.Root(), o.PlanFiles, state); err != nil {
			return err
		}

		outcome, nextRetained, err := executePlanChainMember(
			ctx, o, req, selector, startupTitles, execute, i, startIndex, planFile, previousTip,
			resumed, &state, retained,
		)
		retained = nextRetained
		if err != nil {
			return err
		}
		if !outcome.succeeded {
			// executePlan deliberately maps a user abort to nil. Do not start a dependent plan.
			return nil
		}

		completed++
		previousTip = outcome.branchTip
		if previousTip == "" {
			previousTip, err = req.GitSvc.HeadHash()
			if err != nil {
				return fmt.Errorf("capture completed plan tip: %w", err)
			}
		}
		state.Completed = completed
		state.Active = 0
		state.ActiveStartTip = ""
		state.ActivePrepared = false
		state.ActiveFinalizing = false
		state.ResumePreparedTip = ""
		state.PreviousTip = previousTip
		if err := savePlanChainCheckpoint(req.GitSvc.Root(), o.PlanFiles, state); err != nil {
			return err
		}
	}
	return finalizeCompletedPlanChain(o, req, &state)
}

func finishRetainedChainCmux(retained *retainedCmuxRun, runErr error, complete bool) {
	if retained == nil {
		return
	}
	if runErr != nil {
		retained.reporter.Finish(false, runErr.Error())
	} else if complete {
		finishCmuxCompletion(retained.reporter, nil, retained.planFile, retained.branch, retained.elapsed, nil)
	}
	retained.reporter.Stop()
}

func executePlanChainMember(
	ctx context.Context,
	o opts,
	req executePlanRequest,
	selector *plan.Selector,
	startupTitles *orca.Reporter,
	execute planChainExecutor,
	index, startIndex int,
	planFile, previousTip string,
	resumed bool,
	state *planChainCheckpoint,
	retained *retainedCmuxRun,
) (*planExecutionOutcome, *retainedCmuxRun, error) {
	setupTitles := startOrcaReporter(req.Config, planFile, initialOrcaPhase(req.Mode))
	setOrcaCleanup(req.OrcaStop, setupTitles)
	if index == startIndex && startupTitles != nil {
		startupTitles.Stop()
	}
	planOpts := o
	planOpts.PlanFile = planFile
	if index > 0 {
		planOpts.Commit = false
	}
	outcome := &planExecutionOutcome{}
	planReq := req
	planReq.SetupTitles = setupTitles
	predecessor := retained
	if predecessor != nil {
		planReq.CmuxPredecessorStop = predecessor.reporter.Stop
	}
	planReq.CmuxHandoff = func() {
		if predecessor != nil {
			predecessor.reporter.Release()
			if retained == predecessor {
				retained = nil
			}
		}
		setupTitles.Stop()
	}
	planReq.CmuxRetain = func(run retainedCmuxRun) { retained = &run }
	planReq.Outcome = outcome
	planReq.ChainSuccessor = index > 0
	planReq.ChainResume = index == startIndex && resumed
	planReq.ChainResumePrepared = planReq.ChainResume && state.ResumePreparedTip != ""
	planReq.ChainResumePreparedTip = state.ResumePreparedTip
	planReq.ChainInitialTip = state.InitialTip
	planReq.ChainPlanFiles = o.PlanFiles
	planReq.ChainNotLast = index < len(o.PlanFiles)-1
	planReq.WorktreeStartRef = previousTip
	planReq.ChainPrepared = func(tip string) error {
		state.ActiveStartTip = tip
		state.ActivePrepared = true
		return savePlanChainCheckpoint(req.GitSvc.Root(), o.PlanFiles, *state)
	}
	planReq.ChainFinalizing = func() error {
		state.ActiveFinalizing = true
		return savePlanChainCheckpoint(req.GitSvc.Root(), o.PlanFiles, *state)
	}
	err := execute(ctx, planOpts, planReq, selector)
	finishOrcaFailure(setupTitles, err)
	setupTitles.Stop()
	return outcome, retained, err
}

func finalizeCompletedPlanChain(o opts, req executePlanRequest, state *planChainCheckpoint) error {
	if req.Config.WorktreeEnabled && !state.SourceReconciled {
		if err := req.GitSvc.ReconcilePlanChainSourceState(state.SourcePlans); err != nil {
			return fmt.Errorf("reconcile completed plan chain source files: %w", err)
		}
		state.SourceReconciled = true
		if err := savePlanChainCheckpoint(req.GitSvc.Root(), o.PlanFiles, *state); err != nil {
			return err
		}
	}
	return removePlanChainCheckpoint(req.GitSvc.Root(), o.PlanFiles, state.Mode)
}

// getCurrentBranch returns the current git branch name or "unknown" if unavailable.
func getCurrentBranch(gitSvc *git.Service) string {
	branch, err := gitSvc.CurrentBranch()
	if err != nil || branch == "" {
		return "unknown"
	}
	return branch
}

// checkReviewDiffRange rejects review-only runs that have no committed changes to inspect.
func checkReviewDiffRange(ctx context.Context, gitSvc *git.Service, mode processor.Mode, baseRef string) error {
	if mode != processor.ModeReview && mode != processor.ModeCodexOnly {
		return nil
	}

	empty, err := gitSvc.DiffRangeEmptyContext(ctx, baseRef)
	if err != nil {
		return fmt.Errorf("review preflight: %w", err)
	}
	if !empty {
		return nil
	}

	head := getCurrentBranch(gitSvc)
	if head == "unknown" {
		if hash, hashErr := gitSvc.HeadHash(); hashErr == nil {
			head = hash
			if len(head) > 7 {
				head = head[:7]
			}
		}
	}
	return fmt.Errorf("nothing to review: git diff %s...HEAD is empty for HEAD (%s) against base %q; check out the feature branch or pass --base-ref", baseRef, head, baseRef)
}

// tryAutoPlanMode attempts to switch to plan mode when no plans are found on the default branch.
// when no plans are found but auto-plan-mode does not apply, it returns (true, err) with an
// explanatory error so the user always learns why interactive plan creation was not offered.
// returns (true, nil) if the user canceled, (true, err) if plan mode was attempted or refused
// with a reason, or (false, nil) if the selection error is unrelated to missing plans.
func tryAutoPlanMode(ctx context.Context, err error, o opts, req executePlanRequest,
	selector *plan.Selector) (bool, error) {
	// only a missing-plans error is a candidate for auto-plan-mode; other errors propagate as-is.
	if !errors.Is(err, plan.ErrNoPlansFound) {
		return false, nil
	}

	// interactive plan creation only runs in full execution mode; explain when another mode suppresses it.
	if o.Review || o.ExternalOnly || o.TasksOnly {
		return true, fmt.Errorf("interactive plan creation is not available in this mode; provide an existing plan file: %w", err)
	}

	isDefault, branchErr := req.GitSvc.IsDefaultBranch(req.DefaultBranch)
	if branchErr != nil {
		return true, fmt.Errorf(
			"cannot offer interactive plan creation: failed to determine current branch (%v); "+
				"pass a plan file or use --plan: %w", branchErr, err)
	}
	if !isDefault {
		// normalize the default-branch name for display the same way matchesDefaultBranch compares it:
		// strip the origin/ prefix and fall back to main/master when unset, so the hint names the
		// local branch the user can actually switch to rather than "origin/main" or an empty string.
		defaultName := strings.TrimPrefix(req.DefaultBranch, "origin/")
		if defaultName == "" {
			defaultName = "main/master"
		}
		return true, fmt.Errorf(
			"interactive plan creation is only offered on the default branch %q (currently on %q); "+
				"switch to %q, pass a plan file, or use --plan: %w",
			defaultName, getCurrentBranch(req.GitSvc), defaultName, err)
	}

	// startup checked only the binaries full mode runs; plan creation runs on plan_model's
	// provider, which may differ, so check it before asking for a description
	if req.Config != nil {
		if _, depErr := checkExecutionDeps(req.Config, processor.ModePlan, externalReviewSelection{}, io.Discard); depErr != nil {
			return true, fmt.Errorf("cannot offer interactive plan creation: %w", depErr)
		}
	}

	var description string
	if !req.SetupTitles.WithInputWait(func() bool {
		description = plan.PromptDescription(ctx, os.Stdin, req.Colors)
		return description != ""
	}) {
		return true, nil // user canceled
	}

	o.PlanDescription = description
	req.Mode = processor.ModePlan
	return true, runPlanMode(ctx, o, req, selector)
}

// progressLogResult holds the result of progress logger setup.
type progressLogResult struct {
	holder   *status.PhaseHolder
	baseLog  *progress.Logger
	closeLog func()
}

// setupProgressLogger creates or reuses a progress logger and phase holder.
// when req.ProgressLog and req.PhaseHolder are pre-created (worktree mode), uses them directly.
// once the logger exists it fires req.InPlaceAttemptStarted; a hook error marks the log failed,
// closes it, and is returned, so the run ends before its runner or any provider process exists.
func setupProgressLogger(o opts, req executePlanRequest, branch string) (progressLogResult, error) {
	holder := req.PhaseHolder
	if holder == nil {
		holder = &status.PhaseHolder{}
	}

	var baseLog *progress.Logger
	var closeOnce sync.Once
	closeLog := func() {} // no-op default for externally-owned logger
	if req.ProgressLog != nil {
		baseLog = req.ProgressLog
	} else {
		var err error
		baseLog, err = progress.NewLogger(progress.Config{
			PlanFile:       req.PlanFile,
			Mode:           string(req.Mode),
			Branch:         branch,
			BranchOverride: req.BranchOverride,
			Params:         runHeaderParams(o, req.Config, req.Mode, req.ExternalReview),
			NoColor:        o.NoColor,
			Stdout:         req.Out,
		}, req.Colors, holder)
		if err != nil {
			return progressLogResult{}, fmt.Errorf("create progress logger: %w", err)
		}
		closeLog = func() {
			closeOnce.Do(func() {
				if closeErr := baseLog.Close(); closeErr != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to close progress log: %v\n", closeErr)
				}
			})
		}
	}
	if err := fireInPlaceAttemptStarted(req, baseLog); err != nil {
		baseLog.SetFailed(err)
		closeLog()
		return progressLogResult{}, err
	}
	return progressLogResult{holder: holder, baseLog: baseLog, closeLog: closeLog}, nil
}

// sendNotification sends a completion or failure notification.
// uses context.Background() because the parent ctx may be canceled (e.g. SIGINT),
// and the notification timeout is applied inside Send() independently.
func sendNotification(req executePlanRequest, branch, elapsed string, stats git.DiffStats, runErr error) {
	req.NotifySvc.Send(context.Background(), buildNotifyResult(req, branch, elapsed, stats, runErr))
}

// notifyCmuxCompletion raises the end-of-run cmux notification. no-op outside cmux and for a
// user abort, where the decision is made by cmuxCompletionNotice.
func notifyCmuxCompletion(rep *cmux.Reporter, planFile, branch, elapsed string, runErr error) {
	subtitle, body, ok := cmuxCompletionNotice(planFile, branch, elapsed, runErr)
	if !ok {
		return
	}
	rep.Notify(subtitle, body)
}

// finishCmuxCompletion raises the transient completion notification and leaves the matching
// persistent final-status pill. It is used by execution and review runs only; plan creation uses
// notifyCmuxCompletion directly because a created plan is not a finished implementation run.
func finishCmuxCompletion(rep *cmux.Reporter, titles *orca.Reporter, planFile, branch, elapsed string, runErr error) {
	subtitle, body, ok := cmuxCompletionNotice(planFile, branch, elapsed, runErr)
	if !ok {
		return
	}
	rep.Notify(subtitle, body)
	if runErr != nil {
		rep.Finish(false, runErr.Error())
		titles.Finish(false)
		return
	}
	rep.Finish(true, elapsed)
	titles.Finish(true)
}

// finishOrcaFailure publishes a failed title for genuine errors that occur outside the normal
// execution-completion path. User-controlled cancellations remain neutral stops.
func finishOrcaFailure(titles *orca.Reporter, runErr error) {
	if runErr == nil || isNeutralOrcaStop(runErr) {
		return
	}
	titles.Finish(false)
}

func isNeutralOrcaStop(runErr error) bool {
	return errors.Is(runErr, processor.ErrUserAborted) ||
		errors.Is(runErr, processor.ErrUserRejectedPlan) ||
		errors.Is(runErr, plan.ErrPlanSelectionCanceled) ||
		errors.Is(runErr, git.ErrInitialCommitDeclined) ||
		errors.Is(runErr, context.Canceled)
}

// cmuxCompletionNotice builds the subtitle and body of the end-of-run cmux notification.
// ok is false for a user abort: the person who aborted is already at the terminal, so a
// banner would only be noise. both abort routes count — Ctrl+\ declining to resume yields
// ErrUserAborted, while Ctrl+C cancels the context and surfaces as a wrapped context.Canceled.
func cmuxCompletionNotice(planFile, branch, elapsed string, runErr error) (subtitle, body string, ok bool) {
	if errors.Is(runErr, processor.ErrUserAborted) || errors.Is(runErr, context.Canceled) {
		return "", "", false
	}
	target := cmuxNotifyTarget(planFile, branch)
	if runErr != nil {
		return "run failed", fmt.Sprintf("%s: %v", target, runErr), true
	}
	return "run completed", fmt.Sprintf("%s in %s", target, elapsed), true
}

// cmuxNotifyTarget names the run in a notification body: the plan basename when there is a
// plan, the branch for review modes that run without one.
func cmuxNotifyTarget(planFile, branch string) string {
	if planFile != "" {
		return filepath.Base(planFile)
	}
	return branch
}

// buildNotifyResult constructs a notify.Result from execution parameters.
func buildNotifyResult(req executePlanRequest, branch, elapsed string, stats git.DiffStats, runErr error) notify.Result {
	result := notify.Result{
		Mode:           string(req.Mode),
		PlanFile:       req.PlanFile,
		Branch:         branch,
		Duration:       elapsed,
		ExternalReview: externalReviewNotificationLabel(req.ExternalReview),
	}
	if runErr != nil {
		result.Status = "failure"
		result.Error = runErr.Error()
	} else {
		result.Status = "success"
		result.Files = stats.Files
		result.Additions = stats.Additions
		result.Deletions = stats.Deletions
	}
	return result
}

func externalReviewNotificationLabel(selection externalReviewSelection) string {
	if len(selection.Reviewers) <= 1 {
		return ""
	}
	return selection.chainLabel()
}

// displayStats prints completion summary with optional diff statistics and paths.
// mirrors the startup header format using displayMeta for plan/branch/progress.
// reflects where the plan actually lives: completed/ only when the move actually
// succeeded; original path when the move was skipped or failed. a failed archive can
// still have moved the file on disk, which is what the archiveIncomplete note points
// at: it goes last because the warning at the failure site is well above this line. A finalize
// stop follows it for the same reason, after the finalize lines that did succeed.
func displayStats(req executePlanRequest, baseLog *progress.Logger, stats git.DiffStats, elapsed, branch string,
	planMoved bool, archiveIncomplete error, fin finalizeResult) {
	out := req.out()
	if stats.Files > 0 {
		baseLog.LogDiffStats(stats.Files, stats.Additions, stats.Deletions)
		req.Colors.Info().Fprintf(out, "\ncompleted in %s (%d files, +%d/-%d lines)\n",
			elapsed, stats.Files, stats.Additions, stats.Deletions)
	} else {
		req.Colors.Info().Fprintf(out, "\ncompleted in %s\n", elapsed)
	}

	planPath := ""
	if req.PlanFile != "" {
		planFile := req.PlanFile
		// A worktree chain or detached run archives on the execution branch, not in the source
		// checkout. Keep its displayed path relative to that branch instead of claiming the source
		// copy moved.
		if req.MainPlanFile != "" && !archivesOnRunBranch(req) {
			planFile = req.MainPlanFile
		}
		planPath = planFile
		if planMoved {
			planPath = filepath.Join(filepath.Dir(planFile), "completed", filepath.Base(planFile))
		}
	}
	displayMeta(out, req.Colors, 2, planPath, branch, baseLog.Path())
	for _, line := range fin.summaryLines() {
		req.Colors.Info().Fprintf(out, "  %s\n", line)
	}
	if archiveIncomplete != nil {
		req.Colors.Warn().Fprintf(out, "  plan archive incomplete: %v (check git status, the move may be left staged)\n", archiveIncomplete)
	}
	if fin.incomplete != nil {
		req.Colors.Warn().Fprintf(out, "  finalize incomplete: %v\n", fin.incomplete)
	}
}

// displayMeta prints plan (if set), branch, and progress log path with the given indent.
// file paths are converted to relative for readability.
func displayMeta(w io.Writer, colors *progress.Colors, indent int, planFile, branch, progressPath string) {
	pad := strings.Repeat(" ", indent)
	if planFile != "" {
		colors.Info().Fprintf(w, "%splan: %s\n", pad, toRelPath(planFile))
	}
	colors.Info().Fprintf(w, "%sbranch: %s\n", pad, branch)
	colors.Info().Fprintf(w, "%sprogress log: %s\n", pad, toRelPath(progressPath))
}

// keepDashboardAlive keeps the web dashboard running after execution completes.
// blocks until context is canceled (Ctrl+C). no-op if --serve is not enabled.
func keepDashboardAlive(ctx context.Context, o opts, req executePlanRequest, closeLog func()) {
	if !o.Serve {
		return
	}
	closeLog()
	req.Colors.Info().Fprintf(req.out(), "web dashboard still running at http://%s:%d (press Ctrl+C to exit)\n",
		web.ConnectHost(o.Host), o.Port)
	<-ctx.Done()
}

var newOrcaReporter = orca.New

// newAwakeHolder constructs the process-wide sleep inhibitor. Tests replace it so run() never
// starts a real inhibitor.
var newAwakeHolder = awake.New

// orcaReporter constructs the stdout title reporter selected by configuration. Each title names
// the provider of the phase it describes: the plan provider for plan creation, the review
// provider for the review block, and the task provider otherwise.
func orcaReporter(cfg *config.Config, planFile string) *orca.Reporter {
	if cfg == nil || !cfg.Orca {
		return nil
	}
	titles := newOrcaReporter(true, planFile, taskProvider(cfg))
	titles.SetPhaseExecutors(cfg.PlanProvider, cfg.ReviewProvider)
	return titles
}

// startOrcaReporter publishes a working title immediately so setup prompts can restore a working
// state and reporter handoffs never introduce a false working-to-idle completion transition.
func startOrcaReporter(cfg *config.Config, planFile string, phase status.Phase) *orca.Reporter {
	titles := orcaReporter(cfg, planFile)
	titles.OnPhase("", phase)
	return titles
}

func initialOrcaPhase(mode processor.Mode) status.Phase {
	switch mode {
	case processor.ModeFull, processor.ModeTasksOnly:
		return status.PhaseTask
	case processor.ModeReview:
		return status.PhaseReview
	case processor.ModeCodexOnly:
		return status.PhaseExternalReview
	case processor.ModePlan:
		return status.PhasePlan
	default:
		return ""
	}
}

func setOrcaCleanup(holder *cleanupHolder, titles *orca.Reporter) {
	if holder != nil {
		holder.set(titles.Stop)
	}
}

// buildRunnerLogger installs the orca title wrapper below cmux and above section timing, with the
// keep-awake activity wrapper between orca and the timer. Keeping cmux outermost preserves its
// optional rate-limit reporting methods. A non-nil decorate wraps inner at the dashboard's
// position, below section timing.
func buildRunnerLogger(
	rep *cmux.Reporter,
	titles *orca.Reporter,
	keep *awake.Holder,
	inner progress.SectionLogger,
	decorate func(processor.Logger) processor.Logger,
) (processor.Logger, *progress.SectionTimer) {
	if decorate != nil {
		inner = decorate(inner)
	}
	timer := progress.NewSectionTimer(inner, nil)
	return rep.WrapLogger(titles.WrapLogger(keep.WrapLogger(timer))), timer
}

// runWithSectionTiming guarantees the final section and aggregate summary are
// written before callers handle the runner result.
func runWithSectionTiming(ctx context.Context, run func(context.Context) error, timer *progress.SectionTimer) error {
	runErr := run(ctx)
	timer.FinishRun()
	return runErr
}

// executePlan runs the main execution loop for a plan file.
// handles progress logging, web dashboard, runner execution, and post-execution tasks.
// when req.ProgressLog and req.PhaseHolder are pre-created (worktree mode), uses them directly.
// when req.MainGitSvc is set, uses it for plan file operations (plan is in main repo).
func executePlan(ctx context.Context, o opts, req executePlanRequest) (execErr error) {
	defer func() { recordPlanFailure(req.Outcome, execErr) }()
	branch := getCurrentBranch(req.GitSvc)

	// set up progress logger and phase holder
	plr, err := setupProgressLogger(o, req, branch)
	if err != nil {
		finishOrcaFailure(req.SetupTitles, err)
		return err
	}
	defer plr.closeLog()

	// cmux sidebar and orca terminal-title reporters, both nil-safe no-ops when disabled.
	rep, titles := startRunReporters(o, req)
	var cmuxCleanupOnce sync.Once
	cmuxRetained := false
	completeCmux := func(elapsed string, runErr error) {
		cmuxCleanupOnce.Do(func() {
			finishCmuxAfterCleanup(req, plr, rep, titles, branch, elapsed, runErr)
		})
	}
	defer func() {
		cmuxCleanupOnce.Do(func() {
			stopCmuxAfterCleanup(req, plr, rep, titles)
		})
		if !cmuxRetained {
			rep.Stop()
		}
		titles.Stop()
	}()
	if req.CmuxStop != nil {
		req.CmuxStop.set(func() {
			rep.Stop()
			titles.Stop()
			if req.CmuxPredecessorStop != nil {
				req.CmuxPredecessorStop()
			}
		})
	}
	rep.Start(ctx)
	if req.CmuxHandoff != nil {
		req.CmuxHandoff()
	}

	validationCommands := make([]string, 0)
	if req.PlanFile != "" {
		parsedPlan, parseErr := plan.ParsePlanFile(req.PlanFile)
		if parseErr != nil {
			wrapped := fmt.Errorf("parse plan validation commands: %w", parseErr)
			plr.baseLog.SetFailed(wrapped)
			notifyCmuxCompletion(rep, req.PlanFile, branch, plr.baseLog.Elapsed(), wrapped)
			finishOrcaFailure(titles, wrapped)
			return wrapped
		}
		validationCommands = parsedPlan.ValidationCommands
	}

	// wrap logger with broadcast logger if --serve is enabled
	var runnerLog processor.Logger = plr.baseLog
	if o.Serve {
		params := runHeaderParams(o, req.Config, req.Mode, req.ExternalReview)
		dashboard := web.NewDashboard(web.DashboardConfig{
			BaseLog:         plr.baseLog,
			Port:            o.Port,
			Host:            o.Host,
			PlanFile:        req.PlanFile,
			Branch:          branch,
			RunParams:       web.FormatRunParams(params.Executor, params.PlanModel, params.TaskModel, params.ReviewModel, params.ExternalReview, params.ExternalReviewModel),
			WatchDirs:       o.Watch,
			ConfigWatchDirs: req.Config.WatchDirs,
			Colors:          req.Colors,
		}, plr.holder)
		var dashErr error
		runnerLog, dashErr = dashboard.Start(ctx)
		if dashErr != nil {
			wrapped := fmt.Errorf("start dashboard: %w", dashErr)
			plr.baseLog.SetFailed(wrapped)
			// dashboard startup is still preflight: raise a banner, but let Stop clear every
			// transient artifact rather than leaving a persistent execution-failure pill.
			notifyCmuxCompletion(rep, req.PlanFile, branch, plr.baseLog.Elapsed(), wrapped)
			finishOrcaFailure(titles, wrapped)
			return wrapped
		}
	}
	runnerLog, sectionTimer := buildRunnerLogger(rep, titles, req.KeepAwake, runnerLog, req.LogDecorator)
	validationTimer := progress.NewValidationTimer(validationCommands, runnerLog)

	// subscribe status reporters after the dashboard so all observers coexist
	plr.holder.OnChange(rep.OnPhase)
	plr.holder.OnChange(titles.OnPhase)
	plr.holder.OnChange(req.KeepAwake.OnPhase)
	plr.holder.OnChange(req.PhaseObserver)

	// print startup info
	phases := modePhaseBanners(o, req.Config, req.Mode)
	printStartupInfo(startupInfo{
		PlanFile:                req.PlanFile,
		Branch:                  branch,
		Mode:                    req.Mode,
		MaxIterations:           resolveMaxIterations(o.MaxIterations, req.Config),
		ProgressPath:            plr.baseLog.Path(),
		Phases:                  phases,
		PassClaudeMd:            req.Config.PassClaudeMd,
		PreserveAnthropicAPIKey: req.Config.PreserveAnthropicAPIKey,
		CodexSandbox:            req.Config.CodexExecutorSandbox(),
		ExternalReview:          req.ExternalReview,
		ReviewCadence:           reviewCadenceFor(req),
		Out:                     req.Out,
	}, req.Colors)
	warnCodexMaxDropped(req.out(), phases, req.Colors)
	if warning := finalizeStartupWarning(req); warning != "" {
		req.Colors.Warn().Fprintf(req.out(), "%s\n", warning)
	}
	if warning := reviewCadenceStartupWarning(req); warning != "" {
		req.Colors.Warn().Fprintf(req.out(), "%s\n", warning)
	}

	// create and run the runner
	r := createRunner(req, o, runnerLog, plr.holder, validationTimer.Handler())
	r.SetReviewCheckpoints(reviewCheckpointStoreForMode(req.Mode, runnerLog.Path()))
	runRecordState := newRunRecordStore(runnerLog.Path())
	r.SetRunRecordStore(runRecordState)
	r.SetRunTimingsSource(func() (map[string]time.Duration, time.Duration, int) {
		total, runs := validationTimer.Snapshot()
		return sectionTimer.Snapshot(), total, runs
	})

	installBreakSignal(r, req, titles)

	runErr := runWithSectionTiming(ctx, r.Run, sectionTimer)
	validationTimer.FinishRun()
	if req.Outcome != nil {
		req.Outcome.report = r.Report()
	}
	if runErr != nil {
		// mark logger as failed so Close writes "Failed:" footer, preserving history
		// for restart. Applies to ErrUserAborted too — user aborts are not completions.
		// abort keeps the raw error in the footer (self-descriptive); real failures
		// use the wrapped error so the footer matches what the caller sees.
		if errors.Is(runErr, processor.ErrUserAborted) {
			recordPlanFailure(req.Outcome, runErr)
			plr.baseLog.SetFailed(runErr)
			fmt.Fprintln(os.Stderr, "aborted by user, plan left in place")
			return nil
		}
		wrapped := fmt.Errorf("runner: %w", runErr)
		plr.baseLog.SetFailed(wrapped)
		sendNotification(req, branch, plr.baseLog.Elapsed(), git.DiffStats{}, runErr)
		completeCmux(plr.baseLog.Elapsed(), runErr)
		return wrapped
	}

	elapsed := plr.baseLog.Elapsed()

	// get diff stats for completion message (optional - errors logged but don't block).
	// use worktree GitSvc (has correct HEAD with committed changes).
	stats, statsErr := req.GitSvc.DiffStats(r.DiffBase())
	if statsErr != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to get diff stats: %v\n", statsErr)
	}

	// Move completed plans before capturing the branch tip so archival is part of the stack. A
	// single worktree run retains its historical source-checkout archival behavior; a chain or a
	// detached run (ArchiveOnRunBranch) archives inside its execution worktree so the source
	// checkout stays untouched and the branch contains the completed-plan move.
	// track actual success so the completion summary reflects where the plan really lives.
	planMoved, archiveIncomplete, moveErr := archiveAfterFinalize(req, r.FinalizeOutcome(), r.Report(), plr.baseLog)
	if moveErr != nil {
		plr.baseLog.SetFailed(moveErr)
		sendNotification(req, branch, elapsed, stats, moveErr)
		completeCmux(elapsed, moveErr)
		return moveErr
	}
	// both close-out results reach the outcome before completeCmux runs the worktree cleanup, which
	// keeps a detached run's worktree when either stopped short
	req.Outcome.recordArchive(planMoved, archiveIncomplete)
	removeRunRecordAfterArchival(runRecordState, planMoved)
	// the pull request follows archival so a non-worktree run pushes its archive commit too, and
	// precedes worktree cleanup because it pushes from the run's own checkout
	fin := runFinalizeCloseout(ctx, req, r.FinalizeOutcome(), r.Report(), plr.baseLog)
	req.Outcome.recordFinalize(fin)
	req.NotifySvc.Send(context.Background(), fin.annotate(buildNotifyResult(req, branch, elapsed, stats, nil)))

	displayStats(req, plr.baseLog, stats, elapsed, branch, planMoved, archiveIncomplete, fin)
	if outcomeErr := capturePlanOutcome(req); outcomeErr != nil {
		return outcomeErr
	}
	note := fin.statusNote()
	rep.SetFinishNote(note)
	titles.SetFinishNote(note)
	if req.CmuxRetain != nil {
		cmuxCleanupOnce.Do(func() {
			retainCmuxAfterCleanup(req, plr, rep)
			cmuxRetained = true
			req.CmuxRetain(retainedCmuxRun{reporter: rep, planFile: req.PlanFile, branch: branch, elapsed: elapsed})
		})
	} else {
		completeCmux(elapsed, nil)
	}

	// clear the sidebar before the dashboard idles: with --serve the run is done but the process
	// stays alive until Ctrl+C, and a spinner left spinning reports it as still working
	stopCmuxUnlessRetained(rep, cmuxRetained)
	titles.Stop()
	keepDashboardAlive(ctx, o, req, plr.closeLog)
	if req.Outcome != nil {
		req.Outcome.succeeded = true
	}

	return nil
}

// startRunReporters constructs the cmux and orca reporters for an execution run and quiesces the
// setup title reporter they replace. The orca Stop is also registered with the interrupt handler
// because defers are skipped on force exit. A non-interactive run has no terminal of its own, so
// it builds neither of them and both returned reporters are nil no-ops.
func startRunReporters(o opts, req executePlanRequest) (*cmux.Reporter, *orca.Reporter) {
	if req.NonInteractive {
		req.SetupTitles.Quiesce()
		return nil, nil
	}
	rep := cmux.New(req.PlanFile, cmuxRunModels(o, req.Config, req.ExternalReview))
	titles := startOrcaReporter(req.Config, req.PlanFile, initialOrcaPhase(req.Mode))
	setOrcaCleanup(req.OrcaStop, titles)
	req.SetupTitles.Quiesce()
	return rep, titles
}

// installBreakSignal listens for SIGQUIT (Ctrl+\) for a manual break during task and review
// loops. A non-interactive run has nobody to press Enter, so it installs neither half.
func installBreakSignal(r *processor.Runner, req executePlanRequest, titles *orca.Reporter) {
	if req.NonInteractive {
		return
	}
	if breakCh := startBreakSignal(); breakCh != nil {
		r.SetBreakCh(breakCh)
		r.SetPauseHandler(makePauseHandler(os.Stdin, os.Stdout, titles))
	}
}

func removeRunRecordAfterArchival(store *runRecordStore, planMoved bool) {
	if !planMoved {
		return
	}
	if err := store.Remove(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to remove run record: %v\n", err)
	}
}

func stopCmuxUnlessRetained(rep *cmux.Reporter, retained bool) {
	if !retained {
		rep.Stop()
	}
}

// archiveWarner receives archive warnings so they land in the run's progress log; a bare stderr
// write left no trace in the run's own record.
type archiveWarner interface {
	Warn(format string, args ...any)
}

// archiveAfterFinalize archives the completed plan unless finalize left the plan checkout unfit for
// a commit: a failed restore may leave the merge in place or the checkout on another branch, and a
// merge or rebase already in progress before the sync is preserved as found. The archive would land
// inside that operation or on the wrong branch, and a merge also rejects the pathspec commit after
// the plan move is staged. The plan then stays in place, reported like any other incomplete
// archive, and the run stays green.
func archiveAfterFinalize(req executePlanRequest, synced processor.FinalizeOutcome, report string,
	log archiveWarner) (moved bool, incomplete, err error) {
	if synced.Unrestored && shouldMovePlan(req) {
		msg := "plan left in place: finalize " + synced.Summary()
		log.Warn("%s", msg)
		return false, errors.New(msg), nil
	}
	return moveCompletedPlan(req, report, log)
}

// moveCompletedPlan archives the completed plan and its report. err is fatal and is returned only
// for a chain, whose successors depend on the archived tip. incomplete reports a failed single-plan
// archive: the run stays green, but displayStats repeats it last in the summary because the plan
// move may be left staged, for example after a commit hook rejected the archive commit. A worktree
// run archives in the invoking checkout through MainGitSvc unless archivesOnRunBranch holds.
func moveCompletedPlan(req executePlanRequest, report string, log archiveWarner) (moved bool, incomplete, err error) {
	chainRun := len(req.ChainPlanFiles) > 1
	if chainRun && req.PlanFile != "" && modeRequiresBranch(req.Mode) && req.ChainFinalizing != nil {
		if err := req.ChainFinalizing(); err != nil {
			return false, nil, fmt.Errorf("checkpoint chain finalization: %w", err)
		}
	}
	if !shouldMovePlan(req) {
		return false, nil, nil
	}
	moveSvc := req.GitSvc
	movePlanFile := req.PlanFile
	onRunBranch := archivesOnRunBranch(req)
	if req.MainGitSvc != nil && !onRunBranch {
		moveSvc = req.MainGitSvc
	}
	if req.MainPlanFile != "" && !onRunBranch {
		movePlanFile = req.MainPlanFile
	}
	if moveErr := moveSvc.MovePlanToCompletedWithReport(movePlanFile, []byte(report)); moveErr != nil {
		if errors.Is(moveErr, git.ErrCompletionReportWrite) {
			log.Warn("failed to write completion report: %v", moveErr)
			return true, nil, nil
		}
		if chainRun {
			return false, nil, fmt.Errorf("archive completed chain plan: %w", moveErr)
		}
		log.Warn("failed to move plan to completed: %v", moveErr)
		return false, fmt.Errorf("move %s: %w", filepath.Base(movePlanFile), moveErr), nil
	}
	return true, nil, nil
}

// recordPlanFailure keeps the first reason execution did not succeed. A user abort is recorded
// before executePlan returns nil for it, so a caller can tell an abort from a completion.
func recordPlanFailure(outcome *planExecutionOutcome, err error) {
	if outcome == nil || err == nil || outcome.failure != nil {
		return
	}
	outcome.failure = err
}

func capturePlanOutcome(req executePlanRequest) error {
	if req.Outcome == nil {
		return nil
	}
	branchTip, err := req.GitSvc.HeadHash()
	if err != nil {
		return fmt.Errorf("capture completed plan tip: %w", err)
	}
	req.Outcome.branchTip = branchTip
	return nil
}

// stopCmuxAfterCleanup removes a non-final pill only after every operation that must stay isolated
// from a subsequent local auto run. It covers preflight failures and user aborts, which deliberately
// do not publish a persistent completion pill.
func stopCmuxAfterCleanup(req executePlanRequest, plr progressLogResult, rep *cmux.Reporter, titles *orca.Reporter) {
	rep.Quiesce()
	plr.closeLog()
	if req.BeforeCmuxFinish != nil {
		req.BeforeCmuxFinish(false)
	}
	rep.Stop()
	titles.Stop()
}

// finishCmuxAfterCleanup publishes the final/free pill only after every operation that must stay
// isolated from a subsequent local auto run. Normal runs close their owned log here; worktree runs
// additionally restore cwd, remove or preserve the worktree as appropriate, and close their
// externally-owned log through BeforeCmuxFinish. A successful --serve run keeps its worktree
// until the dashboard exits because /api/plan continues to read the worktree plan.
func finishCmuxAfterCleanup(
	req executePlanRequest,
	plr progressLogResult,
	rep *cmux.Reporter,
	titles *orca.Reporter,
	branch, elapsed string,
	runErr error,
) {
	rep.Quiesce()
	plr.closeLog()
	if req.BeforeCmuxFinish != nil {
		req.BeforeCmuxFinish(runErr == nil)
	}
	finishCmuxCompletion(rep, titles, req.PlanFile, branch, elapsed, runErr)
}

// retainCmuxAfterCleanup preserves the non-final busy pill while the chain coordinator checkpoints
// the completed member and prepares its successor. Ownership transfers only after the next reporter
// has started, eliminating the free-workspace gap between dependent plans.
func retainCmuxAfterCleanup(req executePlanRequest, plr progressLogResult, rep *cmux.Reporter) {
	rep.Quiesce()
	plr.closeLog()
	if req.BeforeCmuxFinish != nil {
		req.BeforeCmuxFinish(true)
	}
}

// runWithWorktree creates or resumes a worktree, creates the progress logger (before chdir so it
// lands in the main repo), chdirs into the worktree, and runs executePlan. New worktrees are
// cleaned up on every return. Resumed worktrees are cleaned up only on success so interrupted
// work is preserved for another retry; once AttemptStarted succeeds, KeepWorktreeOnFailure gives a
// fresh worktree the same treatment and keepDetachedWorktree also keeps it after a success that
// would lose work. req.WtCleanup is populated for interrupt handler use.
func runWithWorktree(ctx context.Context, o opts, req executePlanRequest) (err error) {
	// derived from the plan file, so it is known before the worktree exists — both the progress
	// logger below and the setup failure banner need it.
	branch := req.GitSvc.EffectiveBranchName(req.PlanFile, req.BranchOverride)

	// everything up to executePlan runs before the downstream reporter exists, so a setup failure
	// would be invisible in cmux: the plan-mode handoff has already stopped its own reporter and a
	// direct run never had one. notify on those errors only — once executePlan is entered it owns
	// its own reporting, and notifying on its return value would double-banner every run failure.
	// elapsed is empty on purpose: the failure notice does not use it and the log may not exist yet.
	handedOff := false
	defer func() {
		if err != nil && !handedOff {
			notifyCmuxCompletion(cmux.New(req.PlanFile, cmuxRunModels(o, req.Config, req.ExternalReview)), req.PlanFile, branch, "", err)
			finishOrcaFailure(req.SetupTitles, err)
		}
	}()

	wt, err := prepareWorktreeRunContext(ctx, o, req, branch)
	if err != nil {
		return err
	}
	releaseRunLock := wt.releaseRunLock
	defer releaseRunLock()

	var removeOnce sync.Once
	removeWorktree := func() {
		removeOnce.Do(func() {
			removeWorktreeWithRunLock(req.GitSvc, wt.path, releaseRunLock)
		})
	}
	setupCleanup := func(remove bool) {
		if remove {
			removeWorktree()
			return
		}
		releaseRunLock()
		req.Outcome.recordWorktreeKept(wt.path)
	}
	if wt.resumed {
		// A forced exit must not explicitly release a resumed worktree while execution may still
		// be active. The operating system releases the advisory lock when os.Exit terminates us.
		req.WtCleanup.set(nil)
	} else {
		req.WtCleanup.set(func() { setupCleanup(true) })
	}

	// Safety net for errors before cwd-aware cleanup is registered below. Fresh worktrees are
	// removed while ownership is transferred under the repository coordination lock; resumed
	// worktrees are preserved and only release their run lock. keep starts as wt.resumed and
	// changes only once AttemptStarted succeeds, so a setup failure before it removes a fresh
	// worktree as it always did.
	keep := wt.resumed
	setupDone := false
	defer func() {
		if !setupDone {
			setupCleanup(!keep)
		}
	}()
	if preparedErr := recordPreparedChainBranch(req, branch); preparedErr != nil {
		return preparedErr
	}

	if igErr := req.GitSvc.EnsureLocalGitignore(); igErr != nil {
		fmt.Fprintf(os.Stderr, "warning: gitignore setup: %v\n", igErr)
	}

	origDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get working directory: %w", err)
	}

	// create progress logger BEFORE chdir so progress files land in main repo's .loopai/progress/.
	// uses the branch name derived from the plan file above, since gitSvc still points at the main
	// repo (on master). Its exclusive file lock also rejects a live run using the same progress path.
	// the run ticks the plan copy inside the worktree, not req.PlanFile; record it so a watch-mode
	// dashboard reads the file the run actually writes to while the worktree exists.
	worktreePlanFile := ""
	if wt.planFile != req.PlanFile {
		worktreePlanFile = wt.planFile
	}
	holder := &status.PhaseHolder{}
	baseLog, err := progress.NewLogger(progress.Config{
		PlanFile:         req.PlanFile,
		WorktreePlanFile: worktreePlanFile,
		Mode:             string(req.Mode),
		Branch:           branch,
		BranchOverride:   req.BranchOverride,
		Params:           runHeaderParams(o, req.Config, req.Mode, req.ExternalReview),
		NoColor:          o.NoColor,
		Stdout:           req.Out,
	}, req.Colors, holder)
	if err != nil {
		return fmt.Errorf("create progress logger: %w", err)
	}
	var closeLogOnce sync.Once
	closeLog := func() {
		closeLogOnce.Do(func() {
			// mark failure on any error return so Close writes "Failed:" instead of "Completed:",
			// preserving progress history across restart (issue #288)
			if err != nil {
				baseLog.SetFailed(err)
			}
			if closeErr := baseLog.Close(); closeErr != nil {
				fmt.Fprintf(os.Stderr, "warning: failed to close progress log: %v\n", closeErr)
			}
		})
	}
	defer closeLog()

	// the attempt begins once the worktree and its progress log exist; from here on keep, not
	// wt.resumed, decides whether a run that does not succeed leaves the worktree in place
	if keep, err = fireAttemptStarted(req, wt, branch, baseLog); err != nil {
		return err
	}

	// chdir into worktree
	if err = os.Chdir(wt.path); err != nil {
		return fmt.Errorf("chdir to worktree: %w", err)
	}

	// register cleanup. New worktrees retain the existing remove-on-any-exit behavior. Resumed
	// worktrees, and fresh ones kept under KeepWorktreeOnFailure, are removed only after a success
	// keepWorktree accepts; failure or interruption leaves them available for another auto-resume
	// run.
	var restoreOnce sync.Once
	restoreCWD := func() {
		restoreOnce.Do(func() {
			if chdirErr := os.Chdir(origDir); chdirErr != nil {
				fmt.Fprintf(os.Stderr, "warning: failed to restore working directory: %v\n", chdirErr)
			}
		})
	}
	cleanup := func(remove bool) {
		restoreCWD()
		setupCleanup(remove)
	}
	// decided once, while the worktree still exists, and shared by the finish callback and the defer
	keepWorktree := keepWorktreeDecision(keep, req, wt.gitSvc)
	finishState := worktreeFinishState{cleanup: worktreeCmuxFinishCleanup(
		keepWorktree, o.Serve, restoreCWD, cleanup, closeLog,
		func() {
			// During execution, kept worktrees must survive interruption. Once execution has
			// succeeded and only the dashboard is alive, force-exit cleanup may remove it too.
			req.WtCleanup.set(func() { cleanup(true) })
		},
	)}

	setupDone = true // disable safety-net defer, main cleanup takes over
	if keep {
		// Restore process-global cwd on forced exit, but retain run ownership until process death.
		// Normal-return cleanup below explicitly releases the lock after execution has stopped.
		req.WtCleanup.set(restoreCWD)
		defer func() {
			// executePlan deliberately returns nil for a user abort. Use its internal completion
			// outcome instead of the public return value so aborted work remains resumable.
			if !keepWorktree(finishState.succeeded) {
				cleanup(true)
				return
			}
			cleanup(false)
			fmt.Fprintf(os.Stderr, "worktree preserved for resume: %s\n", wt.path)
		}()
	} else {
		req.WtCleanup.set(func() { cleanup(true) })
		defer cleanup(true)
	}

	// setup is done: executePlan creates its own reporter and owns every error from here on
	handedOff = true

	return executePlan(ctx, o, worktreeExecuteRequest(req, wt, baseLog, holder, finishState.beforeCmuxFinish))
}

// worktreeExecuteRequest builds the request executePlan runs inside a prepared worktree: the
// worktree's plan copy and Git service, with the main checkout's kept for plan archival.
func worktreeExecuteRequest(req executePlanRequest, wt worktreeRun, baseLog *progress.Logger,
	holder *status.PhaseHolder, beforeFinish func(bool)) executePlanRequest {
	return executePlanRequest{
		PlanFile:               wt.planFile,
		MainPlanFile:           req.PlanFile, // original path in main repo for MovePlanToCompleted
		Mode:                   req.Mode,
		GitSvc:                 wt.gitSvc,
		MainGitSvc:             req.GitSvc,
		Config:                 req.Config,
		Colors:                 req.Colors,
		DefaultBranch:          req.DefaultBranch,
		BaseRef:                req.BaseRef,
		NotifySvc:              req.NotifySvc,
		CmuxStop:               req.CmuxStop,
		OrcaStop:               req.OrcaStop,
		KeepAwake:              req.KeepAwake,
		CmuxHandoff:            req.CmuxHandoff,
		CmuxPredecessorStop:    req.CmuxPredecessorStop,
		CmuxRetain:             req.CmuxRetain,
		SetupTitles:            req.SetupTitles,
		BeforeCmuxFinish:       beforeFinish,
		Outcome:                req.Outcome,
		ChainSuccessor:         req.ChainSuccessor,
		ChainResume:            req.ChainResume,
		ChainResumePrepared:    req.ChainResumePrepared,
		ChainResumePreparedTip: req.ChainResumePreparedTip,
		ChainPlanFiles:         req.ChainPlanFiles,
		ChainPrepared:          req.ChainPrepared,
		ChainFinalizing:        req.ChainFinalizing,
		ChainNotLast:           req.ChainNotLast,
		WorktreeStartRef:       req.WorktreeStartRef,
		ProgressLog:            baseLog,
		PhaseHolder:            holder,
		ExternalReview:         req.ExternalReview,
		LimitRecovery:          req.LimitRecovery,
		Out:                    req.Out,
		NonInteractive:         req.NonInteractive,
		LogDecorator:           req.LogDecorator,
		PhaseObserver:          req.PhaseObserver,
		UsageHandler:           req.UsageHandler,
		KeepWorktreeOnFailure:  req.KeepWorktreeOnFailure,
		ArchiveOnRunBranch:     req.ArchiveOnRunBranch,
		AttemptStarted:         req.AttemptStarted,
	}
}

// worktreeFinishState keeps repository cleanup keyed to execution completion rather than the
// public executePlan error. User abort is intentionally a successful CLI exit, but it is not a
// completed execution and a resumed worktree must remain available for retry.
type worktreeFinishState struct {
	succeeded bool
	cleanup   func(bool)
}

func (s *worktreeFinishState) beforeCmuxFinish(success bool) {
	s.succeeded = success
	s.cleanup(success)
}

// worktreeCmuxFinishCleanup returns the cleanup executePlan runs before its final status: it
// restores cwd, removes the worktree unless keepWorktree keeps it, and closes the progress log.
func worktreeCmuxFinishCleanup(
	keepWorktree func(success bool) bool, serve bool,
	restoreCWD func(), cleanup func(remove bool), closeLog, enableDeferredCleanup func(),
) func(bool) {
	return func(success bool) {
		restoreCWD()
		// Successful --serve runs remain blocked in keepDashboardAlive after this callback. Keep the
		// plan-bearing worktree available to /api/plan; runWithWorktree's existing defer removes it
		// when the dashboard exits. Failures never enter that idle period and retain normal cleanup.
		if !serve || !success {
			cleanup(!keepWorktree(success))
		}
		closeLog()
		if serve && success {
			enableDeferredCleanup()
		}
	}
}

type worktreeRun struct {
	path            string
	planFile        string
	gitSvc          *git.Service
	planNeedsCommit bool
	resumed         bool
	releaseRunLock  func()
}

func prepareWorktreeRunContext(
	ctx context.Context, o opts, req executePlanRequest, branch string,
) (wt worktreeRun, err error) {
	releaseCreationLock, err := req.GitSvc.AcquireWorktreeCreationLockContext(ctx)
	if err != nil {
		return worktreeRun{}, fmt.Errorf("lock worktree preparation: %w", err)
	}
	createdPath := ""
	var releaseOnError func()
	worktreePath := filepath.Join(req.GitSvc.Root(), ".loopai", "worktrees", branch)
	markerActive := false
	clearPreparationMarker := func() error {
		if !markerActive {
			return nil
		}
		if clearErr := req.GitSvc.ClearWorktreePreparation(worktreePath); clearErr != nil {
			return fmt.Errorf("clear worktree preparation: %w", clearErr)
		}
		markerActive = false
		return nil
	}
	defer func() {
		err = finalizeWorktreePreparation(err, createdPath, releaseOnError, releaseCreationLock,
			req.GitSvc.RemoveWorktree, clearPreparationMarker,
			func() { removeWorktreeWithRunLock(req.GitSvc, createdPath, releaseOnError) })
	}()

	markerActive, err = recoverInterruptedWorktreePreparationLocked(req.GitSvc, worktreePath)
	if err != nil {
		return worktreeRun{}, err
	}
	if !markerActive {
		if _, statErr := os.Lstat(worktreePath); os.IsNotExist(statErr) || errors.Is(statErr, syscall.ENOTDIR) {
			if markErr := req.GitSvc.MarkWorktreePreparation(worktreePath); markErr != nil {
				return worktreeRun{}, fmt.Errorf("mark worktree preparation: %w", markErr)
			}
			markerActive = true
		}
	}

	wt, createdPath, err = prepareWorktreeTargetLocked(ctx, o, req, branch)
	if err != nil {
		return worktreeRun{}, err
	}
	wt, err = openAndLockWorktreeRun(ctx, req, wt)
	if err != nil {
		return worktreeRun{}, err
	}
	releaseOnError = wt.releaseRunLock
	// Committing an untracked/modified plan is part of fresh initialization. Keep both the durable
	// marker and shared preparation lock until it finishes so a crash cannot turn a partially
	// staged or uncommitted checkout into an auto-resume target.
	if commitErr := commitPreparedWorktreePlans(wt, req); commitErr != nil {
		return worktreeRun{}, commitErr
	}
	if !wt.resumed && wt.planNeedsCommit {
		wt.planNeedsCommit = false
	}
	if clearErr := clearPreparationMarker(); clearErr != nil {
		return worktreeRun{}, fmt.Errorf("complete worktree preparation: %w", clearErr)
	}
	if wt.resumed {
		// WtCleanup is only for the forced os.Exit path. Keep the lock held until process death;
		// preparation's normal error paths still release it through the defer above.
		req.WtCleanup.set(nil)
	} else {
		req.WtCleanup.set(func() {
			removeWorktreeWithRunLock(req.GitSvc, wt.path, wt.releaseRunLock)
		})
	}

	if !wt.resumed {
		return wt, nil
	}
	requiredStart := req.WorktreeStartRef
	if req.ChainResumePreparedTip != "" {
		requiredStart = req.ChainResumePreparedTip
	}
	if validationErr := validateResumeWorktree(ctx, req.GitSvc, wt, branch, requiredStart); validationErr != nil {
		return worktreeRun{}, validationErr
	}
	if o.Commit {
		req.Colors.Warn().Fprintf(req.out(), "warning: -c/--commit is ignored when resuming interrupted worktree %s\n", wt.path)
	}
	req.Colors.Info().Fprintf(req.out(), "resuming interrupted worktree %s\n", wt.path)
	return wt, nil
}

func commitPreparedWorktreePlans(wt worktreeRun, req executePlanRequest) error {
	if wt.resumed || !wt.planNeedsCommit {
		return nil
	}
	planFiles := []string{req.PlanFile}
	if len(req.ChainPlanFiles) > 1 && !req.ChainSuccessor {
		planFiles = req.ChainPlanFiles
	}
	if err := wt.gitSvc.CommitPlanFiles(planFiles, req.GitSvc.Root()); err != nil {
		return fmt.Errorf("commit plan in worktree: %w", err)
	}
	return nil
}

func recoverInterruptedWorktreePreparationLocked(gitSvc *git.Service, path string) (bool, error) {
	interrupted, err := gitSvc.HasWorktreePreparationMarker(path)
	if err != nil {
		return false, fmt.Errorf("inspect interrupted worktree preparation: %w", err)
	}
	if !interrupted {
		return false, nil
	}
	if err := gitSvc.RemoveWorktree(path); err != nil {
		// Keep the marker so the next invocation retries recovery instead of treating the partial
		// target as a resumable worktree.
		return false, fmt.Errorf("recover interrupted worktree preparation: %w", err)
	}
	if _, err := os.Lstat(path); err == nil || !os.IsNotExist(err) {
		return false, fmt.Errorf("recover interrupted worktree preparation: target still exists at %s", path)
	}
	return true, nil
}

func rollbackWorktreePreparationLocked(
	preparationErr error, createdPath string, releaseRunLock func(), removeWorktree func(string) error,
) (result error, cleanupComplete bool) {
	if releaseRunLock != nil {
		releaseRunLock()
	}
	if createdPath == "" {
		return preparationErr, true
	}
	if removeErr := removeWorktree(createdPath); removeErr != nil {
		return errors.Join(preparationErr,
			fmt.Errorf("remove worktree after preparation error: %w", removeErr)), false
	}
	if _, statErr := os.Lstat(createdPath); statErr == nil || !os.IsNotExist(statErr) {
		return errors.Join(preparationErr,
			fmt.Errorf("remove worktree after preparation error: target still exists at %s", createdPath)), false
	}
	return preparationErr, true
}

func finalizeWorktreePreparation(
	preparationErr error,
	createdPath string,
	releaseRunLock func(),
	releasePreparationLock func() error,
	removeWorktreeLocked func(string) error,
	clearPreparationMarker func() error,
	removeWorktreeAfterUnlock func(),
) error {
	result := preparationErr
	clearMarker := true
	if preparationErr != nil {
		result, clearMarker = rollbackWorktreePreparationLocked(
			preparationErr, createdPath, releaseRunLock, removeWorktreeLocked,
		)
	}
	if clearMarker {
		if markerErr := clearPreparationMarker(); markerErr != nil {
			result = errors.Join(result, fmt.Errorf("clear worktree preparation marker: %w", markerErr))
		}
	}
	releaseErr := releasePreparationLock()
	if releaseErr == nil {
		return result
	}
	if preparationErr == nil {
		if createdPath != "" {
			removeWorktreeAfterUnlock()
		} else if releaseRunLock != nil {
			releaseRunLock()
		}
	}
	return errors.Join(result, releaseErr)
}

func prepareWorktreeTargetLocked(
	ctx context.Context, o opts, req executePlanRequest, branch string,
) (wt worktreeRun, createdPath string, err error) {
	wt.path = filepath.Join(req.GitSvc.Root(), ".loopai", "worktrees", branch)
	info, statErr := os.Lstat(wt.path)
	switch {
	case statErr == nil:
		// existence alone does not make this a worktree to resume. loopai removes a
		// worktree on failure, and a process outliving the run - a Unity or Burst
		// daemon writing its cache, for instance - can recreate the path afterwards,
		// leaving a directory Git knows nothing about. resuming it fails validation,
		// so classify by registration and treat unregistered debris as removable.
		registered, regErr := worktreePathRegistered(req.GitSvc, wt.path)
		if regErr != nil {
			return worktreeRun{}, "", regErr
		}
		if registered {
			wt.resumed = true
			if resumeErr := requireResumeWorktree(wt.path); resumeErr != nil {
				return worktreeRun{}, "", resumeErr
			}
			return wt, "", nil
		}
		if discardErr := discardLeftoverWorktreePath(wt.path, info, req.Colors, req.out()); discardErr != nil {
			return worktreeRun{}, "", discardErr
		}
	case os.IsNotExist(statErr), errors.Is(statErr, syscall.ENOTDIR):
	default:
		return worktreeRun{}, "", fmt.Errorf("inspect plan worktree %s: %w", wt.path, statErr)
	}
	// The marker makes this expected path ours to clean up even if the creation API reports an
	// error without returning the path after Git has already materialized part of the checkout.
	createdPath = wt.path
	wt.path, wt.planNeedsCommit, err = prepareFreshWorktree(ctx, o, req, branch)
	if err != nil {
		return worktreeRun{}, createdPath, err
	}
	return wt, wt.path, nil
}

// worktreePathRegistered reports whether path is currently registered as a linked
// worktree of the source repository. The source checkout itself is skipped so a
// repository whose own root somehow resolves to the plan path is never mistaken for
// a linked worktree.
func worktreePathRegistered(gitSvc *git.Service, path string) (bool, error) {
	worktrees, err := gitSvc.Worktrees()
	if err != nil {
		return false, fmt.Errorf("list registered worktrees: %w", err)
	}
	for _, candidate := range worktrees {
		if sameProgressRoot(candidate.Path, gitSvc.Root()) {
			continue
		}
		if sameProgressRoot(candidate.Path, path) {
			return true, nil
		}
	}
	return false, nil
}

// discardLeftoverWorktreePath removes a directory occupying loopai's own worktree
// path that Git does not know as a worktree, so the caller can create a fresh
// worktree from the existing branch instead of failing the run. loopai owns
// .loopai/worktrees/<branch> outright and .loopai is gitignored, so an unregistered
// directory there cannot hold tracked work. The three shapes that are not ours to
// delete are refused instead: a symlink pointing somewhere else, a plain file, and a
// directory carrying its own .git entry, which is a real checkout rather than debris.
func discardLeftoverWorktreePath(path string, info os.FileInfo, colors *progress.Colors, w io.Writer) error {
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("plan worktree path %s is a symlink, not a registered git worktree; remove it manually", path)
	case !info.IsDir():
		return fmt.Errorf("plan worktree path %s is a file, not a registered git worktree; remove it manually", path)
	}
	if _, gitErr := os.Lstat(filepath.Join(path, ".git")); gitErr == nil {
		return fmt.Errorf(
			"plan worktree path %s holds a git checkout and is not a registered git worktree; remove it manually", path)
	}
	colors.Warn().Fprintf(w, "%s is not a registered git worktree; removing leftover directory (%s) and recreating it\n",
		path, formatByteSize(dirByteSize(path)))
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("remove leftover worktree path %s: %w", path, err)
	}
	return nil
}

// dirByteSize sums the regular-file sizes under root. It is best-effort reporting for
// the removal warning, so unreadable entries are skipped rather than failing the run.
func dirByteSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil //nolint:nilerr // best-effort size for a warning message
		}
		if info, infoErr := entry.Info(); infoErr == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

// formatByteSize renders a byte count for human-facing warnings using binary units.
func formatByteSize(size int64) string {
	const unit = 1024
	if size < unit {
		return fmt.Sprintf("%dB", size)
	}
	div, exp := int64(unit), 0
	for n := size / unit; n >= unit && exp < 3; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%c", float64(size)/float64(div), "KMGT"[exp])
}

func openAndLockWorktreeRun(
	ctx context.Context, req executePlanRequest, wt worktreeRun,
) (worktreeRun, error) {
	wtSvc, err := req.GitSvc.OpenWorktree(wt.path)
	if err != nil {
		if wt.resumed {
			if errors.Is(err, git.ErrNotSameRepository) {
				return worktreeRun{}, fmt.Errorf("resume worktree: %s is not a registered git worktree: %w", wt.path, err)
			}
			return worktreeRun{}, fmt.Errorf("resume worktree: open existing worktree: %w", err)
		}
		return worktreeRun{}, fmt.Errorf("open worktree git service: %w", err)
	}
	wtSvc.SetCommitTrailer(req.Config.CommitTrailer)
	wt.gitSvc = wtSvc
	wt.planFile = resolveWorktreePlanFile(req.PlanFile, req.GitSvc.Root(), wtSvc.Root())

	release, lockErr := wtSvc.AcquireWorktreeRunLockContext(ctx)
	if lockErr != nil {
		if wt.resumed {
			if busyErr, ok := errors.AsType[*git.ErrWorktreeBusy](lockErr); ok {
				return worktreeRun{}, busyErr
			}
			return worktreeRun{}, fmt.Errorf("resume worktree: acquire run lock: %w", lockErr)
		}
		return worktreeRun{}, fmt.Errorf("acquire run lock for newly created worktree: %w", lockErr)
	}
	var releaseLockOnce sync.Once
	wt.releaseRunLock = func() {
		releaseLockOnce.Do(func() {
			if releaseErr := release(); releaseErr != nil {
				fmt.Fprintf(os.Stderr, "warning: failed to release worktree run lock: %v\n", releaseErr)
			}
		})
	}
	if validationErr := wtSvc.ValidatePlanFile(wt.planFile); validationErr != nil {
		wt.releaseRunLock()
		return worktreeRun{}, fmt.Errorf("validate plan inside worktree: %w", validationErr)
	}
	return wt, nil
}

// prepareWorktreeSource optionally commits the source checkout before a fresh worktree is cut.
func prepareWorktreeSource(o opts, req executePlanRequest, branch string) (bool, error) {
	if !o.Commit {
		return false, nil
	}
	committed, err := req.GitSvc.AutoCommitAll("auto-commit working tree before plan: " + branch)
	if err != nil {
		return false, fmt.Errorf("auto-commit working tree: %w", err)
	}
	if committed {
		req.Colors.Info().Fprintf(req.out(), "auto-committed working tree before creating branch: %s\n", branch)
		return true, nil
	}
	req.Colors.Info().Fprintf(req.out(), "working tree clean; no auto-commit needed before creating branch: %s\n", branch)
	return false, nil
}

// prepareFreshWorktree mutates the source and creates the worktree while its caller holds the
// repository worktree-preparation lock.
func prepareFreshWorktree(ctx context.Context, o opts, req executePlanRequest, branch string) (path string, planNeedsCommit bool, err error) {
	if o.Commit && req.WorktreeStartRef != "" {
		return "", false, errors.New("source auto-commit cannot be combined with an explicit worktree start ref")
	}
	if preflightErr := req.GitSvc.PreflightWorktreeForPlanFromRefContext(
		ctx, req.PlanFile, req.BranchOverride, req.WorktreeStartRef,
	); preflightErr != nil {
		return "", false, fmt.Errorf("preflight worktree creation: %w", preflightErr)
	}
	if len(req.ChainPlanFiles) > 1 {
		if chainErr := req.GitSvc.ValidatePlanChain(req.ChainPlanFiles); chainErr != nil {
			return "", false, fmt.Errorf("preflight plan chain: %w", chainErr)
		}
	}

	// Install runtime ignores while holding the repository lock so another fresh run
	// cannot observe this run's worktree directory as an untracked source change.
	// This must also precede AutoCommitAll so runtime artifacts are never staged.
	if ignoreErr := req.GitSvc.EnsureLocalGitignore(); ignoreErr != nil {
		return "", false, fmt.Errorf("ensure gitignore before worktree creation: %w", ignoreErr)
	}
	// Ignore installation can change whether an untracked plan is visible to Git,
	// particularly for plans placed under loopai's reserved runtime directories.
	// Revalidate before an auto-commit is allowed to advance the source checkout.
	if preflightErr := req.GitSvc.PreflightWorktreeForPlanFromRefContext(
		ctx, req.PlanFile, req.BranchOverride, req.WorktreeStartRef,
	); preflightErr != nil {
		return "", false, fmt.Errorf("preflight worktree creation after ignore setup: %w", preflightErr)
	}
	if len(req.ChainPlanFiles) > 1 {
		if chainErr := req.GitSvc.ValidatePlanChain(req.ChainPlanFiles); chainErr != nil {
			return "", false, fmt.Errorf("preflight plan chain after ignore setup: %w", chainErr)
		}
	}
	if o.Commit {
		if preflightErr := req.GitSvc.PreflightWorktreeForPlanAutoCommitContext(ctx, req.PlanFile, req.BranchOverride); preflightErr != nil {
			return "", false, fmt.Errorf("preflight source auto-commit: %w", preflightErr)
		}
	}
	sourceHeadBefore := ""
	if o.Commit {
		sourceHeadBefore, err = req.GitSvc.HeadHash()
		if err != nil {
			return "", false, fmt.Errorf("identify source HEAD before auto-commit: %w", err)
		}
	}
	committed, sourceErr := prepareWorktreeSource(o, req, branch)
	if sourceErr != nil {
		return "", false, sourceErr
	}
	if committed {
		path, planNeedsCommit, err = req.GitSvc.CreateWorktreeForPlanAfterAutoCommit(
			ctx, req.PlanFile, req.BranchOverride, sourceHeadBefore)
	} else {
		path, planNeedsCommit, err = createUncommittedPlanWorktree(ctx, req)
	}
	if err != nil {
		return "", false, fmt.Errorf("create worktree: %w", err)
	}
	return path, planNeedsCommit, nil
}

func createUncommittedPlanWorktree(ctx context.Context, req executePlanRequest) (string, bool, error) {
	var path string
	var needsCommit bool
	var err error
	switch {
	case len(req.ChainPlanFiles) <= 1:
		path, needsCommit, err = req.GitSvc.CreateWorktreeForPlanFromRefContext(
			ctx, req.PlanFile, req.BranchOverride, req.WorktreeStartRef,
		)
	case req.ChainResumePrepared && !req.ChainSuccessor:
		path, needsCommit, err = req.GitSvc.CreateWorktreeForResumedPlanChainContext(
			ctx, req.PlanFile, req.BranchOverride, req.WorktreeStartRef,
			req.ChainResumePreparedTip, req.ChainPlanFiles,
		)
	default:
		path, needsCommit, err = req.GitSvc.CreateWorktreeForPlanChainContext(
			ctx, req.PlanFile, req.BranchOverride, req.WorktreeStartRef, req.ChainPlanFiles,
		)
	}
	if err != nil {
		return "", false, fmt.Errorf("prepare plan worktree target: %w", err)
	}
	return path, needsCommit, nil
}

// removeWorktreeWithRunLock serializes the ownership handoff with worktree classification. The
// run lock must be released before Git removes the private metadata on Windows, while the shared
// preparation lock prevents another process from acquiring the run lock in that interval.
func removeWorktreeWithRunLock(gitSvc *git.Service, path string, releaseRunLock func()) {
	removeWorktreeWithRunLockContext(context.Background(), gitSvc, path, releaseRunLock)
}

func removeWorktreeWithRunLockContext(
	ctx context.Context, gitSvc *git.Service, path string, releaseRunLock func(),
) {
	releasePreparationLock, err := gitSvc.AcquireWorktreeCreationLockContext(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to lock worktree removal: %v\n", err)
		// Do not expose an unlocked, unremoved checkout. Normal cleanup waits with a background
		// context; a bounded force-exit caller leaves ownership to the OS when the process dies.
		return
	}
	defer func() {
		if releaseErr := releasePreparationLock(); releaseErr != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to release worktree removal lock: %v\n", releaseErr)
		}
	}()

	releaseRunLock()
	if rmErr := gitSvc.RemoveWorktree(path); rmErr != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to remove worktree: %v\n", rmErr)
	}
}

func requireResumeWorktree(path string) error {
	_, err := os.Stat(path)
	if err == nil {
		return nil
	}
	if os.IsNotExist(err) {
		return fmt.Errorf("resume worktree: worktree does not exist at %s", path)
	}
	return fmt.Errorf("resume worktree: stat %s: %w", path, err)
}

func validateResumeWorktree(
	ctx context.Context, sourceGitSvc *git.Service, wt worktreeRun, expectedBranch, requiredStart string,
) error {
	resolvedPath, err := filepath.EvalSymlinks(wt.path)
	if err != nil {
		return fmt.Errorf("resume worktree: resolve path: %w", err)
	}
	rootRel, relErr := filepath.Rel(resolvedPath, wt.gitSvc.Root())
	if relErr != nil || rootRel != "." {
		return fmt.Errorf("resume worktree: %s is not a registered git worktree", wt.path)
	}
	worktrees, err := sourceGitSvc.Worktrees()
	if err != nil {
		return fmt.Errorf("resume worktree: list registered worktrees: %w", err)
	}
	registered := false
	for _, candidate := range worktrees {
		if sameProgressRoot(candidate.Path, resolvedPath) && !sameProgressRoot(candidate.Path, sourceGitSvc.Root()) {
			registered = true
			break
		}
	}
	if !registered {
		return fmt.Errorf("resume worktree: %s is not a registered git worktree", wt.path)
	}

	branch, err := wt.gitSvc.CurrentBranch()
	if err != nil {
		return fmt.Errorf("resume worktree: determine branch: %w", err)
	}
	if branch != expectedBranch {
		return fmt.Errorf("resume worktree: expected branch %q, found %q at %s", expectedBranch, branch, wt.path)
	}
	if requiredStart != "" {
		containsStart, containsErr := wt.gitSvc.ContainsRevisionContext(ctx, requiredStart)
		if containsErr != nil {
			return fmt.Errorf("resume worktree: validate predecessor tip: %w", containsErr)
		}
		if !containsStart {
			return fmt.Errorf("resume worktree: branch %q does not contain required predecessor tip %s; remove the stale worktree and rerun the chain",
				expectedBranch, requiredStart)
		}
	}

	planInfo, err := os.Stat(wt.planFile)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("resume worktree: plan file not found inside worktree: %s", wt.planFile)
		}
		return fmt.Errorf("resume worktree: stat plan file: %w", err)
	}
	if planInfo.IsDir() {
		return fmt.Errorf("resume worktree: plan path is a directory: %s", wt.planFile)
	}
	return nil
}

// resolveWorktreePlanFile maps an absolute plan path from the main repo into a worktree.
// It resolves symlinks on the plan path to match the repo root (macOS: /tmp -> /private/tmp),
// then makes the path relative to the main root and joins it to the worktree root.
// Falls back to the original path if any step fails or the path is not absolute.
func resolveWorktreePlanFile(planFile, repoRoot, worktreeRoot string) string {
	if !filepath.IsAbs(planFile) {
		return planFile
	}
	resolved := planFile
	if r, err := filepath.EvalSymlinks(resolved); err == nil {
		resolved = r
	}
	rel, err := filepath.Rel(repoRoot, resolved)
	if err != nil {
		return planFile
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return planFile
	}
	return filepath.Join(worktreeRoot, rel)
}

// openGitService creates a git.Service for the current directory.
// vcsCmd specifies the vcs command to use (e.g. "git" or path to a wrapper script).
func openGitService(colors *progress.Colors, vcsCmd string) (*git.Service, error) {
	svc, err := git.NewService(".", colors.Info(), vcsCmd)
	if err != nil {
		return nil, fmt.Errorf("new git service: %w", err)
	}
	return svc, nil
}

// checkClaudeDep checks that the claude command is available in PATH.
func checkClaudeDep(cfg *config.Config) error {
	claudeCmd := cfg.ClaudeCommand
	if claudeCmd == "" {
		claudeCmd = "claude"
	}
	if _, err := exec.LookPath(claudeCmd); err != nil {
		return fmt.Errorf("%s not found in PATH; install Claude Code or set claude_command in config to a compatible CLI", claudeCmd)
	}
	return nil
}

// checkCodexDep checks that the codex command is available in PATH.
// used when codex runs a phase or an external review so codex absence is reported up-front
// with a clean message rather than a cryptic exec error on the first task.
func checkCodexDep(cfg *config.Config) error {
	codexCmd := cfg.CodexCommand
	if codexCmd == "" {
		codexCmd = "codex"
	}
	if _, err := exec.LookPath(codexCmd); err != nil {
		return fmt.Errorf("%s not found in PATH; install the codex CLI or set codex_command in config", codexCmd)
	}
	return nil
}

type resolvedReviewer struct {
	Provider   string
	Model      string
	Effort     string
	MaxDropped bool
	// Spec is the model[:effort] remainder as configured, before provider defaults fill
	// Model and Effort; empty for an automatically selected reviewer.
	Spec string
}

func (r resolvedReviewer) modelSpec() string {
	switch {
	case r.Model == "" && r.Effort == "":
		return ""
	case r.Effort == "":
		return r.Model
	default:
		return r.Model + ":" + r.Effort
	}
}

// externalReviewSelection is the resolved ordered external-review chain used
// by dependency checks, startup metadata, and processor setup. Reviewers always
// contain concrete providers; legacy auto/none state is kept as selection metadata.
type externalReviewSelection struct {
	Reviewers              []resolvedReviewer
	Resolved               bool
	AutoSelected           bool
	Explicit               bool
	DisabledByCodexEnabled bool
	DisabledByMissing      bool
}

func (s externalReviewSelection) modelSpec() string {
	if reviewer, ok := s.firstReviewer(); ok {
		return reviewer.modelSpec()
	}
	return ""
}

// chainLabel formats the complete external-review sequence for metadata that
// can represent a reviewer chain in one field. Empty selections retain the
// legacy "none" label; callers that previously omitted disabled review should
// continue to gate on the selection state before using it.
func (s externalReviewSelection) chainLabel() string {
	if len(s.Reviewers) == 0 {
		return config.ExternalReviewToolNone
	}

	labels := make([]string, 0, len(s.Reviewers))
	for _, reviewer := range s.Reviewers {
		label := reviewer.Provider
		if model := reviewer.modelSpec(); model != "" {
			label += " (" + model + ")"
		}
		labels = append(labels, label)
	}
	return strings.Join(labels, " → ")
}

// flagValue renders the chain as the comma-separated provider[:model[:effort]] value
// --external-reviewers accepts, from each reviewer's spec as configured: the resolved
// model and effort carry provider defaults, which a replay would freeze into an explicit
// choice. A chain with a custom reviewer renders empty: its script lives in
// custom_review_script, so the flag alone cannot replay it.
func (s externalReviewSelection) flagValue() string {
	entries := make([]string, 0, len(s.Reviewers))
	for _, reviewer := range s.Reviewers {
		if reviewer.Provider == config.ExternalReviewToolCustom {
			return ""
		}
		entry := reviewer.Provider
		if reviewer.Spec != "" {
			entry += ":" + reviewer.Spec
		}
		entries = append(entries, entry)
	}
	return strings.Join(entries, ",")
}

// bannerLabel renders the chain for the startup banner as "<provider> <model>[:effort]"
// entries in run order, or the disabled selection's reason when no reviewer runs.
func (s externalReviewSelection) bannerLabel() string {
	if len(s.Reviewers) == 0 {
		return s.providerLabel()
	}
	labels := make([]string, 0, len(s.Reviewers))
	for _, reviewer := range s.Reviewers {
		if reviewer.Provider == config.ExternalReviewToolCustom {
			labels = append(labels, reviewer.Provider)
			continue
		}
		labels = append(labels, reviewer.Provider+" "+modelEffortLabel("default", reviewer.Model, reviewer.Effort))
	}
	label := strings.Join(labels, ", ")
	if s.AutoSelected {
		label += " (auto-selected)"
	}
	return label
}

func (s externalReviewSelection) firstReviewer() (resolvedReviewer, bool) {
	if len(s.Reviewers) == 0 {
		return resolvedReviewer{}, false
	}
	return s.Reviewers[0], true
}

// processorTool returns the provider processor.Config receives as ExternalReviewTool. An
// empty selection is spelled none, not left empty: the processor reads an empty tool as auto
// and re-selects a reviewer, which --external-only does even with codex_enabled off, so an
// explicitly emptied chain would still run one.
func (s externalReviewSelection) processorTool() string {
	if reviewer, ok := s.firstReviewer(); ok {
		return reviewer.Provider
	}
	return config.ExternalReviewToolNone
}

func (s externalReviewSelection) providerLabel() string {
	if s.DisabledByCodexEnabled {
		return config.ExternalReviewToolNone + " (auto disabled by codex_enabled=false)"
	}
	if s.DisabledByMissing {
		return config.ExternalReviewToolNone + " (auto-selected reviewer unavailable)"
	}
	reviewer, ok := s.firstReviewer()
	if !ok {
		return config.ExternalReviewToolNone
	}
	label := reviewer.Provider
	if s.AutoSelected {
		label += " (auto-selected)"
	}
	return label
}

// taskProvider returns the provider resolved for the task phase, claude when none was
// resolved.
func taskProvider(cfg *config.Config) string {
	if cfg != nil && cfg.TaskProvider == config.ExecutorCodex {
		return config.ExternalReviewToolCodex
	}
	return config.ExternalReviewToolClaude
}

// reviewerBaseProvider returns the phase the automatic external reviewer is chosen against,
// and that phase's provider: the task phase's, except in the review-only modes, which run no
// task phase and whose review provider evaluates the findings. Keying those modes off the
// task spec would pick the review provider as reviewer, so one model reviews and evaluates.
// The matching-reviewer warning compares against the same provider.
func reviewerBaseProvider(cfg *config.Config, mode processor.Mode) (phase, provider string) {
	if mode != processor.ModeReview && mode != processor.ModeCodexOnly {
		return "task", taskProvider(cfg)
	}
	if cfg != nil && cfg.ReviewProvider == config.ExecutorCodex {
		return "review", config.ExternalReviewToolCodex
	}
	return "review", config.ExternalReviewToolClaude
}

// resolveExternalReviewSelection resolves the reviewer chain and validates it. The
// validation is a wrapper rather than a line inside resolveReviewerChain because that
// function returns from several branches - the configured chain, the automatic reviewer,
// the disabled modes - and an effort left unchecked on any of them reaches the reviewer
// process and fails there, after the task phase has already run.
func resolveExternalReviewSelection(cfg *config.Config, mode processor.Mode) (externalReviewSelection, error) {
	selection, err := resolveReviewerChain(cfg, mode)
	if err != nil {
		return externalReviewSelection{}, err
	}
	if effortErr := validateReviewerEfforts(selection); effortErr != nil {
		return externalReviewSelection{}, effortErr
	}
	if providerErr := validateReviewerProviders(selection, cfg); providerErr != nil {
		return externalReviewSelection{}, providerErr
	}
	return selection, nil
}

// resolveReviewerChain applies reviewer defaults after CLI and config merging. ModeCodexOnly
// deliberately bypasses the codex_enabled gate because the user explicitly requested the
// external-review pipeline.
func resolveReviewerChain(cfg *config.Config, mode processor.Mode) (externalReviewSelection, error) {
	if cfg == nil {
		return externalReviewSelection{Resolved: true}, nil
	}
	// modes that never run a review phase must not require reviewer binaries: --gen-agents
	// only writes agent files, so a configured reviewer missing from PATH is irrelevant to it.
	if mode == processor.ModeTasksOnly || mode == processor.ModeGenAgents {
		return externalReviewSelection{Resolved: true}, nil
	}

	if cfg.ExternalReviewersSet {
		specs, err := config.ParseExternalReviewers(cfg.ExternalReviewers)
		if err != nil {
			return externalReviewSelection{}, fmt.Errorf("parse external_reviewers: %w", err)
		}
		selection := externalReviewSelection{Resolved: true, Explicit: true, Reviewers: make([]resolvedReviewer, 0, len(specs))}
		for _, spec := range specs {
			model, effort, maxDropped := processor.ResolveExternalReviewerModelEffort(spec.Provider, spec.ModelSpec)
			selection.Reviewers = append(selection.Reviewers, resolvedReviewer{
				Provider: spec.Provider, Model: model, Effort: effort, MaxDropped: maxDropped, Spec: spec.ModelSpec,
			})
		}
		return selection, nil
	}

	// with no chain configured, the reviewer is picked automatically: the provider other
	// than reviewerBaseProvider's, at its dynamic default model
	selection := externalReviewSelection{Resolved: true, AutoSelected: true}
	if !cfg.CodexEnabled && mode != processor.ModeCodexOnly {
		selection.DisabledByCodexEnabled = true
		return selection, nil
	}
	provider := config.ExternalReviewToolCodex
	if _, base := reviewerBaseProvider(cfg, mode); base == config.ExternalReviewToolCodex {
		provider = config.ExternalReviewToolClaude
	}
	model, effort, maxDropped := processor.ResolveExternalReviewerModelEffort(provider, "")
	selection.Reviewers = []resolvedReviewer{{Provider: provider, Model: model, Effort: effort, MaxDropped: maxDropped}}
	return selection, nil
}

func printExternalReviewWarnings(selection externalReviewSelection, cfg *config.Config, mode processor.Mode, w io.Writer) {
	if w == nil || cfg == nil {
		return
	}
	basePhase, baseProvider := reviewerBaseProvider(cfg, mode)
	warnedBaseMatch := make(map[string]bool)
	maxDroppedWarned := false
	for _, reviewer := range selection.Reviewers {
		if selection.Explicit && reviewer.Provider == baseProvider &&
			(reviewer.Provider == config.ExternalReviewToolClaude || reviewer.Provider == config.ExternalReviewToolCodex) &&
			!warnedBaseMatch[reviewer.Provider] {
			fmt.Fprintf(w, "warning: external reviewer %q matches the %s provider; cross-model review signal will be weaker\n",
				reviewer.Provider, basePhase)
			warnedBaseMatch[reviewer.Provider] = true
		}
		if reviewer.MaxDropped && !maxDroppedWarned {
			fmt.Fprintln(w, "warning: codex does not support 'max' reasoning effort for external review; ignoring (valid: low, medium, high, xhigh)")
			maxDroppedWarned = true
		}
	}
}

// modePhaseProviders returns the distinct providers of the phases the mode can run, in
// plan, task, review order. Plan creation can continue into a full run, so it needs all
// three; review covers external-findings evaluation, finalize, and report too.
func modePhaseProviders(cfg *config.Config, mode processor.Mode) []string {
	var providers []string
	add := func(provider string) {
		if provider != config.ExecutorCodex {
			provider = config.ExternalReviewToolClaude
		}
		if !slices.Contains(providers, provider) {
			providers = append(providers, provider)
		}
	}
	switch mode {
	case processor.ModePlan:
		add(cfg.PlanProvider)
		add(cfg.TaskProvider)
		add(cfg.ReviewProvider)
	case processor.ModeTasksOnly, processor.ModeGenAgents:
		add(cfg.TaskProvider)
	case processor.ModeReview, processor.ModeCodexOnly:
		add(cfg.ReviewProvider)
	default:
		add(cfg.TaskProvider)
		add(cfg.ReviewProvider)
	}
	return providers
}

// checkExecutionDeps verifies the binary of every distinct phase provider the mode runs,
// each once, and then the selected external providers. Every missing phase binary is
// reported, not only the first. A missing auto-selected reviewer is the one startup case
// that degrades to no external review; explicit selections remain hard errors.
func checkExecutionDeps(cfg *config.Config, mode processor.Mode, selection externalReviewSelection, warnW io.Writer) (externalReviewSelection, error) {
	var phaseErrs []error
	for _, provider := range modePhaseProviders(cfg, mode) {
		if provider == config.ExecutorCodex {
			phaseErrs = append(phaseErrs, checkCodexDep(cfg))
		} else {
			phaseErrs = append(phaseErrs, checkClaudeDep(cfg))
		}
	}
	if phaseErr := errors.Join(phaseErrs...); phaseErr != nil {
		return selection, phaseErr
	}

	checked := make(map[string]bool)
	for _, reviewer := range selection.Reviewers {
		if checked[reviewer.Provider] {
			continue
		}
		checked[reviewer.Provider] = true
		var externalErr error
		switch reviewer.Provider {
		case config.ExternalReviewToolClaude:
			externalErr = checkClaudeDep(cfg)
		case config.ExternalReviewToolCodex:
			externalErr = checkCodexDep(cfg)
		case config.ExternalReviewToolCustom:
			if strings.TrimSpace(cfg.CustomReviewScript) == "" {
				externalErr = errors.New("custom external reviewer requires custom_review_script")
			}
		}
		if externalErr == nil {
			continue
		}
		if !selection.AutoSelected {
			return selection, externalErr
		}
		if warnW != nil {
			fmt.Fprintf(warnW, "warning: automatically selected external reviewer unavailable (%v); disabling external review for this run\n", externalErr)
		}
		selection.Reviewers = nil
		selection.DisabledByMissing = true
		break
	}
	return selection, nil
}

// isWatchOnlyMode returns true if running in watch-only mode.
// watch-only mode runs the web dashboard without executing any plan.
func isWatchOnlyMode(o opts, configWatchDirs []string) bool {
	return o.Serve && o.PlanFile == "" && o.PlanDescription == "" && (len(o.Watch) > 0 || len(configWatchDirs) > 0)
}

// mayBeWatchOnlyMode reports whether config loading is needed to distinguish a dashboard-only
// invocation from a normal run. Bare --serve can still be a normal run when no watch dirs exist.
func mayBeWatchOnlyMode(o opts) bool {
	return o.Serve && o.PlanFile == "" && o.PlanDescription == ""
}

// runWatchOnly starts the web dashboard in watch-only mode without plan execution.
func runWatchOnly(ctx context.Context, o opts, cfg *config.Config, colors *progress.Colors) error {
	dirs := web.ResolveWatchDirs(o.Watch, cfg.WatchDirs)
	dashboard := web.NewDashboard(web.DashboardConfig{
		Port:   o.Port,
		Host:   o.Host,
		Colors: colors,
	}, nil)
	if watchErr := dashboard.RunWatchOnly(ctx, dirs); watchErr != nil {
		return fmt.Errorf("run watch-only mode: %w", watchErr)
	}
	return nil
}

// determineMode returns the execution mode based on CLI flags.
func determineMode(o opts) processor.Mode {
	switch {
	case o.GenAgents:
		return processor.ModeGenAgents
	case o.PlanDescription != "":
		return processor.ModePlan
	case o.TasksOnly:
		return processor.ModeTasksOnly
	case o.ExternalOnly:
		return processor.ModeCodexOnly
	case o.Review:
		return processor.ModeReview
	default:
		return processor.ModeFull
	}
}

// worktreeIgnoredWarning explains why review-only modes do not create an isolated worktree.
func worktreeIgnoredWarning(o opts, mode processor.Mode) string {
	if !o.Worktree || (mode != processor.ModeReview && mode != processor.ModeCodexOnly) {
		return ""
	}

	var flag string
	switch mode {
	case processor.ModeReview:
		if !o.Review {
			return ""
		}
		flag = "--review"
	case processor.ModeCodexOnly:
		if !o.ExternalOnly {
			return ""
		}
		flag = "--external-only"
	default:
		return ""
	}
	return fmt.Sprintf("warning: --worktree is ignored by %s; review modes run in the current checkout and create no branch or worktree", flag)
}

func printWorktreeIgnoredWarning(w io.Writer, o opts, mode processor.Mode) {
	if warning := worktreeIgnoredWarning(o, mode); warning != "" {
		fmt.Fprintln(w, warning)
	}
}

// modeRequiresBranch returns true if the mode requires creating a feature branch.
// ModeFull and ModeTasksOnly both execute tasks that make commits, requiring a branch.
func modeRequiresBranch(mode processor.Mode) bool {
	return mode == processor.ModeFull || mode == processor.ModeTasksOnly
}

// modeCreatesBranch reports whether the run eventually creates a branch, which is what decides
// if --base-ref needs branch-base resolution outside worktree mode. plan mode counts even though
// plan creation itself runs in place: it hands off to an implementation run once the plan exists.
func modeCreatesBranch(mode processor.Mode) bool {
	return modeRequiresBranch(mode) || mode == processor.ModePlan
}

// makePauseHandler returns a context-aware pause handler for task loop breaks.
// on break, prints a message and waits for Enter to resume or context cancellation to abort.
// stdin read runs in a goroutine so the handler responds to Ctrl+C (SIGINT) promptly.
func makePauseHandler(stdin io.Reader, stdout io.Writer, titles *orca.Reporter) func(ctx context.Context) bool {
	return func(ctx context.Context) bool {
		wait := func() bool {
			fmt.Fprintln(stdout, "\nsession interrupted. press Enter to continue, Ctrl+C to abort")

			resultCh := make(chan bool, 1)
			go func() {
				buf := make([]byte, 1)
				n, _ := stdin.Read(buf) // blocks until Enter or EOF
				resultCh <- n > 0       // true = Enter (resume), false = EOF (abort)
			}()

			select {
			case resume := <-resultCh:
				return resume
			case <-ctx.Done():
				return false
			}
		}
		return titles.WithInputWait(wait)
	}
}

// shouldMovePlan returns true when a completed plan file should be moved to the
// completed/ directory: plan file is set, mode requires a branch, and the user
// has not opted out via move_plan_on_completion=false.
func shouldMovePlan(req executePlanRequest) bool {
	return req.PlanFile != "" && modeRequiresBranch(req.Mode) && req.Config.MovePlanOnCompletion
}

// archivesOnRunBranch reports whether the completed plan is archived through the run's own Git
// service and plan copy: a chain, whose successors start from the archived tip, and a detached run,
// which never commits into the invoking checkout. Any other worktree run archives there.
func archivesOnRunBranch(req executePlanRequest) bool {
	return len(req.ChainPlanFiles) > 1 || req.ArchiveOnRunBranch
}

// knownEfforts lists the reasoning-effort levels loopai understands in a model[:effort]
// spec. "max" is claude-only, but it is accepted here for both executors because codex
// already drops it with a dedicated warning; re-reporting it as unknown would turn a
// deliberate downgrade into a hard failure.
var knownEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// phaseModelSpec is one explicitly set plan, task, or review spec and the option names
// an error reports it under.
type phaseModelSpec struct{ flag, value string }

// explicitPhaseSpecs returns the resolved plan, task, and review specs. Inherited values
// are deliberately not listed: an unset plan_model or review_model takes task_model
// whole, so a bad task_model is reported once, under its own name.
func explicitPhaseSpecs(o opts, cfg *config.Config) []phaseModelSpec {
	return []phaseModelSpec{
		{"--plan-model / plan_model", resolveSpec(o.PlanModel, cfg.PlanModel)},
		{"--task-model / task_model", resolveSpec(o.TaskModel, cfg.TaskModel)},
		{"--review-model / review_model", resolveSpec(o.ReviewModel, cfg.ReviewModel)},
	}
}

// validateModelSpecs rejects plan, task, and review specs the executor cannot accept.
// Validation runs on the resolved spec, so a CLI flag overriding a bad config value
// passes exactly as the executors would see it.
func validateModelSpecs(o opts, cfg *config.Config) error {
	for _, spec := range explicitPhaseSpecs(o, cfg) {
		if err := validateModelSpec(spec.flag, spec.value, cfg); err != nil {
			return err
		}
	}
	return nil
}

// validateModelSpec checks one provider[:model[:effort]] value in a single pass: grammar,
// provider, effort, and provider/model consistency. An empty spec means the defaults and
// is left alone. A recognizable model belonging to the other provider (codex:opus) is
// rejected unless that provider's command is a wrapper, which defines its own model names.
func validateModelSpec(flag, spec string, cfg *config.Config) error {
	if spec == "" {
		return nil
	}
	parsed, err := config.ParseProviderSpec(spec)
	if err != nil {
		return fmt.Errorf("%s %w", flag, missingProviderHint(spec, cfg, err))
	}
	if parsed.Provider == config.ExternalReviewToolCustom {
		return fmt.Errorf("%s %q names the custom provider, which is valid only in external_reviewers; "+
			"expected claude or codex", flag, spec)
	}
	if err := effortInModelSegment(fmt.Sprintf("%s value %q", flag, spec), parsed.Provider, parsed.Model); err != nil {
		return err
	}
	if err := validateEffort(fmt.Sprintf("%s value %q", flag, spec), parsed.Effort); err != nil {
		return err
	}
	if !isRealProviderCommand(cfg, parsed.Provider) {
		return nil
	}
	if model := config.ModelProvider(parsed.Model); model != "" && model != parsed.Provider {
		return fmt.Errorf("%s %q names a %s model under the %s provider", flag, spec, model, parsed.Provider)
	}
	return nil
}

// missingProviderHint rewords a parse error whose suggested rewrite would mislead. An
// effort-only spec (":high") has no model to take a provider from, and under a wrapper
// claude_command every unprefixed spec used to run through that wrapper whatever its model,
// so the rewrite inferred from the model name would move the phase off the wrapper.
func missingProviderHint(spec string, cfg *config.Config, err error) error {
	trimmed := strings.TrimSpace(spec)
	switch {
	case errors.Is(err, config.ErrMissingProvider) && strings.HasPrefix(trimmed, ":") && strings.Count(trimmed, ":") == 1:
		// the old ":effort" form: an empty model segment keeps the provider's default model
		return fmt.Errorf("%q is %w; write %q or %q", trimmed, config.ErrMissingProvider, "claude:"+trimmed, "codex:"+trimmed)
	case (errors.Is(err, config.ErrMissingProvider) || errors.Is(err, config.ErrUnknownProvider)) &&
		strings.Count(trimmed, ":") < 2 && !cfg.IsRealClaudeCommand():
		return fmt.Errorf("%q is %w; write %q to keep running it through claude_command %q",
			trimmed, config.ErrMissingProvider, "claude:"+trimmed, cfg.ClaudeCommand)
	default:
		return err
	}
}

// effortInModelSegment rejects a reasoning effort written where the model goes: "codex:high"
// parses as model "high", the likeliest slip when migrating the old effort-only ":high" form,
// and it would otherwise reach the provider CLI as --model high after hours of setup.
func effortInModelSegment(label, provider, model string) error {
	if !isKnownEffort(model) {
		return nil
	}
	return fmt.Errorf("%s puts reasoning effort %q in the model segment; write %q to keep the provider's default model",
		label, model, provider+"::"+model)
}

// isRealProviderCommand reports whether the provider's configured command is the real
// CLI rather than a wrapper, which maps model names of its own.
func isRealProviderCommand(cfg *config.Config, provider string) bool {
	switch provider {
	case config.ExternalReviewToolClaude:
		return cfg.IsRealClaudeCommand()
	case config.ExternalReviewToolCodex:
		return cfg.IsRealCodexCommand()
	default:
		return false
	}
}

// specProvider returns the provider of a valid spec, or claude for an unset one: an unset
// task_model means claude by default, not by inference.
func specProvider(spec string) string {
	parsed, err := config.ParseProviderSpec(spec)
	if err != nil {
		return config.ExternalReviewToolClaude
	}
	return parsed.Provider
}

// validateEffort rejects a reasoning effort loopai does not recognize. An empty effort
// means the executor default and is always allowed.
func validateEffort(label, effort string) error {
	if effort == "" {
		return nil
	}
	if !isKnownEffort(effort) {
		return fmt.Errorf("%s has unknown reasoning effort %q (valid: %s)",
			label, effort, strings.Join(knownEfforts, ", "))
	}
	return nil
}

// isKnownEffort reports whether value names a reasoning effort, case-insensitively.
func isKnownEffort(value string) bool {
	return slices.ContainsFunc(knownEfforts, func(known string) bool { return strings.EqualFold(known, value) })
}

// validateReviewerEfforts rejects an unknown reasoning effort in a resolved external
// reviewer, and an effort written in its model segment. ParseExternalReviewers checks the separator count and the provider name but
// never the effort value, so a typo travels all the way to the reviewer process and fails
// there - after the task phase, and only for that one reviewer in the chain.
func validateReviewerEfforts(selection externalReviewSelection) error {
	for i, reviewer := range selection.Reviewers {
		label := fmt.Sprintf("external reviewer entry %d (%s)", i+1, reviewer.Provider)
		if err := effortInModelSegment(label, reviewer.Provider, reviewer.Model); err != nil {
			return err
		}
		if err := validateEffort(label, reviewer.Effort); err != nil {
			return err
		}
	}
	return nil
}

// validateReviewerProviders checks model names against each reviewer's explicit provider.
// Custom reviewers and wrapper commands define their own model names and are left alone.
func validateReviewerProviders(selection externalReviewSelection, cfg *config.Config) error {
	for i, reviewer := range selection.Reviewers {
		if reviewer.Provider == config.ExternalReviewToolCustom || reviewer.Provider == "" {
			continue
		}
		if !isRealProviderCommand(cfg, reviewer.Provider) {
			continue
		}
		provider := config.ModelProvider(reviewer.Model)
		if provider == "" || provider == reviewer.Provider {
			continue
		}
		// name the entry as configured: the resolved effort may be a filled-in reviewer default
		spec := reviewer.Spec
		if spec == "" {
			spec = reviewer.Model
			if reviewer.Effort != "" {
				spec += ":" + reviewer.Effort
			}
		}
		label := fmt.Sprintf("external reviewer entry %d (%s)", i+1, reviewer.Provider)
		return fmt.Errorf("%s names a %s model %q", label, provider, spec)
	}
	return nil
}

// validateFlags checks for conflicting CLI flags.
func validateFlags(o opts) error {
	// removed flags come first: combined with any other flag they would otherwise surface as
	// an unrelated conflict, and the migration message is the one the user needs
	if err := rejectRemovedFlags(o); err != nil {
		return err
	}
	// before the other modes' checks: --acp combined with any of them must read as a misuse of --acp
	if err := validateACPFlags(o); err != nil {
		return err
	}
	if err := validateCloseoutFlags(o); err != nil {
		return err
	}
	// before the detach checks: --attach --detach must read as a combination of commands, not as a
	// launch that lacks its plan
	if err := validateRunCommandFlags(o); err != nil {
		return err
	}
	if err := validateDetachFlags(o); err != nil {
		return err
	}
	// before the chain checks, which stat every chain entry: a chain is refused by flag alone
	if err := validateJournalDirFlags(o); err != nil {
		return err
	}
	if err := validatePlanChain(o); err != nil {
		return err
	}
	if o.PlanDescription != "" && o.PlanFile != "" {
		return errors.New("--plan flag conflicts with plan file argument; use one or the other")
	}
	if err := validateGenAgentsFlags(o); err != nil {
		return err
	}
	if err := validateCommitFlags(o); err != nil {
		return err
	}
	if o.Wait < 0 {
		return fmt.Errorf("--wait must be non-negative, got %s", o.Wait)
	}
	if o.SessionTimeout < 0 {
		return fmt.Errorf("--session-timeout must be non-negative, got %s", o.SessionTimeout)
	}
	if o.IdleTimeout < 0 {
		return fmt.Errorf("--idle-timeout must be non-negative, got %s", o.IdleTimeout)
	}
	// --pass-claude-md is checked by resolvePhaseProviders, which runs after the config-file
	// merge so that a codex provider set in config is also honored.
	return nil
}

// rejectRemovedFlags turns every removed flag into an error naming what to write instead.
// the flags are still declared, hidden, because go-flags would otherwise answer with a bare
// "unknown flag"; run calls this through validateFlags, before config loading and dependency
// checks, so a machine without the codex binary still receives the migration message.
func rejectRemovedFlags(o opts) error {
	var errs []error
	if o.Codex {
		errs = append(errs, errors.New("--codex was removed; set the provider in the model spec instead, "+
			"e.g. --task-model codex:gpt-6.2-astra:medium"))
	}
	if o.CodexOnly {
		errs = append(errs, errors.New("--codex-only was removed; use --external-only instead"))
	}
	if o.externalReviewToolSet || o.externalReviewModelSet {
		errs = append(errs, removedExternalReviewFlagsError(o))
	}
	if o.T3 {
		errs = append(errs, errors.New("--t3 was removed; show a run in a T3 thread with "+
			"loopai --detach --t3-thread <thread-id> or the loopai-t3 skill"))
	}
	if o.NoT3 {
		errs = append(errs, errors.New("--no-t3 was removed; omit it, loopai reports to T3 only with --t3-thread"))
	}
	if o.t3ProgressThreadSet || o.T3ProgressThread != "" {
		errs = append(errs, errors.New("--t3-progress-thread was removed; use loopai --detach --t3-thread <thread-id>"))
	}
	if o.t3LaunchSet || o.T3Launch != "" {
		errs = append(errs, errors.New("--t3-launch was removed; use the loopai-t3 skill "+
			"(a terminal in this thread or a new loopai thread)"))
	}
	return errors.Join(errs...)
}

// removedExternalReviewFlagsError folds --external-review-tool and --external-review-model into
// the single --external-reviewers entry they described, so the error carries a ready rewrite.
func removedExternalReviewFlagsError(o opts) error {
	var used []string
	if o.externalReviewToolSet {
		used = append(used, "--external-review-tool")
	}
	if o.externalReviewModelSet {
		used = append(used, "--external-review-model")
	}
	removed := strings.Join(used, " and ") + " was removed"
	if len(used) > 1 {
		removed = strings.Join(used, " and ") + " were removed"
	}

	tool, model := strings.TrimSpace(o.ExternalReviewTool), strings.TrimSpace(o.ExternalReviewModel)
	if !o.externalReviewToolSet || tool == config.ExternalReviewToolAuto {
		tool = config.ModelProvider(model)
	}
	switch tool {
	case config.ExternalReviewToolNone:
		return fmt.Errorf("%s; disable external review with --external-reviewers=", removed)
	case config.ExternalReviewToolCustom:
		return fmt.Errorf("%s; use --external-reviewers=custom instead", removed)
	case config.ExternalReviewToolClaude, config.ExternalReviewToolCodex:
		entry := tool
		if model != "" {
			entry += ":" + model
		}
		return fmt.Errorf("%s; use --external-reviewers=%s instead", removed, entry)
	}
	if o.ExternalReviewTool == config.ExternalReviewToolAuto && model == "" {
		return fmt.Errorf("%s; omit it to keep the automatic reviewer, "+
			"or name reviewers with --external-reviewers=<provider>[:model[:effort]]", removed)
	}
	return fmt.Errorf("%s; use --external-reviewers=<provider>[:model[:effort]] instead, "+
		"e.g. --external-reviewers=codex:gpt-6.2-astra:high", removed)
}

// validatePlanChain rejects chain-only incompatibilities and verifies every input before any
// config, git service, branch, or worktree is created. Single-plan invocations retain the existing
// selector-driven validation path.
func validatePlanChain(o opts) error {
	if len(o.PlanFiles) <= 1 {
		return nil
	}
	for _, conflict := range []struct {
		flag string
		set  bool
	}{
		{"--branch", o.Branch != ""},
		{"--serve", o.Serve},
		{"--plan", o.PlanDescription != ""},
		{"--review", o.Review},
		{"--external-only", o.ExternalOnly},
	} {
		if conflict.set {
			return fmt.Errorf("%s cannot be combined with a plan chain", conflict.flag)
		}
	}
	completedPrefix := 0
	if root, err := os.Getwd(); err == nil {
		completedPrefix = checkpointCompletedPrefix(root, o)
	}
	seenFiles := make([]os.FileInfo, 0, len(o.PlanFiles))
	seenFileNames := make([]string, 0, len(o.PlanFiles))
	seenBranches := make(map[string]string, len(o.PlanFiles))
	for planIndex, planFile := range o.PlanFiles {
		if planIndex >= completedPrefix {
			if reason := planFileRefusal(planFile); reason != "" {
				return errors.New(reason)
			}
			info, err := os.Stat(planFile)
			if err != nil {
				return fmt.Errorf("inspect plan file %q: %w", planFile, err)
			}
			for i, previousInfo := range seenFiles {
				if os.SameFile(previousInfo, info) {
					return fmt.Errorf("plan chain contains duplicate file %q (same file as %q)", planFile, seenFileNames[i])
				}
			}
			seenFiles = append(seenFiles, info)
			seenFileNames = append(seenFileNames, planFile)
		}

		branchName := plan.ExtractBranchName(planFile)
		branchKey := strings.ToLower(branchName)
		if previous, exists := seenBranches[branchKey]; exists {
			return fmt.Errorf("plan chain entries %q and %q resolve to the same branch %q", previous, planFile, branchName)
		}
		seenBranches[branchKey] = planFile
	}
	return nil
}

// validateJournalDirFlags keeps --journal-dir to what it supports: exactly one plan, in full or
// tasks-only mode, executed in the current checkout by this process. A host spawns the run and reads
// the directory, so every mode that runs elsewhere (a worktree, a detached process, another cmux
// workspace), runs no plan, or runs several is refused. It checks the flags only and touches no file;
// prepareJournalDir inspects the directory itself.
func validateJournalDirFlags(o opts) error {
	if !o.journalDirSet && o.JournalDir == "" {
		return nil
	}
	if strings.TrimSpace(o.JournalDir) == "" {
		return errors.New("--journal-dir requires a directory")
	}
	for _, conflict := range []struct {
		flag string
		set  bool
	}{
		{"--worktree", o.Worktree},
		{"--commit", o.Commit},
		{"--review", o.Review},
		{"--external-only", o.ExternalOnly},
		{"--plan", o.PlanDescription != ""},
		{"--gen-agents", o.GenAgents},
		{"--serve", o.Serve},
		{"--watch", len(o.Watch) > 0},
		{"--detach", o.Detach},
		{"--detached-run", o.detachedRunSet || o.DetachedRun != ""},
		{"--cmux-workspace", o.CmuxWorkspace != ""},
		{"--acp", o.ACP},
		{"--init", o.Init},
		{"--reset", o.Reset},
		{"--dump-defaults", o.DumpDefaults != ""},
		{"--clear", o.Clear},
		{"--merge", mergeRequested(o)},
		{"--pr", prRequested(o)},
		{"--report", reportRequested(o)},
		{"--attach", o.Attach},
		{"--runs", o.Runs},
		{"--stop", o.Stop},
	} {
		if conflict.set {
			return fmt.Errorf("--journal-dir cannot be combined with %s", conflict.flag)
		}
	}
	if len(o.PlanFiles) > 1 {
		return errors.New("--journal-dir takes exactly one plan; plan chains are not supported")
	}
	if len(o.extraArgs) > 0 {
		return fmt.Errorf("--journal-dir takes exactly one plan argument, got %d", len(o.extraArgs)+1)
	}
	if strings.TrimSpace(o.PlanFile) == "" {
		return errors.New("--journal-dir requires a plan file argument")
	}
	return nil
}

// validateGenAgentsFlags keeps --gen-agents standalone: it neither executes a plan
// nor runs any review phase, so combining it with execution modes is a user error
// rather than something to silently ignore.
func validateGenAgentsFlags(o opts) error {
	if !o.GenAgents {
		return nil
	}
	if o.PlanFile != "" {
		return errors.New("--gen-agents cannot be combined with a plan file argument")
	}
	conflicts := []struct {
		flag string
		set  bool
	}{
		{"--plan", o.PlanDescription != ""},
		{"--review", o.Review},
		{"--external-only", o.ExternalOnly},
		{"--tasks-only", o.TasksOnly},
		{"--worktree", o.Worktree},
		{"--commit", o.Commit},
		{"--init", o.Init},
		{"--reset", o.Reset},
		{"--dump-defaults", o.DumpDefaults != ""},
		// watch-only routing is decided before the gen-agents branch, so without these
		// two entries "--gen-agents --serve" would silently start the dashboard instead
		{"--serve", o.Serve},
		{"--watch", len(o.Watch) > 0},
	}
	for _, conflict := range conflicts {
		if conflict.set {
			return fmt.Errorf("--gen-agents cannot be combined with %s", conflict.flag)
		}
	}
	return nil
}

// runPreConfigCommand routes the standalone commands that load config themselves, before run loads
// it in the invoking directory: the hidden detached-run child, which first takes its run's lifetime
// lock and answers its launcher, so a config error becomes the attempt's recorded failure, and --acp,
// whose sessions each have a cwd of their own and whose probes must not read config at all. It also
// refuses the --detach launcher inside an agent sandbox before config loading writes anything; the
// launcher itself runs after config.
func runPreConfigCommand(ctx context.Context, o opts) (bool, error) {
	switch {
	case o.DetachedRun != "":
		return true, runDetachedChild(ctx, o)
	case o.ACP:
		return true, runACPCommand(ctx)
	case o.Detach:
		if err := refuseDetachInSandbox(os.Getenv); err != nil {
			return true, err
		}
	}
	return false, nil
}

// runConfiguredStandaloneCommand routes the standalone commands that need loaded config but no
// executor or notification dependencies: the --detach launcher, whose child records the launch
// history, the --runs listing and --stop, and git close-out. --attach is routed by run itself,
// before the interrupt watcher.
func runConfiguredStandaloneCommand(ctx context.Context, o opts, cfg *config.Config, colors *progress.Colors) (bool, error) {
	switch {
	case o.Detach:
		return true, runDetachCommand(ctx, o, cfg, detachIO{args: os.Args[1:], stdout: os.Stdout, stderr: os.Stderr,
			colors: colors})
	case o.Runs:
		return true, runRunsCommand(cfg.VcsCommand, os.Stdout)
	case o.Stop:
		return true, runStopCommand(ctx, cfg.VcsCommand, o.PlanFile, colors, os.Stdout)
	case closeoutRequested(o):
		return true, runCloseoutCommand(ctx, o, cfg, colors)
	}
	return false, nil
}

// passThroughValue is the value shape a forwarded model or reviewer flag may take, matching the
// loopai-t3 skill's check.
var passThroughValue = regexp.MustCompile(`^[A-Za-z0-9._:,+-]+$`)

// validatePassThroughValues checks the four flags a launcher may forward to a run: every model
// and reviewer value must match passThroughValue, both model specs need a claude or codex provider
// prefix, and a finalize value must be one of its modes. label prefixes each error.
func validatePassThroughValues(label string, o opts) error {
	if o.Finalize != "" && !config.IsValidFinalizeMode(o.Finalize) {
		return fmt.Errorf("%s: invalid --finalize value %q (none, sync, pr, or merge)", label, o.Finalize)
	}
	for _, value := range []struct{ flag, value string }{
		{"--task-model", o.TaskModel}, {"--review-model", o.ReviewModel}, {"--external-reviewers", o.ExternalReviewers},
	} {
		if value.value != "" && !passThroughValue.MatchString(value.value) {
			return fmt.Errorf("%s: invalid %s value %q", label, value.flag, value.value)
		}
	}
	for _, value := range []struct{ flag, value string }{{"--task-model", o.TaskModel}, {"--review-model", o.ReviewModel}} {
		if value.value == "" {
			continue
		}
		if spec, err := config.ParseProviderSpec(value.value); err != nil || spec.Provider == config.ExternalReviewToolCustom {
			return fmt.Errorf("%s: %s %q needs a claude or codex provider prefix (provider[:model[:effort]])", label, value.flag, value.value)
		}
	}
	return nil
}

func validateCommitFlags(o opts) error {
	if !o.Commit {
		return nil
	}
	if o.Review || o.ExternalOnly {
		return errors.New("--commit is only supported for full, --tasks-only, or --plan worktree execution")
	}
	return nil
}

func hasExecutionMode(o opts) bool {
	if o.executionModeSet {
		return true
	}
	for _, set := range []bool{
		o.PlanFile != "", o.MaxIterations != 0, o.MaxExternalIterations != 0,
		o.ReviewPatience != 0, o.PlanModel != "", o.TaskModel != "", o.ReviewModel != "",
		o.ClaudeCommand != "", o.ClaudeArgs != "", o.CodexArgs != "",
		o.ExternalReviewers != "", o.CustomReviewScript != "",
		o.PlanDescription != "", o.Review, o.ExternalOnly, o.TasksOnly,
		o.BaseRef != "", o.waitSet || o.Wait != 0, o.sessionTimeoutSet || o.SessionTimeout != 0,
		o.idleTimeoutSet || o.IdleTimeout != 0, o.Finalize != "", o.SkipFinalize, o.ReviewCadence != "",
		o.PreserveAnthropicAPIKey,
		o.NoClaudeSwap, o.PassClaudeMd, o.Worktree, o.Commit, o.Branch != "",
		o.Serve, len(o.Watch) != 0, o.Init, o.Reset, o.DumpDefaults != "", o.GenAgents, o.Detach,
		o.journalDirSet || o.JournalDir != "",
	} {
		if set {
			return true
		}
	}
	return false
}

func mergeRequested(o opts) bool { return o.mergeSet || o.Merge != "" }

func prRequested(o opts) bool { return o.prSet || o.PR != "" }

func reportRequested(o opts) bool { return o.Report }

func closeoutRequested(o opts) bool { return mergeRequested(o) || prRequested(o) || reportRequested(o) }

func validateCloseoutFlags(o opts) error {
	merge, pr, report := mergeRequested(o), prRequested(o), reportRequested(o)
	if err := validateCloseoutModes(o, merge, pr, report); err != nil {
		return err
	}
	return validateCloseoutPositionals(o, merge, pr, report)
}

func validateCloseoutModes(o opts, merge, pr, report bool) error {
	execution := hasExecutionMode(o)
	if o.Clear && (merge || pr || report || execution) {
		return errors.New("--clear cannot be combined with a plan file or other mode flags")
	}
	// with --merge/--pr/--report the positional argument names the feature to close out instead of
	// selecting a plan to run, so it does not count as an execution mode for these checks.
	closeoutExecution := execution
	if merge || pr || report {
		bare := o
		bare.PlanFile = ""
		closeoutExecution = hasExecutionMode(bare)
	}
	if merge && closeoutExecution {
		return errors.New("--merge cannot be combined with other mode flags")
	}
	if pr && (merge || closeoutExecution) {
		return errors.New("--pr cannot be combined with other mode flags")
	}
	if report && (merge || pr || closeoutExecution) {
		return errors.New("--report cannot be combined with other mode flags")
	}
	return nil
}

func validateCloseoutPositionals(o opts, merge, pr, report bool) error {
	if !merge && !pr && !report || len(o.extraArgs) == 0 {
		return nil
	}
	// --merge and --pr take an optional base value only in the --merge=<base> form, so
	// "--merge <base> <feature>" parses <base> as the feature and would merge and delete it.
	// a surplus positional is the only observable trace of that mistake: reject it rather than
	// silently closing out a branch the caller never named.
	flag := "--merge"
	if pr {
		flag = "--pr"
	}
	if report {
		return fmt.Errorf("--report accepts at most one feature argument, got %d", len(o.extraArgs)+1)
	}
	return fmt.Errorf("%s accepts at most one feature argument, got %d; use %s=<base> to set the base branch",
		flag, len(o.extraArgs)+1, flag)
}

// createRunner creates a processor.Runner with the given configuration.
func createRunner(req executePlanRequest, o opts, log processor.Logger, holder *status.PhaseHolder, commandTimingHandler func(string, time.Duration)) *processor.Runner {
	externalReview := req.ExternalReview
	reviewer, enabled := externalReview.firstReviewer()
	reviewers := make([]config.ReviewerSpec, 0, len(externalReview.Reviewers))
	for _, resolved := range externalReview.Reviewers {
		reviewers = append(reviewers, config.ReviewerSpec{Provider: resolved.Provider, ModelSpec: resolved.modelSpec()})
	}
	// resolve max external iterations: CLI flag > config file > 0 (auto)
	maxExtIter := req.Config.MaxExternalIterations
	if o.MaxExternalIterations > 0 {
		maxExtIter = o.MaxExternalIterations
	}

	// resolve review patience: CLI flag > config file > 0 (disabled)
	reviewPatience := req.Config.ReviewPatience
	if o.ReviewPatience > 0 {
		reviewPatience = o.ReviewPatience
	}

	finalizeEnabled, finalizeBase := resolveFinalize(req)

	if req.LimitRecovery != nil {
		log.Print("claude-swap detected: automatic Claude account failover enabled")
	}
	r := processor.New(processor.Config{
		PlanFile:              req.PlanFile,
		ProgressPath:          log.Path(),
		Mode:                  req.Mode,
		MaxIterations:         resolveMaxIterations(o.MaxIterations, req.Config),
		MaxExternalIterations: maxExtIter,
		ReviewPatience:        reviewPatience,
		Debug:                 o.Debug,
		NoColor:               o.NoColor,
		IterationDelayMs:      req.Config.IterationDelayMs,
		TaskRetryCount:        req.Config.TaskRetryCount,
		CodexEnabled:          enabled,
		ExternalReviewTool:    externalReview.processorTool(),
		ExternalReviewModel:   reviewer.Model,
		ExternalReviewEffort:  reviewer.Effort,
		ExternalReviewers:     reviewers,
		FinalizeEnabled:       finalizeEnabled,
		FinalizeBase:          finalizeBase,
		ReportEnabled:         req.Config.ReportEnabled,
		ReviewCadence:         reviewCadenceFor(req),
		DefaultBranch:         req.BaseRef,
		TaskModel:             resolveSpec(o.TaskModel, req.Config.TaskModel),
		ReviewModel:           resolveReviewSpec(o, req.Config),
		AppConfig:             req.Config,
		LimitRecovery:         req.LimitRecovery,
		CommandTimingHandler:  commandTimingHandler,
		UsageHandler:          req.UsageHandler,
	}, log, holder)
	if req.GitSvc != nil {
		r.SetGitChecker(req.GitSvc)
		r.SetFinalizeGit(req.GitSvc)
		r.SetRunFactsSource(req.GitSvc)
	}
	return r
}

func modeUsesReviewCheckpoints(mode processor.Mode) bool {
	return mode == processor.ModeFull || mode == processor.ModeTasksOnly ||
		mode == processor.ModeReview || mode == processor.ModeCodexOnly
}

func detectClaudeSwapRecovery(o opts, cfg *config.Config, mode processor.Mode, externalReview externalReviewSelection) limits.Recovery {
	if cfg == nil || o.NoClaudeSwap || !cfg.ClaudeSwapEnabled {
		return nil
	}
	if !cfg.IsRealClaudeCommand() {
		return nil // custom stream-json compatible wrappers do not share Claude Code auth
	}
	// only the phases the mode runs count; full mode can fall into interactive plan creation
	providers := modePhaseProviders(cfg, mode)
	if mode == processor.ModeFull {
		providers = append(providers, cfg.PlanProvider)
	}
	usesClaude := slices.ContainsFunc(providers, func(provider string) bool { return provider != config.ExecutorCodex })
	for _, reviewer := range externalReview.Reviewers {
		usesClaude = usesClaude || reviewer.Provider == config.ExternalReviewToolClaude
	}
	if !usesClaude {
		return nil
	}
	recovery, ok := claudeswap.Detect(config.DefaultConfigDir())
	if !ok {
		return nil
	}
	return recovery
}

func printStartupInfo(info startupInfo, colors *progress.Colors) {
	w := info.Out
	if w == nil {
		w = color.Output
	}
	if info.Mode == processor.ModePlan {
		colors.Info().Fprintf(w, "starting interactive plan creation\n")
		colors.Info().Fprintf(w, "request: %s\n", info.PlanDescription)
		colors.Info().Fprintf(w, "branch: %s (max %d iterations)\n", info.Branch, info.MaxIterations)
		colors.Info().Fprintf(w, "progress log: %s\n", toRelPath(info.ProgressPath))
		printExecutorInfo(w, info, colors)
		if info.PreserveAnthropicAPIKey {
			colors.Warn().Fprintf(w, "auth: ANTHROPIC_API_KEY passthrough enabled\n")
		}
		colors.Info().Fprintf(w, "\n")
		return
	}

	modeStr := ""
	if info.Mode != processor.ModeFull {
		modeStr = fmt.Sprintf(" (%s mode)", info.Mode)
	}
	colors.Info().Fprintf(w, "starting loopai loop (max %d iterations)%s\n", info.MaxIterations, modeStr)
	displayMeta(w, colors, 0, info.PlanFile, info.Branch, info.ProgressPath)
	printExecutorInfo(w, info, colors)
	if info.PreserveAnthropicAPIKey {
		colors.Warn().Fprintf(w, "auth: ANTHROPIC_API_KEY passthrough enabled\n")
	}
	colors.Info().Fprintf(w, "\n")
}

// bannerLabelWidth aligns every phase value in the startup banner behind the widest label.
const bannerLabelWidth = len("external review: ")

// printExecutorInfo prints one line per phase, provider first, then the external review
// chain. Codex-only settings are indented under the first codex phase, since every
// codex phase executor shares them.
func printExecutorInfo(w io.Writer, info startupInfo, colors *progress.Colors) {
	codexDetailsPrinted := false
	for _, phase := range info.Phases {
		colors.Info().Fprintf(w, "%-*s%s\n", bannerLabelWidth, phase.Name+":", phase.label())
		if phase.Provider != config.ExecutorCodex || codexDetailsPrinted {
			continue
		}
		codexDetailsPrinted = true
		if info.CodexSandbox != "" {
			colors.Info().Fprintf(w, "  %-*s%s\n", bannerLabelWidth-2, "sandbox:", info.CodexSandbox)
		}
		if info.PassClaudeMd {
			colors.Info().Fprintf(w, "  %-*s%s\n", bannerLabelWidth-2, "claude.md:", "project CLAUDE.md passthrough enabled")
		}
	}
	printExternalReviewInfo(w, info.ExternalReview, colors)
	if info.ReviewCadence == config.ReviewCadenceTask {
		colors.Info().Fprintf(w, "%-*s%s\n", bannerLabelWidth, "review cadence:", "external review after every task")
	}
}

func printExternalReviewInfo(w io.Writer, selection externalReviewSelection, colors *progress.Colors) {
	if len(selection.Reviewers) == 0 && !selection.Resolved {
		return
	}
	colors.Info().Fprintf(w, "%-*s%s\n", bannerLabelWidth, "external review:", selection.bannerLabel())
}

// phaseBanner is one phase's resolved provider and the model and effort its executor
// receives; an empty model or effort leaves the provider CLI's own default.
type phaseBanner struct {
	Name, Provider, Model, Effort string
	MaxDropped                    bool // a claude-only "max" effort was requested for codex and dropped
}

// label renders the phase as "<provider> <model>[:effort]".
func (b phaseBanner) label() string {
	return b.Provider + " " + modelEffortLabel("default", b.Model, b.Effort)
}

// resolvePhaseBanner resolves a phase spec the way the executors do: through
// processor.ResolveModelEffort, which drops "max" for codex and keeps claude as written.
func resolvePhaseBanner(name, spec string) phaseBanner {
	parsed, err := config.ParseProviderSpec(spec)
	if err != nil {
		parsed = config.ProviderSpec{Provider: specProvider(spec)}
	}
	b := phaseBanner{Name: name, Provider: parsed.Provider}
	b.Model, b.Effort, b.MaxDropped = processor.ResolveModelEffort(parsed)
	return b
}

// modePhaseBanners resolves the banner lines for the phases the mode runs. Review covers
// external-findings evaluation, finalize, and report too, so the external-only mode
// prints it. A phase inheriting task_model whole still gets its own resolved line.
func modePhaseBanners(o opts, cfg *config.Config, mode processor.Mode) []phaseBanner {
	task := resolvePhaseBanner("task", resolveSpec(o.TaskModel, cfg.TaskModel))
	review := resolvePhaseBanner("review", resolveReviewSpec(o, cfg))
	switch mode {
	case processor.ModePlan:
		return []phaseBanner{resolvePhaseBanner("plan", resolvePlanSpec(o, cfg))}
	case processor.ModeTasksOnly, processor.ModeGenAgents:
		return []phaseBanner{task}
	case processor.ModeReview, processor.ModeCodexOnly:
		return []phaseBanner{review}
	default:
		return []phaseBanner{task, review}
	}
}

// warnCodexMaxDropped reports once that a codex phase ignored a claude-only "max" effort.
func warnCodexMaxDropped(w io.Writer, phases []phaseBanner, colors *progress.Colors) {
	if slices.ContainsFunc(phases, func(b phaseBanner) bool { return b.MaxDropped }) {
		colors.Warn().Fprintf(w, "codex does not support 'max' reasoning effort; ignoring (valid: low, medium, high, xhigh)\n")
	}
}

func resolveSpec(cliVal, cfgVal string) string {
	if cliVal != "" {
		return cliVal
	}
	return cfgVal
}

// runHeaderParams returns run parameters recorded in the progress file header
// and web dashboard. Phase model fields preserve the existing user-set-only
// behavior; external fields record the effective provider and resolved model
// separately so they cannot be mistaken for the review block's model.
func runHeaderParams(o opts, cfg *config.Config, mode processor.Mode, external ...externalReviewSelection) progress.RunParams {
	p := progress.RunParams{}
	if cfg == nil {
		return p
	}
	var externalReview externalReviewSelection
	if len(external) > 0 {
		externalReview = external[0]
	}
	// the executor is the provider of the first phase the mode runs: plan creation, the review
	// block for the review-only modes, the task phase otherwise
	if modePhaseProviders(cfg, mode)[0] == config.ExecutorCodex {
		p.Executor = config.ExecutorCodex
	}
	if reviewer, ok := externalReview.firstReviewer(); ok || externalReview.Resolved {
		if len(externalReview.Reviewers) > 1 {
			p.ExternalReview = externalReview.chainLabel()
		} else {
			p.ExternalReview = externalReview.providerLabel()
			p.ExternalReviewModel = externalReview.modelSpec()
			if reviewer.Provider == config.ExternalReviewToolCodex && p.ExternalReviewModel == "" {
				p.ExternalReviewModel = "(inherits ~/.codex/config.toml)"
			}
		}
	}
	if mode == processor.ModePlan {
		p.PlanModel = resolvePlanSpec(o, cfg)
		return p
	}
	if mode == processor.ModeGenAgents {
		// one analysis session driven by task_model; no review phase runs, so do not
		// print a review model the mode never uses
		p.TaskModel = resolveSpec(o.TaskModel, cfg.TaskModel)
		return p
	}
	p.TaskModel = resolveSpec(o.TaskModel, cfg.TaskModel)
	p.ReviewModel = resolveSpec(o.ReviewModel, cfg.ReviewModel)
	return p
}

func resolvePlanSpec(o opts, cfg *config.Config) string {
	if planSpec := resolveSpec(o.PlanModel, cfg.PlanModel); planSpec != "" {
		return planSpec
	}
	return resolveSpec(o.TaskModel, cfg.TaskModel)
}

func resolveReviewSpec(o opts, cfg *config.Config) string {
	if reviewSpec := resolveSpec(o.ReviewModel, cfg.ReviewModel); reviewSpec != "" {
		return reviewSpec
	}
	return resolveSpec(o.TaskModel, cfg.TaskModel)
}

// cmuxRunModels resolves the model labels shown beside live cmux phases. Each phase is
// resolved under its own provider, codex values mirroring executor resolution; an empty
// model is labeled as the provider's default because loopai cannot know which one it picks.
func cmuxRunModels(o opts, cfg *config.Config, externalReview externalReviewSelection) cmux.Models {
	if cfg == nil {
		return cmux.Models{}
	}

	planPhase := resolvePhaseBanner("plan", resolvePlanSpec(o, cfg))
	task := resolvePhaseBanner("task", resolveSpec(o.TaskModel, cfg.TaskModel))
	review := resolvePhaseBanner("review", resolveReviewSpec(o, cfg))
	// a run whose phases share one provider keeps the bare model labels; once the phases
	// disagree, every label names its provider so the pill shows which CLI is running
	mixed := planPhase.Provider != task.Provider || task.Provider != review.Provider
	label := func(b phaseBanner) string {
		if mixed {
			return b.label()
		}
		return modelEffortLabel(b.Provider+" default", b.Model, b.Effort)
	}
	planModel, taskModel, reviewModel := label(planPhase), label(task), label(review)

	externalReviewModel := externalReview.modelSpec()
	if len(externalReview.Reviewers) > 1 {
		externalReviewModel = externalReview.chainLabel()
	}

	return cmux.Models{
		Plan:           planModel,
		Task:           taskModel,
		Review:         reviewModel,
		ExternalReview: externalReviewModel,
	}
}

func modelEffortLabel(fallback, model, effort string) string {
	if model == "" {
		model = fallback
	}
	if effort != "" {
		return model + ":" + effort
	}
	return model
}

// runPlanMode executes interactive plan creation mode.
// creates input collector, progress logger, and runs the plan creation loop.
// after plan creation, prompts user to continue with implementation or exit.
func runPlanMode(ctx context.Context, o opts, req executePlanRequest, selector *plan.Selector) (runErr error) {
	defer func() { finishOrcaFailure(req.SetupTitles, runErr) }()

	if err := req.GitSvc.EnsureLocalGitignore(); err != nil {
		return fmt.Errorf("ensure gitignore: %w", err)
	}

	branch := getCurrentBranch(req.GitSvc)

	// create shared phase holder (single source of truth for current phase)
	holder := &status.PhaseHolder{}

	// create progress logger for plan mode
	baseLog, err := progress.NewLogger(progress.Config{
		PlanDescription: o.PlanDescription,
		Mode:            string(processor.ModePlan),
		Branch:          branch,
		Params:          runHeaderParams(o, req.Config, processor.ModePlan, req.ExternalReview),
		NoColor:         o.NoColor,
	}, req.Colors, holder)
	if err != nil {
		return fmt.Errorf("create progress logger: %w", err)
	}
	// planCreationErr is scoped to the plan-creation phase only. If r.Run fails, the
	// deferred Close writes "Failed:" so restart preserves Q&A history (issue #288).
	// Follow-on execution errors (executePlan/runWithWorktree below) do not affect
	// this log since plan creation already succeeded by that point.
	var planCreationErr error
	defer func() {
		if planCreationErr != nil {
			baseLog.SetFailed(planCreationErr)
		}
		if closeErr := baseLog.Close(); closeErr != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to close progress log: %v\n", closeErr)
		}
	}()

	// Status reporters for plan creation. No plan file exists yet, so cmux progress stays empty;
	// orca still receives phase and iteration titles.
	rep := cmux.New("", cmuxRunModels(o, req.Config, req.ExternalReview))
	titles := startOrcaReporter(req.Config, "", status.PhasePlan)
	setOrcaCleanup(req.OrcaStop, titles)
	req.SetupTitles.Quiesce()
	defer rep.Stop()
	defer titles.Stop()
	if req.CmuxStop != nil {
		req.CmuxStop.set(func() {
			rep.Stop()
			titles.Stop()
		})
	}
	rep.Start(ctx)
	holder.OnChange(rep.OnPhase)
	holder.OnChange(titles.OnPhase)
	holder.OnChange(req.KeepAwake.OnPhase)
	planLog, sectionTimer := buildRunnerLogger(rep, titles, req.KeepAwake, baseLog, nil)

	maxIter := resolveMaxIterations(o.MaxIterations, req.Config)

	// print startup info for plan mode
	phases := modePhaseBanners(o, req.Config, processor.ModePlan)
	printStartupInfo(startupInfo{
		PlanDescription:         o.PlanDescription,
		Branch:                  branch,
		Mode:                    processor.ModePlan,
		MaxIterations:           maxIter,
		ProgressPath:            baseLog.Path(),
		Phases:                  phases,
		PassClaudeMd:            req.Config.PassClaudeMd,
		PreserveAnthropicAPIKey: req.Config.PreserveAnthropicAPIKey,
		CodexSandbox:            req.Config.CodexExecutorSandbox(),
		ExternalReview:          req.ExternalReview,
		Out:                     req.Out,
	}, req.Colors)
	warnCodexMaxDropped(req.out(), phases, req.Colors)

	// create input collector
	collector := input.NewTerminalCollector(o.NoColor)

	// record start time for finding the created plan
	startTime := time.Now()

	if req.LimitRecovery != nil {
		planLog.Print("claude-swap detected: automatic Claude account failover enabled")
	}
	r := processor.New(processor.Config{
		PlanDescription:  o.PlanDescription,
		ProgressPath:     baseLog.Path(),
		Mode:             processor.ModePlan,
		MaxIterations:    maxIter,
		Debug:            o.Debug,
		NoColor:          o.NoColor,
		IterationDelayMs: req.Config.IterationDelayMs,
		DefaultBranch:    req.BaseRef,
		TaskModel:        resolvePlanSpec(o, req.Config),
		AppConfig:        req.Config,
		LimitRecovery:    req.LimitRecovery,
	}, planLog, holder)
	// the collector is called exactly when the run stalls waiting for a human, so wrapping it
	// notifies cmux on questions and on the ready draft without touching the phase engines
	r.SetInputCollector(rep.WrapInput(titles.WrapInput(collector)))

	// run the plan creation loop
	runErr = runWithSectionTiming(ctx, r.Run, sectionTimer)
	if runErr != nil {
		wrapped := fmt.Errorf("plan creation: %w", runErr)
		planCreationErr = wrapped
		notifyCmuxCompletion(rep, "", branch, baseLog.Elapsed(), runErr)
		finishOrcaFailure(titles, runErr)
		return wrapped
	}

	// find the newly created plan file
	planFile := selector.FindRecent(startTime)
	elapsed := baseLog.Elapsed()

	// print completion message with plan file path if found
	if planFile != "" {
		req.Colors.Info().Printf("\nplan creation completed in %s, created %s\n", elapsed, toRelPath(planFile))
	} else {
		req.Colors.Info().Printf("\nplan creation completed in %s\n", elapsed)
	}

	// if no plan file found, can't continue to implementation. no cmux banner either: nothing
	// was created, and the run ends here rather than waiting for the user
	if planFile == "" {
		return nil
	}

	// not a completion notice: the implementation run may still follow, and the continue prompt
	// below waits for the user either way, so the banner says the plan is ready rather than done
	rep.Notify("plan created", fmt.Sprintf("%s in %s", filepath.Base(planFile), elapsed))

	// ask user if they want to continue with plan implementation
	if !titles.WithInputWait(func() bool {
		return input.AskYesNo(ctx, "Continue with plan implementation?", os.Stdin, os.Stdout)
	}) {
		return nil
	}

	// resolve plan file to absolute path before potential chdir. assigned through a separate
	// variable: filepath.Abs returns "" on error, so writing planFile first would leave the
	// notification below with nothing to name the run by
	absPlanFile, absErr := filepath.Abs(planFile)
	if absErr != nil {
		wrapped := fmt.Errorf("resolve plan file: %w", absErr)
		notifyCmuxCompletion(rep, planFile, branch, baseLog.Elapsed(), wrapped)
		finishOrcaFailure(titles, wrapped)
		return wrapped
	}
	planFile = absPlanFile

	// continue with plan implementation
	req.Colors.Info().Printf("\ncontinuing with plan implementation...\n")
	recordLaunchHistory(o, req.Config, req.ExternalReview, launcherFor(req.Config), os.Stderr)

	// Keep the non-final pill in place across branch/worktree setup, but tear down this reporter's
	// spinner and polling before the execution reporter takes ownership.
	rep.Quiesce()
	cmuxHandoff := func() {
		rep.Release()
		titles.Stop()
	}

	// worktree mode: create worktree and run from there
	if req.Config.WorktreeEnabled {
		runErr = runWithWorktree(ctx, o, executePlanRequest{
			PlanFile:       planFile,
			Mode:           processor.ModeFull,
			GitSvc:         req.GitSvc,
			Config:         req.Config,
			Colors:         req.Colors,
			DefaultBranch:  req.DefaultBranch,
			BaseRef:        req.BaseRef,
			NotifySvc:      req.NotifySvc,
			WtCleanup:      req.WtCleanup,
			CmuxStop:       req.CmuxStop,
			OrcaStop:       req.OrcaStop,
			KeepAwake:      req.KeepAwake,
			CmuxHandoff:    cmuxHandoff,
			SetupTitles:    titles,
			BranchOverride: req.BranchOverride,
			ExternalReview: req.ExternalReview,
			LimitRecovery:  req.LimitRecovery,
		})
		finishOrcaFailure(titles, runErr)
		return runErr
	}

	// normal mode: create branch and run in place
	if err := req.GitSvc.CreateBranchForPlan(planFile, req.DefaultBranch, req.BranchOverride); err != nil {
		wrapped := fmt.Errorf("create branch for plan: %w", err)
		// the handoff dies before executePlan gets its own reporter, so this one raises the banner.
		// Quiesce only tore down transient state; the deferred Stop clears the preserved pill.
		notifyCmuxCompletion(rep, planFile, branch, baseLog.Elapsed(), wrapped)
		finishOrcaFailure(titles, wrapped)
		return wrapped
	}

	runErr = executePlan(ctx, o, executePlanRequest{
		PlanFile:       planFile,
		Mode:           processor.ModeFull,
		GitSvc:         req.GitSvc,
		Config:         req.Config,
		Colors:         req.Colors,
		DefaultBranch:  req.DefaultBranch,
		BaseRef:        req.BaseRef,
		NotifySvc:      req.NotifySvc,
		CmuxStop:       req.CmuxStop,
		OrcaStop:       req.OrcaStop,
		KeepAwake:      req.KeepAwake,
		CmuxHandoff:    cmuxHandoff,
		SetupTitles:    titles,
		ExternalReview: req.ExternalReview,
		LimitRecovery:  req.LimitRecovery,
	})
	finishOrcaFailure(titles, runErr)
	return runErr
}

// reservedAgentNames are the built-in review agent names. A generated file using one
// of them replaces the built-in agent through per-file fallback, so it is reported as
// a warning rather than rejected — the user still reviews the files before committing.
var reservedAgentNames = []string{"quality", "implementation", "testing", "simplification", "documentation"}

// runGenAgentsMode runs one executor session that writes project-specific review
// agents into .loopai/agents/, then reports what ended up on disk. No branch, no
// worktree, no notifications: the session only produces files for the user to review.
func runGenAgentsMode(ctx context.Context, o opts, cfg *config.Config, colors *progress.Colors, recovery limits.Recovery, keep *awake.Holder) error {
	// the session writes a progress log under .loopai/ and then asks the user to inspect
	// git status, so ignore those artifacts the way every other mode does before starting.
	gitSvc, err := openGitService(colors, cfg.VcsCommand)
	if err != nil {
		return fmt.Errorf("open git repo: %w", err)
	}
	if ignoreErr := gitSvc.EnsureLocalGitignore(); ignoreErr != nil {
		return fmt.Errorf("ensure gitignore: %w", ignoreErr)
	}

	holder := &status.PhaseHolder{}
	baseLog, err := progress.NewLogger(progress.Config{
		Mode:    string(processor.ModeGenAgents),
		Params:  runHeaderParams(o, cfg, processor.ModeGenAgents),
		NoColor: o.NoColor,
	}, colors, holder)
	if err != nil {
		return fmt.Errorf("create progress logger: %w", err)
	}
	var genErr error
	defer func() {
		if genErr != nil {
			baseLog.SetFailed(genErr)
		}
		if closeErr := baseLog.Close(); closeErr != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to close progress log: %v\n", closeErr)
		}
	}()

	holder.OnChange(keep.OnPhase)
	genLog, sectionTimer := buildRunnerLogger(nil, nil, keep, baseLog, nil)

	colors.Info().Printf("generating project-specific review agents\n")
	colors.Info().Printf("progress log: %s\n", toRelPath(baseLog.Path()))
	phases := modePhaseBanners(o, cfg, processor.ModeGenAgents)
	printExecutorInfo(color.Output, startupInfo{Phases: phases, PassClaudeMd: cfg.PassClaudeMd, CodexSandbox: cfg.CodexExecutorSandbox()}, colors)
	warnCodexMaxDropped(color.Output, phases, colors)
	colors.Info().Printf("\n")

	if recovery != nil {
		genLog.Print("claude-swap detected: automatic Claude account failover enabled")
	}
	r := processor.New(processor.Config{
		Mode:          processor.ModeGenAgents,
		ProgressPath:  baseLog.Path(),
		Debug:         o.Debug,
		NoColor:       o.NoColor,
		TaskModel:     resolveSpec(o.TaskModel, cfg.TaskModel),
		AppConfig:     cfg,
		LimitRecovery: recovery,
	}, genLog, holder)

	if runErr := runWithSectionTiming(ctx, r.Run, sectionTimer); runErr != nil {
		// the runner already scopes the message ("agent generation phase: ..."); wrapping
		// again only repeats the same words in the stderr line and the progress footer
		genErr = runErr
		// a session that fails, times out, or is interrupted can still have written agent
		// files, and those files join the review catalog on the next run. report them
		// anyway: the reserved-name warning is the only signal that a generated file
		// replaces a built-in agent, and it would be lost with the error otherwise
		if reportErr := reportGeneratedAgents(genAgentsDir(cfg), os.Stdout); reportErr != nil {
			fmt.Fprintf(os.Stderr, "warning: failed to report generated agents: %v\n", reportErr)
		}
		return genErr
	}

	colors.Info().Printf("\nagent generation completed in %s\n", baseLog.Elapsed())
	// the session succeeded and the agent files are on disk; a listing that cannot be
	// read is a warning, not a failed run. marking the log failed here would tell every
	// later reader the generation itself failed, and the failure path above already
	// treats the same error as a warning only
	if reportErr := reportGeneratedAgents(genAgentsDir(cfg), os.Stdout); reportErr != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to report generated agents: %v\n", reportErr)
	}
	return nil
}

// genAgentsDir resolves the directory the generation session writes agents to. The
// local config directory may not exist yet when the session starts, so an undetected
// local dir falls back to the .loopai/agents/ path named in the prompt.
func genAgentsDir(cfg *config.Config) string {
	if localDir := cfg.LocalDir(); localDir != "" {
		return filepath.Join(localDir, "agents")
	}
	return filepath.Join(".loopai", "agents")
}

// reportGeneratedAgents lists the agent files in dir with their descriptions, warns
// about missing descriptions and reserved built-in names, and reminds the user to
// review the result. A missing directory means the session wrote nothing.
func reportGeneratedAgents(dir string, w io.Writer) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(w, "no agent files found in %s\n", toRelPath(dir))
			return nil
		}
		return fmt.Errorf("read agents dir %s: %w", dir, err)
	}

	names := make([]string, 0, len(entries))
	var ignored []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		// the agent loader reads .txt only, so a session that ignored the prompt and
		// wrote .md leaves files git status shows but nothing ever loads. naming them
		// here is the only signal the user gets
		if !strings.HasSuffix(entry.Name(), ".txt") {
			ignored = append(ignored, entry.Name())
			continue
		}
		names = append(names, entry.Name())
	}
	slices.Sort(ignored)
	if len(names) == 0 {
		fmt.Fprintf(w, "no agent files found in %s\n", toRelPath(dir))
		reportIgnoredAgentFiles(ignored, w)
		return nil
	}
	slices.Sort(names)

	fmt.Fprintf(w, "agents in %s:\n", toRelPath(dir))
	var warnings []string
	for _, filename := range names {
		name := strings.TrimSuffix(filename, ".txt")
		reserved := slices.Contains(reservedAgentNames, name)
		var report agentFileReport
		content, readErr := os.ReadFile(filepath.Join(dir, filename)) //nolint:gosec // path from the project config dir
		switch {
		case readErr != nil:
			// one unreadable file must not hide the rest of the report: the files are
			// already written and the user still needs to see what to review
			report = agentFileReport{detail: fmt.Sprintf("(unreadable: %v)", readErr)}
		default:
			report = describeAgentFile(string(content), reserved)
		}
		fmt.Fprintf(w, "  - %s — %s\n", name, report.detail)
		// an inert file (only comments or frontmatter) leaves the built-in agent in
		// place, so warning that it replaces one would be wrong - a plain --init fills
		// this directory with exactly such all-commented copies of the built-in agents
		if reserved && report.active {
			warnings = append(warnings, fmt.Sprintf("warning: %s uses the reserved built-in agent name %q and replaces the built-in agent", filename, name))
		}
	}
	for _, warning := range warnings {
		fmt.Fprintln(w, warning)
	}
	reportIgnoredAgentFiles(ignored, w)
	fmt.Fprintln(w, "review the generated files (git diff / git status) and commit the ones worth keeping")
	return nil
}

// reportIgnoredAgentFiles warns about files in the agents directory the loader skips.
func reportIgnoredAgentFiles(ignored []string, w io.Writer) {
	if len(ignored) == 0 {
		return
	}
	fmt.Fprintf(w, "warning: ignoring non-.txt file(s) in the agents dir, agent files must use .txt: %s\n", strings.Join(ignored, ", "))
}

// agentFileReport is the outcome of inspecting one agent file: the text to print and
// whether the loader will actually use the file. An inactive file overrides nothing.
type agentFileReport struct {
	detail string
	active bool
}

// describeAgentFile renders the report line for one agent file. It reports what the
// agent loader will actually do with the file rather than the description alone: a
// file with no prompt body once comments are stripped is ignored — replaced by the
// embedded default for a reserved name, dropped entirely otherwise — and frontmatter
// that fails to parse (an unquoted description containing ": " is the likely cause) is
// indistinguishable from having none, so both would be reported as working agents.
func describeAgentFile(content string, reserved bool) agentFileReport {
	if !config.AgentFileHasBody(content) {
		if reserved {
			return agentFileReport{detail: "(no prompt body - file is ignored, built-in agent used instead)"}
		}
		return agentFileReport{detail: "(no prompt body - file is ignored)"}
	}
	agentOpts, _ := config.ParseAgentOptions(content)
	switch {
	case strings.TrimSpace(agentOpts.Description) != "":
		return agentFileReport{detail: strings.TrimSpace(agentOpts.Description), active: true}
	case config.AgentFrontmatterUnparsable(content):
		return agentFileReport{detail: "(unparsable frontmatter - not offered to the review phase, quote a description containing \": \")", active: true}
	default:
		return agentFileReport{detail: "(no description - not offered to the review phase)", active: true}
	}
}

// runReset runs the interactive config reset flow.
func runReset(configDir string, stdin io.Reader, stdout io.Writer) error {
	_, err := config.Reset(configDir, stdin, stdout)
	if err != nil {
		return fmt.Errorf("reset config: %w", err)
	}
	return nil
}

// handleEarlyFlags processes local flags that should run before full config load
// (--clear, --reset, --dump-defaults). Workspace hand-off is decided by run before this function,
// allowing an eligible auto run to reserve the current workspace before --reset can block.
// returns (true, nil) if an early exit occurred, (true, err) on error, or (false, nil) to continue.
func handleEarlyFlags(o opts) (bool, error) {
	if o.Clear {
		clearCmuxStatus(os.Stdout)
		return true, nil
	}

	if o.Reset {
		if err := runReset(o.ConfigDir, os.Stdin, os.Stdout); err != nil {
			return true, err
		}
		if isResetOnly(o) {
			return true, nil
		}
	}

	if o.Init {
		return true, initLocal(o.ConfigDir)
	}

	if o.DumpDefaults != "" {
		return true, dumpDefaults(o.DumpDefaults)
	}

	return false, nil
}

// clearCmuxStatus removes the completion pill when cmux is available. Outside cmux there is
// nothing to clear, which is a successful no-op rather than a configuration error.
func clearCmuxStatus(stdout io.Writer) {
	rep := cmux.New("", cmux.Models{})
	if rep == nil {
		fmt.Fprintln(stdout, "no loopai cmux status pill to clear (not running inside cmux)")
		return
	}
	rep.Clear()
}

// cmuxWorkspaceEligible reports whether --cmux-workspace applies to this invocation at all: it was
// given, the invocation is no standalone command, and no --journal-dir is set. A --journal-dir run
// belongs to the host process that spawned it and reads its journal, so it must stay in this
// process; validateJournalDirFlags already refuses the combination, and this keeps the hand-off and
// the auto reservation from ever acting on such a run.
func cmuxWorkspaceEligible(o opts) bool {
	return o.CmuxWorkspace != "" && !isStandaloneCommand(o) && o.JournalDir == ""
}

// handOffToCmuxWorkspace relaunches this invocation in a new cmux workspace and reports whether
// the caller must stop, plus an error when stopping is not a success. hand-off is best-effort like
// the rest of the cmux integration: outside cmux, or when workspace creation is cleanly refused, a
// warning is printed and (false, nil) is returned so the run continues in the current terminal.
// auto mode also continues locally when the workspace is free or its status cannot be queried, but
// stays quiet unless debug logging is enabled. after it positively detects a busy workspace, every
// refusal or spawn failure stops instead of starting a conflicting run here. an ambiguous creation
// timeout stops in either mode because cmux may already have launched the plan. standalone commands
// are excluded, they are short synchronous commands whose output belongs to the terminal the user
// typed them in.
func handOffToCmuxWorkspace(o opts, args []string, stdout, stderr io.Writer) (bool, error) {
	if !cmuxWorkspaceEligible(o) {
		return false, nil
	}
	handOffRequired := false
	if o.CmuxWorkspace == "auto" {
		busy, err := cmux.WorkspaceBusy()
		if err != nil {
			if o.Debug {
				fmt.Fprintf(stderr, "debug: cmux workspace auto query failed, running here: %v\n", err)
			}
			return false, nil
		}
		if !busy {
			return false, nil
		}
		handOffRequired = true
	}

	exe, exeErr := os.Executable()
	if reason := executableHandOffRefusal(exe, exeErr); reason != "" {
		return handOffRefusal(reason, handOffRequired, stderr)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return handOffRefusal("resolve working directory: "+err.Error(), handOffRequired, stderr)
	}

	// the repository-root requirement is otherwise only enforced in the child, and for the same
	// reason as the plan file below: running from a subdirectory would create and focus a workspace
	// whose run dies immediately while this terminal reported success and exited 0. .git is the
	// marker the run itself checks for, so the hand-off stays config-independent wherever it exists;
	// only its absence consults read-only config, for the two invocations that legitimately have no
	// marker.
	if !fileExists(".git") && !handOffAllowedOutsideRepo(o) {
		return handOffRefusal("not a repository root: "+cwd, handOffRequired, stderr)
	}

	// An unusable plan file is otherwise only detected in the child, long after the workspace was
	// created and focused: the terminal the user typed in prints a success line and exits 0 while
	// the new card dies immediately, leaving an orphan to close by hand. A chain is handed off as
	// one child invocation, so every entry must be usable before that workspace is spawned.
	planFiles := o.PlanFiles
	if len(planFiles) == 0 && o.PlanFile != "" {
		planFiles = []string{o.PlanFile}
	}
	completedPrefix := checkpointCompletedPrefix(cwd, o)
	for i, planFile := range planFiles {
		if i < completedPrefix {
			continue
		}
		if reason := planFileRefusal(planFile); reason != "" {
			return handOffRefusal(reason, handOffRequired, stderr)
		}
	}

	name := cmuxWorkspaceName(o)
	if err := cmux.SpawnWorkspace(name, cwd, cmuxHandOffArgv(exe, args)); err != nil {
		return handOffSpawnFailure(err, handOffRequired, stderr)
	}
	warnAPIKeyNotCarried(o, stderr)
	fmt.Fprintf(stdout, "handed off to cmux workspace %s\n", name)
	return true, nil
}

// ensureAutoWorkspaceReservation marks an eligible local auto-mode run busy before lengthy
// startup. Possible watch-only runs are normally ineligible until config resolves their watch
// directories; combined resets opt in earlier because their prompt may change that configuration.
// The cleanup holder owns the reservation until a normal reporter replaces it, clearing "starting"
// on every startup error and on interrupts without erasing a later final pill.
func ensureAutoWorkspaceReservation(o opts, eligible, reserved bool, cmuxStop *cleanupHolder, stderr io.Writer) bool {
	if o.CmuxWorkspace != "auto" || !cmuxWorkspaceEligible(o) || !eligible || reserved {
		return reserved
	}
	rep := cmux.New("", cmux.Models{})
	if err := rep.Reserve(); err != nil {
		if o.Debug && !errors.Is(err, cmux.ErrNotInCmux) {
			fmt.Fprintf(stderr, "debug: cmux workspace auto reservation failed: %v\n", err)
		}
		return false
	}
	cmuxStop.set(rep.Stop)
	return true
}

func resolveAutoWorkspaceReservationAfterConfig(
	o opts,
	watchOnly, reserved bool,
	cmuxStop *cleanupHolder,
	stderr io.Writer,
) {
	reserved = ensureAutoWorkspaceReservation(o, !watchOnly, reserved, cmuxStop, stderr)
	if !watchOnly || !reserved {
		return
	}
	// A combined reset may have needed a reservation while its prompt was blocking, before
	// configuration could prove the invocation was dashboard-only. Release that temporary
	// ownership once no execution run will follow.
	cmuxStop.call()
}

// anthropicAPIKeyEnv is the credential --preserve-anthropic-api-key opts into passing through to
// claude, which is otherwise stripped from the child environment.
const anthropicAPIKeyEnv = "ANTHROPIC_API_KEY" //nolint:gosec // the name of an environment variable, not a credential

// warnAPIKeyNotCarried reports that the ANTHROPIC_API_KEY pass-through survives the hand-off but
// the key itself does not. the request travels in argv or config, the environment does not: the new
// workspace starts a shell of cmux's own. a key exported only in this terminal is therefore absent
// there, and claude falls back to OAuth or the keychain without saying so, so the run bills an
// account the user did not pick — the wrong-context run the pass-through exists to make visible.
// the key is deliberately not forwarded, since the command reaches the new workspace as text typed
// into its shell, so the gap is reported here instead. nothing is said when the variable is unset,
// because then there is nothing to preserve in this terminal either; that test comes first so the
// quiet case costs no config read.
func warnAPIKeyNotCarried(o opts, stderr io.Writer) {
	if os.Getenv(anthropicAPIKeyEnv) == "" || !preserveAPIKeyRequested(o) {
		return
	}
	fmt.Fprintf(stderr, "warning: %s is not carried into the new cmux workspace, "+
		"the API key pass-through applies there only if the key comes from your shell profile\n",
		anthropicAPIKeyEnv)
}

// preserveAPIKeyRequested reports whether this run passes ANTHROPIC_API_KEY through to claude. the
// flag is only half of it: preserve_anthropic_api_key is a config key too and applyCLIOverrides ORs
// the two, so reading argv alone would stay silent for exactly the users who set it once and never
// type it again. config is read read-only here, the same way handOffAllowedOutsideRepo does, and an
// unreadable config leaves the flag as the only answer since the child would fail to load it too.
func preserveAPIKeyRequested(o opts) bool {
	if o.PreserveAnthropicAPIKey {
		return true
	}
	cfg, err := config.LoadReadOnly(o.ConfigDir)
	return err == nil && cfg.PreserveAnthropicAPIKey
}

// handOffSpawnFailure turns a workspace creation failure into the caller's verdict. unconditional
// mode warns and continues after a clean refusal, which is its best-effort contract. auto mode must
// stop once a busy workspace made hand-off mandatory. an ambiguous timeout stops in either mode:
// cmux may already have created the workspace and started the same plan there, so running it here
// too would put two agents on one checkout.
func handOffSpawnFailure(err error, required bool, stderr io.Writer) (bool, error) {
	if errors.Is(err, cmux.ErrSpawnAmbiguous) {
		return true, fmt.Errorf("cmux workspace hand-off: %w; not running here, check the sidebar and re-run", err)
	}
	if required {
		return true, fmt.Errorf("cmux workspace hand-off required because the current workspace is busy: %w; not running here", err)
	}
	fmt.Fprintf(stderr, "warning: cmux workspace hand-off failed, running here: %v\n", err)
	return false, nil
}

func handOffRefusal(reason string, required bool, stderr io.Writer) (bool, error) {
	if required {
		return true, fmt.Errorf("cmux workspace hand-off required because the current workspace is busy: %s; not running here", reason)
	}
	fmt.Fprintf(stderr, "warning: cmux workspace hand-off skipped, running here: %s\n", reason)
	return false, nil
}

// executableHandOffRefusal reports why this binary cannot be relaunched in the new workspace, or ""
// when it can. resolution failing is the obvious half; the other is that os.Executable can succeed
// and still name a path the new workspace's shell cannot run. on Linux it reads /proc/self/exe,
// which keeps naming an unlinked binary with a " (deleted)" suffix; the child would then die on
// "command not found" while this terminal printed its success line and exited 0, the orphan-card
// outcome the plan-file and repository-root guards exist to prevent. the path is checked against
// the same working directory the child is given, so no hand-off that would have worked is refused.
// presence is all this can test, so it does not reach a binary that disappears afterwards: "go run"
// unlinks its temporary binary only once the successful hand-off has exited 0, so that invocation
// still hands off and fails in the new workspace. build the binary to smoke-test the flag.
func executableHandOffRefusal(exe string, err error) string {
	if err != nil {
		return "resolve executable: " + err.Error()
	}
	if !fileExists(exe) {
		return "executable not found: " + exe
	}
	return ""
}

// planFileRefusal reports why a non-empty plan path cannot produce a run that survives, or "" when
// it can. Existence is the plan selector's whole test, resolved here against the same working
// directory, but it is not enough on its own: a directory stats fine, so "loopai --cmux-workspace
// docs/plans" (the filename forgotten) would hand off, and the child would only fail once it read
// the plan, in full mode after the branch already exists. an unreadable file fails the same read.
// both are refused here for the same reason a missing plan is, and neither refuses a hand-off that
// would have worked, since the child cannot read either one. the regular-file test comes before the
// open because opening a fifo blocks until a writer appears, and this check must not hang.
func planFileRefusal(planFile string) string {
	info, err := os.Stat(planFile)
	if err != nil {
		return "plan file not found: " + planFile
	}
	if !info.Mode().IsRegular() {
		return "plan file is not a regular file: " + planFile
	}
	f, err := os.Open(planFile) //nolint:gosec // the plan path is the user's own argument, only opened to test readability
	if err != nil {
		return "plan file not readable: " + planFile
	}
	_ = f.Close()
	return ""
}

// handOffAllowedOutsideRepo reports whether a hand-off from a directory without a .git marker still
// leads to a run that survives. two invocations legitimately have no marker: a non-git VCS backend,
// which the run skips the marker check for, and a watch-only --serve, which never reaches that
// check. both are config-dependent, and watch dirs decide the second one: a bare --serve without
// any is a normal run that would die on "must run from repository root". a config that cannot be
// read is neither, the child would fail to load it too, so that error belongs in this terminal.
func handOffAllowedOutsideRepo(o opts) bool {
	cfg, err := config.LoadReadOnly(o.ConfigDir)
	if err != nil {
		return false
	}
	return isWatchOnlyMode(o, cfg.WatchDirs) || (cfg.VcsCommand != "" && cfg.VcsCommand != "git")
}

// cmuxWorkspaceName titles the new workspace after the branch the run will use, so sidebar cards
// line up with .loopai/worktrees/<branch>. A chain uses its first plan because that is the branch
// checked out when the workspace opens; successor plans create their stacked branches inside the
// same workspace. Plan creation has no plan file yet and falls back to the app name.
func cmuxWorkspaceName(o opts) string {
	if name := strings.TrimSpace(o.Branch); name != "" {
		return name
	}
	planFile := o.PlanFile
	if len(o.PlanFiles) > 0 {
		planFile = o.PlanFiles[0]
	}
	// an empty plan file must not reach ExtractBranchName: filepath.Base("") is "."
	if strings.TrimSpace(planFile) == "" {
		return "loopai"
	}
	if name := strings.TrimSpace(plan.ExtractBranchName(planFile)); name != "" {
		return name
	}
	return "loopai"
}

// cmuxEnvOptions lists the environment variables go-flags reads option values from. cmux starts
// the new workspace from a shell of its own, which inherits cmux's environment and not this
// process's, so an option provided through the environment would silently revert to its default
// after hand-off. TestCmuxEnvOptionsCoversOptionTags keeps the list in sync with the struct tags.
var cmuxEnvOptions = []string{"LOOPAI_CONFIG_DIR", "LOOPAI_ORCA", "LOOPAI_WEB_HOST"}

// cmuxHandOffArgv builds the command the new workspace runs: this executable, the arguments minus
// the hand-off flag, and an env prefix carrying the environment-provided options across. env is
// used rather than shell assignment prefixes because the target shell is unknown and not every
// shell supports them.
func cmuxHandOffArgv(exe string, args []string) []string {
	var prefix []string
	for _, key := range cmuxEnvOptions {
		if value, ok := os.LookupEnv(key); ok {
			prefix = append(prefix, key+"="+value)
		}
	}
	if len(prefix) > 0 {
		prefix = append([]string{"env"}, prefix...)
	}
	return append(append(prefix, exe), stripCmuxWorkspaceArg(args)...)
}

// stripCmuxWorkspaceArg removes --cmux-workspace and its attached value forms from the arguments
// the new workspace is relaunched with, which is the recursion guard: the child performs a normal
// run. optional go-flags values must be attached, so a following argument is always preserved.
func stripCmuxWorkspaceArg(args []string) []string {
	const flag = "--cmux-workspace"
	filtered := make([]string, 0, len(args))
	for _, a := range args {
		if a == flag || strings.HasPrefix(a, flag+"=") {
			continue
		}
		filtered = append(filtered, a)
	}
	return filtered
}

// clearStaleCmuxStatus removes the previous run's pill before a run that will report its own. A
// --journal-dir run never builds a cmux reporter, it reports to its host through the journal, so
// like a detached child it leaves the workspace's pill, possibly another live run's, alone.
func clearStaleCmuxStatus(o opts) {
	if isStandaloneCommand(o) || o.JournalDir != "" {
		return
	}
	cmux.New("", cmux.Models{}).Clear()
}

// isStandaloneCommand reports whether the invocation is a config utility or close-out command
// rather than a run. those own no sidebar state, so they neither replace a previous run's pill
// nor get handed over to a new cmux workspace. --gen-agents belongs here: it executes no plan
// and never constructs a reporter. so does the detached-run child: it runs a plan, but in a
// process of its own with no terminal and no sidebar card. its launcher, --detach, starts that
// process and returns, so it owns no card either, and neither do --attach, --runs, and --stop,
// which only observe or signal such a process, nor --acp, a provider T3 Code starts with no terminal.
func isStandaloneCommand(o opts) bool {
	return o.Clear || closeoutRequested(o) || o.Init || o.DumpDefaults != "" || o.GenAgents ||
		o.SkillContract || o.Detach || o.DetachedRun != "" || runCommandRequested(o) || o.ACP ||
		(o.Reset && isResetOnly(o))
}

// handOffSucceeded reports whether an early stop came from a successful cmux workspace hand-off,
// which means the run happens in another workspace and this one's pill is not ours to replace.
func handOffSucceeded(o opts, earlyErr error) bool {
	return o.CmuxWorkspace != "" && earlyErr == nil
}

// prepareStaleCmuxStatus clears immediately for definite runs. Auto mode never clears through this
// path because every status observed before reservation is unowned and may belong to another live
// run. Its reservation or normal reporter replaces the old status once this process owns the card.
// Always mode and possible watch-only mode defer until their local/preserve verdict is known.
func prepareStaleCmuxStatus(o opts) func(preserve bool) {
	if o.CmuxWorkspace == "auto" {
		return func(bool) {}
	}
	if mayBeWatchOnlyMode(o) || o.CmuxWorkspace != "" {
		return func(preserve bool) {
			if !preserve {
				clearStaleCmuxStatus(o)
			}
		}
	}
	clearStaleCmuxStatus(o)
	return func(bool) {}
}

type cmuxStatusClearer interface {
	Clear()
}

// featureBranchResolver reports whether a local branch exists and derives the branch a plan file
// implies; satisfied by *git.Service. Deriving through the service keeps --merge/--pr resolution
// byte-identical to the name worktree creation produced, including on-disk filename case.
type featureBranchResolver interface {
	BranchExists(name string) bool
	EffectiveBranchName(planFile, branchOverride string) string
}

// resolveFeatureBranch resolves a feature identifier supplied to --merge/--pr into a local
// branch name. resolution is deterministic: an exact local branch match wins, then a plan file
// located by path or by basename in plansDir and plansDir/completed. the branch a run recorded
// for that plan wins over the name derived from the filename, because a --branch override makes
// the filename imply a branch the run never created; either way the branch must still exist.
// progressRoots names the checkouts that can hold .loopai/progress, which are not always the one
// plansDir sits in.
func resolveFeatureBranch(gitSvc featureBranchResolver, progressRoots []string, plansDir, arg string) (string, error) {
	identifier := strings.TrimSpace(arg)
	if identifier == "" {
		return "", errors.New("empty feature identifier")
	}
	if gitSvc.BranchExists(identifier) {
		return identifier, nil
	}

	completedDir := filepath.Join(plansDir, "completed")
	planFile := findFeaturePlanFile(identifier, plansDir, completedDir)
	if planFile == "" {
		return "", fmt.Errorf("unknown feature %q: no local branch with this name and no plan file in %q or %q",
			identifier, plansDir, completedDir)
	}

	branch, err := recordedBranchForPlan(progressRoots, planFile)
	if err != nil {
		return "", err
	}
	if branch == "" {
		branch = gitSvc.EffectiveBranchName(planFile, "")
	}
	if !gitSvc.BranchExists(branch) {
		return "", fmt.Errorf("plan %q resolves to branch %q, which does not exist locally (already merged?)",
			filepath.Base(planFile), branch)
	}
	return branch, nil
}

// findFeaturePlanFile locates a plan file for identifier, accepting an explicit path or a
// basename with an optional .md extension. an unresolvable plan path falls back to a basename
// lookup in dirs, covering plans already moved to the completed directory.
func findFeaturePlanFile(identifier string, dirs ...string) string {
	if filepath.Base(identifier) != identifier {
		if path := existingPlanFile(identifier); path != "" {
			return path
		}
		if filepath.Ext(identifier) != ".md" {
			// a path-shaped identifier that names no plan file is a namespaced branch name such
			// as feature/login. reducing it to its last segment would resolve an unrelated plan,
			// and --merge then merges and deletes a branch the caller never named
			return ""
		}
	}
	base := filepath.Base(identifier)
	for _, dir := range dirs {
		if path := existingPlanFile(filepath.Join(dir, base)); path != "" {
			return path
		}
	}
	return ""
}

// existingPlanFile returns path if it names a regular file, retrying with an added .md extension.
// os.Stat matches case-insensitively on macOS and Windows, so the returned path may carry the
// caller's case; git.Service.EffectiveBranchName resolves it to the on-disk name before deriving
// the branch.
func existingPlanFile(path string) string {
	candidates := []string{path}
	if filepath.Ext(path) != ".md" {
		candidates = append(candidates, path+".md")
	}
	for _, candidate := range slices.Clone(candidates) {
		if altBase := plan.AltDateBasename(filepath.Base(candidate)); altBase != "" {
			candidates = append(candidates, filepath.Join(filepath.Dir(candidate), altBase))
		}
	}
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate
		}
	}
	return ""
}

// closeoutTarget carries the optional feature identifier supplied as the positional argument of
// --merge/--pr together with the plans directory used to resolve it. a zero value means the
// close-out applies to the currently checked-out branch.
type closeoutTarget struct {
	identifier string
	plansDir   string
	// statsBase is the ref the PR body's diff stats are measured against; empty means the PR
	// base. Finalize sets origin/<base>, because the branch already merged it and a stale local
	// base would count the merged-in base commits as the branch's own changes.
	statsBase string
	report    string // finalize supplies the report even when archival happened in the main checkout
}

// resolveCloseoutBranch determines the feature branch a close-out command operates on: the
// explicitly named feature when given, otherwise the currently checked-out branch.
func resolveCloseoutBranch(gitSvc *git.Service, target closeoutTarget, flagName string) (string, error) {
	if strings.TrimSpace(target.identifier) != "" {
		// anchor the plans directory at the invoking checkout's root, matching the PR metadata
		// lookup, so a basename identifier resolves the same from any directory in the checkout
		root := gitSvc.Root()
		progressRoots, err := progressRecordRoots(gitSvc)
		if err != nil {
			return "", err
		}
		return resolveFeatureBranch(gitSvc, progressRoots, plansDirPath(root, target.plansDir), target.identifier)
	}
	branch, err := gitSvc.CurrentBranch()
	if err != nil {
		return "", fmt.Errorf("read current branch: %w", err)
	}
	if branch == "" {
		return "", fmt.Errorf("%s requires a checked-out feature branch; detached HEAD is not supported", flagName)
	}
	return branch, nil
}

// runReportCommand prints the completion report associated with a feature. The feature branch is
// preferred while it exists; the working tree copy is the durable fallback after merge removes it.
func runReportCommand(ctx context.Context, gitSvc *git.Service, target closeoutTarget, stdout io.Writer) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("report command canceled: %w", err)
	}

	root := gitSvc.Root()
	plansDir := plansDirPath(root, target.plansDir)
	identifier := strings.TrimSpace(target.identifier)
	planFile := ""
	if identifier != "" {
		planFile = findFeaturePlanFile(identifier, plansDir, filepath.Join(plansDir, "completed"))
	}

	branch, branchErr := resolveCloseoutBranch(gitSvc, target, "--report")
	lookupBranch := branch
	if branchErr != nil {
		lookupBranch = identifier
	}
	// An exact branch identifier wins over a coincident plan filename, just as
	// it does for merge/PR resolution. Recover that branch's own plan identity.
	if lookupBranch != "" && (planFile == "" || branchErr == nil && branch == identifier) {
		var err error
		planFile, err = findReportPlanForBranch(gitSvc, plansDir, lookupBranch)
		if err != nil {
			return err
		}
	}

	paths := completionReportPaths(plansDir, planFile)
	if branchErr == nil {
		for _, path := range paths {
			body, err := gitSvc.ShowFile("refs/heads/"+branch, path)
			if err == nil {
				return printCompletionReport(stdout, branch, body)
			}
			if !errors.Is(err, git.ErrPathNotFound) {
				return fmt.Errorf("read completion report from branch %q: %w", branch, err)
			}
		}
	}

	for _, path := range paths {
		body, err := os.ReadFile(path) //nolint:gosec // path is derived from the configured plans directory and resolved plan basename
		if err == nil {
			label := branch
			if branchErr != nil {
				label = "(merged)"
			}
			return printCompletionReport(stdout, label, body)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read completion report %q: %w", path, err)
		}
	}

	name := identifier
	if name == "" {
		name = branch
	}
	if planFile != "" {
		name = filepath.Base(planFile)
	}
	if name == "" {
		name = "current branch"
	}
	return fmt.Errorf("no completion report for %s; the run predates report_enabled or archived without one", name)
}

var errCompletionReportNotFound = errors.New("completion report not found")

// locateCompletionReport is the PR-only lookup: committed sidecars, then bounded regular files.
// runReportCommand preserves unrestricted reads for configured external or symlinked plans directories.
// An empty branch skips Git lookup for features whose branch was removed after merge.
// source identifies the branch revision/path or the working-tree path that supplied the body.
func locateCompletionReport(gitSvc *git.Service, plansDir, planFile, branch string) (body []byte, source string, err error) {
	paths := completionReportPaths(plansDirPath(gitSvc.Root(), plansDir), planFile)
	if branch != "" {
		for _, path := range paths {
			body, err := gitSvc.ShowFile("refs/heads/"+branch, path)
			if err == nil {
				if int64(len(body)) > maxPRPlanSize {
					return nil, "", fmt.Errorf("completion report from branch %q exceeds %d-byte size limit", branch, maxPRPlanSize)
				}
				return body, "refs/heads/" + branch + ":" + path, nil
			}
			if !errors.Is(err, git.ErrPathNotFound) {
				return nil, "", fmt.Errorf("read completion report from branch %q: %w", branch, err)
			}
		}
	}
	for _, path := range paths {
		body, err := readPRPlan(gitSvc.Root(), path)
		if err == nil {
			return body, path, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, "", fmt.Errorf("read completion report %q: %w", path, err)
		}
	}
	return nil, "", errCompletionReportNotFound
}

// findReportPlanForBranch locates the plan identity needed to derive a report sidecar path.
// Progress records take precedence because they preserve arbitrary --branch overrides.
func findReportPlanForBranch(gitSvc *git.Service, plansDir, branch string) (string, error) {
	progressRoots, err := progressRecordRoots(gitSvc)
	if err != nil {
		return "", err
	}
	var recorded string
	var recordedTime time.Time
	for _, root := range progressRoots {
		assocs, readErr := readProgressAssociations(root)
		if readErr != nil {
			return "", readErr
		}
		for _, assoc := range assocs {
			if assoc.branch != branch || !recordedBranchIsFeature(assoc.mode) {
				continue
			}
			if recorded == "" || assoc.modTime.After(recordedTime) {
				recorded, recordedTime = assoc.recordedPlan, assoc.modTime
			}
		}
	}
	if recorded != "" {
		return recorded, nil
	}
	return findPRPlan(gitSvc.Root(), plansDir, branch)
}

func completionReportPaths(plansDir, planFile string) []string {
	if planFile == "" {
		return nil
	}
	base := filepath.Base(planFile)
	if filepath.Ext(base) != ".md" || strings.HasSuffix(base, ".report.md") {
		return nil
	}
	completedDir := filepath.Join(plansDir, "completed")
	paths := []string{filepath.Join(completedDir, strings.TrimSuffix(base, ".md")+".report.md")}
	if altBase := plan.AltDateBasename(base); altBase != "" {
		paths = append(paths, filepath.Join(completedDir, strings.TrimSuffix(altBase, ".md")+".report.md"))
	}
	return paths
}

func printCompletionReport(stdout io.Writer, branch string, body []byte) error {
	if _, err := fmt.Fprintf(stdout, "branch: %s\n\n", branch); err != nil {
		return fmt.Errorf("write completion report header: %w", err)
	}
	if _, err := stdout.Write(body); err != nil {
		return fmt.Errorf("write completion report: %w", err)
	}
	if len(body) == 0 || body[len(body)-1] != '\n' {
		if _, err := fmt.Fprintln(stdout); err != nil {
			return fmt.Errorf("finish completion report output: %w", err)
		}
	}
	return nil
}

// progressRecordRoots returns every checkout that can own .loopai/progress: the primary first, the
// invoking checkout next, then every other registered worktree. the progress logger resolves its
// path against the working directory before loopai changes into a worktree, so a run started from
// the primary checkout records there even when it executed in a linked worktree, while a run
// started inside any linked worktree records in that worktree. scanning only the primary and the
// invoking checkout silently disables the recorded-branch lookup for a run started in a third
// worktree, and a miss is the dangerous direction: it falls back to deriving the branch from the
// plan filename, which is what --merge needs the record to override to stay off an unrelated
// branch. a worktree holding no progress directory simply contributes nothing.
func progressRecordRoots(gitSvc *git.Service) ([]string, error) {
	worktrees, err := gitSvc.Worktrees()
	if err != nil {
		return nil, fmt.Errorf("inspect repository worktrees: %w", err)
	}
	if len(worktrees) == 0 {
		return nil, errors.New("inspect repository worktrees: Git returned no registered worktrees")
	}
	roots := []string{worktrees[0].Path}
	appendRoot := func(candidate string) {
		if candidate == "" {
			return
		}
		for _, root := range roots {
			if sameProgressRoot(candidate, root) {
				return
			}
		}
		roots = append(roots, candidate)
	}
	// the invoking checkout keeps second place: it is the likeliest owner of the record after the
	// primary, and it stays in the list even in the unlikely event Git does not report it
	appendRoot(gitSvc.Root())
	for _, wt := range worktrees[1:] {
		appendRoot(wt.Path)
	}
	return roots, nil
}

// sameProgressRoot reports whether two checkout roots name the same directory, resolving symlinks
// so a primary worktree reached through one does not get scanned twice.
func sameProgressRoot(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	resolvedA, errA := filepath.EvalSymlinks(a)
	resolvedB, errB := filepath.EvalSymlinks(b)
	if errA != nil || errB != nil {
		return false
	}
	return filepath.Clean(resolvedA) == filepath.Clean(resolvedB)
}

// runMergeCommand merges the feature branch into an explicit or detected base.
// The completion pill is deliberately retained on every failure so the pending action stays visible.
func runMergeCommand(ctx context.Context, gitSvc *git.Service, explicitBase string, target closeoutTarget,
	rep cmuxStatusClearer, stdout io.Writer) error {
	explicit := strings.TrimSpace(target.identifier) != ""
	// without an explicit feature the invoking checkout is the feature worktree and must be clean.
	// with one the merge touches only the feature and base worktrees, both validated separately by
	// prepareMergeWorktrees, so unrelated work in the invoking checkout must not block the close-out.
	if !explicit {
		dirty, dirtyErr := gitSvc.IsDirtyAll()
		if dirtyErr != nil {
			return fmt.Errorf("check working tree: %w", dirtyErr)
		}
		if dirty {
			return errors.New("--merge requires a clean working tree; commit, stash, or remove changes first")
		}
	}

	feature, err := resolveCloseoutBranch(gitSvc, target, "--merge")
	if err != nil {
		return err
	}
	if liveErr := refuseLiveDetachedRun(ctx, gitSvc, feature); liveErr != nil {
		return liveErr
	}
	base, err := gitSvc.ResolveBaseBranch(explicitBase)
	if err != nil {
		return fmt.Errorf("resolve merge base branch: %w", err)
	}
	if feature == base {
		if explicit {
			return fmt.Errorf("feature %q is already the base branch; name a different feature", base)
		}
		return fmt.Errorf("current branch %q is already the base branch; check out the feature branch first", base)
	}

	targets, err := prepareMergeWorktrees(gitSvc, feature, base, explicit)
	if err != nil {
		return err
	}

	featureHead, err := gitSvc.BranchHash(feature)
	if err != nil {
		return fmt.Errorf("read feature branch head: %w", err)
	}
	mergeResult, err := mergeForCloseout(ctx, targets.mergeSvc, feature, base, featureHead)
	if err != nil {
		return err
	}

	removedWorktree := targets.removableWorktree()
	if cleanupErr := cleanupMergedWorktree(targets, feature); cleanupErr != nil {
		return restoreMergeWorktree(targets.mergeSvc, mergeResult, cleanupErr)
	}
	if deleteErr := targets.mergeSvc.DeleteBranch(feature); deleteErr != nil {
		return restoreMergeWorktree(targets.mergeSvc, mergeResult, fmt.Errorf("delete merged feature branch: %w", deleteErr))
	}
	if restoreErr := restoreMergeWorktree(targets.mergeSvc, mergeResult, nil); restoreErr != nil {
		return restoreErr
	}
	if rep != nil {
		rep.Clear()
	}
	// name the removed directory: with an explicit feature the removal target is resolved from the
	// worktree list rather than being the caller's own directory, so it is otherwise invisible, and
	// removal takes ignored files such as .env with it.
	if removedWorktree != "" {
		fmt.Fprintf(stdout, "merged %s into %s (%s); deleted branch %s and worktree %s\n",
			feature, base, mergeResult.mergeType, feature, removedWorktree)
		return nil
	}
	fmt.Fprintf(stdout, "merged %s into %s (%s); deleted branch %s\n", feature, base, mergeResult.mergeType, feature)
	return nil
}

// mergeTargets describes where a close-out merge executes and which feature worktree, if any,
// must be cleaned up afterwards. featureSvc and featurePath are empty when the feature branch is
// not checked out in any registered worktree, in which case the merge only deletes the branch.
type mergeTargets struct {
	mergeSvc    *git.Service
	featureSvc  *git.Service
	featurePath string
	primaryPath string
}

// removableWorktree returns the linked worktree the close-out removes after a successful merge, or
// an empty string when nothing is removed: the feature has no worktree of its own, or it shares the
// primary worktree, which is never removed.
func (t mergeTargets) removableWorktree() string {
	if t.featurePath == "" || filepath.Clean(t.featurePath) == filepath.Clean(t.primaryPath) {
		return ""
	}
	return t.featurePath
}

// prepareMergeWorktrees locates the worktree the merge runs in and the feature worktree to clean
// up. without an explicit feature the feature branch must be checked out at gitSvc's root, which
// keeps the no-argument close-out behavior unchanged. with an explicit feature the command may run
// from anywhere in the repository and the feature may have no worktree at all.
func prepareMergeWorktrees(gitSvc *git.Service, feature, base string, explicit bool) (mergeTargets, error) {
	worktrees, err := gitSvc.Worktrees()
	if err != nil {
		return mergeTargets{}, fmt.Errorf("inspect repository worktrees: %w", err)
	}
	if len(worktrees) == 0 {
		return mergeTargets{}, errors.New("inspect repository worktrees: Git returned no registered worktrees")
	}
	primaryPath := worktrees[0].Path
	featurePath := worktreePathForBranch(worktrees, feature)
	basePath := worktreePathForBranch(worktrees, base)
	if !explicit && (featurePath == "" || filepath.Clean(featurePath) != filepath.Clean(gitSvc.Root())) {
		return mergeTargets{}, fmt.Errorf("current branch %q is not registered at repository root %q", feature, gitSvc.Root())
	}

	if featurePath != "" && filepath.Clean(featurePath) == filepath.Clean(primaryPath) {
		return primaryMergeTargets(gitSvc, feature, base, basePath, primaryPath)
	}

	mergePath := primaryPath
	if basePath != "" {
		mergePath = basePath
	}
	mergeSvc, err := openMergeWorktree(gitSvc, mergePath)
	if err != nil {
		return mergeTargets{}, err
	}
	baseDirty, err := mergeSvc.IsDirtyAll()
	if err != nil {
		return mergeTargets{}, fmt.Errorf("check base worktree: %w", err)
	}
	if baseDirty {
		if basePath == "" {
			// the merge checks base out here, so name why this worktree has to be clean
			return mergeTargets{}, fmt.Errorf("--merge requires a clean base worktree at %s: base branch %q is not checked out anywhere, so the merge runs in the primary worktree",
				mergeSvc.Root(), base)
		}
		return mergeTargets{}, fmt.Errorf("--merge requires a clean base worktree at %s", mergeSvc.Root())
	}
	if featurePath == "" {
		return mergeTargets{mergeSvc: mergeSvc, primaryPath: primaryPath}, nil
	}

	featureSvc, err := openMergeWorktree(gitSvc, featurePath)
	if err != nil {
		return mergeTargets{}, err
	}
	if cleanErr := requireCleanFeatureWorktree(featureSvc); cleanErr != nil {
		return mergeTargets{}, cleanErr
	}
	return mergeTargets{mergeSvc: mergeSvc, featureSvc: featureSvc, featurePath: featurePath, primaryPath: primaryPath}, nil
}

// primaryMergeTargets handles the case where the feature branch is checked out in the primary
// worktree: the merge runs there, and no worktree is removed afterwards.
func primaryMergeTargets(gitSvc *git.Service, feature, base, basePath, primaryPath string) (mergeTargets, error) {
	if basePath != "" && filepath.Clean(basePath) != filepath.Clean(primaryPath) {
		return mergeTargets{}, fmt.Errorf("cannot close branch %q: it is checked out in the primary worktree %q while base branch %q is checked out at %q",
			feature, primaryPath, base, basePath)
	}
	primarySvc, err := openMergeWorktree(gitSvc, primaryPath)
	if err != nil {
		return mergeTargets{}, err
	}
	// the merge runs in the feature's own worktree here, so it must be clean no matter where the
	// command was invoked from
	if cleanErr := requireCleanFeatureWorktree(primarySvc); cleanErr != nil {
		return mergeTargets{}, cleanErr
	}
	return mergeTargets{mergeSvc: primarySvc, featureSvc: primarySvc, featurePath: primaryPath, primaryPath: primaryPath}, nil
}

// requireCleanFeatureWorktree rejects a feature worktree with uncommitted changes before the merge
// touches it, so no work is lost by the later cleanup.
func requireCleanFeatureWorktree(featureSvc *git.Service) error {
	dirty, err := featureSvc.IsDirtyAll()
	if err != nil {
		return fmt.Errorf("check feature worktree: %w", err)
	}
	if dirty {
		return fmt.Errorf("--merge requires a clean feature worktree at %s", featureSvc.Root())
	}
	return nil
}

// openMergeWorktree returns gitSvc itself when path already names its root, avoiding a redundant
// repository open for the common single-worktree case.
func openMergeWorktree(gitSvc *git.Service, path string) (*git.Service, error) {
	if filepath.Clean(path) == filepath.Clean(gitSvc.Root()) {
		return gitSvc, nil
	}
	// a worktree whose directory was deleted by hand stays registered until it is pruned, and the
	// close-out must not delete a branch Git still considers checked out there
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("registered worktree %q is missing; run \"git worktree prune\" and retry: %w", path, err)
	}
	svc, err := gitSvc.OpenWorktree(path)
	if err != nil {
		return nil, fmt.Errorf("open worktree %q: %w", path, err)
	}
	return svc, nil
}

func worktreePathForBranch(worktrees []git.Worktree, branch string) string {
	for _, wt := range worktrees {
		if wt.Branch == branch {
			return wt.Path
		}
	}
	return ""
}

type closeoutMergeResult struct {
	mergeType    string
	original     string
	originalHead string
	restore      bool
}

func mergeForCloseout(ctx context.Context, gitSvc *git.Service, feature, base, featureHead string) (closeoutMergeResult, error) {
	return mergeIntoBase(ctx, gitSvc, feature, base, featureHead, gitSvc.MergeBranchCommitContext)
}

// mergeIntoBase checks out base in gitSvc's worktree when needed and merges feature through merge,
// which receives the feature branch and featureHead.
func mergeIntoBase(ctx context.Context, gitSvc *git.Service, feature, base, featureHead string,
	merge func(ctx context.Context, branch, head string) error) (closeoutMergeResult, error) {
	original, err := gitSvc.CurrentBranch()
	if err != nil {
		return closeoutMergeResult{}, fmt.Errorf("read merge worktree branch: %w", err)
	}
	originalHead, err := gitSvc.HeadHash()
	if err != nil {
		return closeoutMergeResult{}, fmt.Errorf("read merge worktree head: %w", err)
	}
	if original != base {
		if checkoutErr := gitSvc.CheckoutBranch(base); checkoutErr != nil {
			return closeoutMergeResult{}, fmt.Errorf("check out base branch %q: %w", base, checkoutErr)
		}
	}
	baseHead, err := gitSvc.HeadHash()
	if err != nil {
		return closeoutMergeResult{}, fmt.Errorf("read base branch head: %w", err)
	}
	if err = merge(ctx, feature, featureHead); err != nil {
		return closeoutMergeResult{}, closeoutMergeError(gitSvc, original, originalHead, feature, base, err)
	}
	mergedHead, err := gitSvc.HeadHash()
	if err != nil {
		return closeoutMergeResult{}, fmt.Errorf("read merged branch head: %w", err)
	}
	result := closeoutMergeResult{original: original, originalHead: originalHead, restore: original != base && original != feature}
	if mergedHead == baseHead {
		result.mergeType = "already up to date"
		return result, nil
	}
	if mergedHead == featureHead {
		result.mergeType = "fast-forward"
		return result, nil
	}
	result.mergeType = "merge commit"
	return result, nil
}

func restoreMergeWorktree(gitSvc *git.Service, result closeoutMergeResult, priorErr error) error {
	if !result.restore {
		return priorErr
	}
	if restoreErr := restoreCheckout(gitSvc, result.original, result.originalHead); restoreErr != nil {
		if priorErr != nil {
			return fmt.Errorf("%w; additionally failed to restore the merge worktree: %w", priorErr, restoreErr)
		}
		return fmt.Errorf("merge succeeded but failed to restore the merge worktree: %w", restoreErr)
	}
	return priorErr
}

func closeoutMergeError(gitSvc *git.Service, original, originalHead, feature, base string, mergeErr error) error {
	if original != base {
		if restoreErr := restoreCheckout(gitSvc, original, originalHead); restoreErr != nil {
			return fmt.Errorf("merge %q into %q failed: %w; additionally failed to restore the merge worktree: %w", feature, base, mergeErr, restoreErr)
		}
	}
	if errors.Is(mergeErr, git.ErrMergeConflict) {
		return fmt.Errorf("merge %q into %q conflicted and was aborted; resolve the branches and rerun --merge: %w", feature, base, mergeErr)
	}
	return fmt.Errorf("merge %q into %q failed: %w", feature, base, mergeErr)
}

func restoreCheckout(gitSvc *git.Service, branch, head string) error {
	target := branch
	if target == "" {
		target = head
	}
	if err := gitSvc.CheckoutBranch(target); err != nil {
		return fmt.Errorf("restore %q: %w", target, err)
	}
	return nil
}

// cleanupMergedWorktree removes the feature worktree after a successful merge. it is a no-op when
// the feature has no worktree of its own, either because it was never checked out or because it
// shares the primary worktree.
func cleanupMergedWorktree(targets mergeTargets, feature string) error {
	if targets.removableWorktree() == "" {
		return nil
	}
	// Revalidate both identity and cleanliness immediately before removal. The standalone
	// close-out command must never force-delete an unrelated or newly modified worktree.
	latest, err := targets.mergeSvc.Worktrees()
	if err != nil {
		return fmt.Errorf("revalidate feature worktree: %w", err)
	}
	if registeredPath := worktreePathForBranch(latest, feature); filepath.Clean(registeredPath) != filepath.Clean(targets.featurePath) {
		return fmt.Errorf("refuse to remove worktree %q: it is no longer registered for branch %q", targets.featurePath, feature)
	}
	dirty, err := targets.featureSvc.IsDirtyAll()
	if err != nil {
		return fmt.Errorf("recheck feature worktree: %w", err)
	}
	if dirty {
		return fmt.Errorf("refuse to remove modified feature worktree at %s", targets.featurePath)
	}
	if err := leaveWorktreeBeforeRemoval(targets.featurePath, targets.mergeSvc.Root()); err != nil {
		return err
	}
	if err := targets.mergeSvc.RemoveWorktreeSafe(targets.featurePath); err != nil {
		return fmt.Errorf("clean up worktree for %q: %w", feature, err)
	}
	return nil
}

func leaveWorktreeBeforeRemoval(featurePath, destination string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("read current directory before worktree cleanup: %w", err)
	}
	if !pathWithin(cwd, featurePath) {
		return nil
	}
	if err := os.Chdir(destination); err != nil {
		return fmt.Errorf("leave feature worktree before cleanup: %w", err)
	}
	return nil
}

func pathWithin(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// runPRCommand pushes the feature branch and creates a GitHub pull request.
// The completion pill is retained until gh confirms that the PR was created.
func runPRCommand(ctx context.Context, gitSvc *git.Service, explicitBase string, target closeoutTarget,
	rep cmuxStatusClearer, stdout io.Writer) error {
	ghPath, err := exec.LookPath("gh")
	if err != nil {
		return errors.New("--pr requires GitHub CLI (gh) in PATH; install it from https://cli.github.com/")
	}

	explicit := strings.TrimSpace(target.identifier) != ""
	branch, err := resolveCloseoutBranch(gitSvc, target, "--pr")
	if err != nil {
		return err
	}
	if liveErr := refuseLiveDetachedRun(ctx, gitSvc, branch); liveErr != nil {
		return liveErr
	}
	base, err := gitSvc.ResolveBaseBranch(explicitBase)
	if err != nil {
		return fmt.Errorf("resolve PR base branch: %w", err)
	}
	if branch == base {
		if explicit {
			return fmt.Errorf("feature %q is already the base branch; name a different feature", base)
		}
		return fmt.Errorf("current branch %q is already the base branch; check out the feature branch first", base)
	}
	prURL, err := createPullRequest(ctx, ghPath, gitSvc, branch, base, target)
	if err != nil {
		return err
	}
	if prURL != "" {
		fmt.Fprintln(stdout, prURL)
	}
	if rep != nil {
		rep.Clear()
	}
	return nil
}

// createPullRequest validates the PR metadata and the GitHub origin, pushes branch, and opens a
// pull request against base through gh. It returns the URL gh printed, which may be empty. Both
// --pr and finalize = pr|merge use it; callers resolve the branch and base.
// The PR body's diff stats are measured against target.statsBase when set, otherwise base.
func createPullRequest(ctx context.Context, ghPath string, gitSvc *git.Service, branch, base string,
	target closeoutTarget) (string, error) {
	statsBase := base
	if target.statsBase != "" {
		statsBase = target.statsBase
	}
	// measured against the branch tip, so an explicitly named feature need not be checked out
	stats, err := gitSvc.BranchDiffStats(statsBase, branch)
	if err != nil {
		return "", fmt.Errorf("calculate PR diff stats for %q against %q: %w", branch, statsBase, err)
	}

	title, body, err := buildReportPRTitleBody(gitSvc, target, branch, stats, os.Stderr)
	if err != nil {
		return "", err
	}
	if metadataErr := validatePRMetadata(title, body); metadataErr != nil {
		return "", metadataErr
	}
	repoSpec, err := validateGitHubOrigin(ctx, ghPath, gitSvc)
	if err != nil {
		return "", err
	}
	if pushErr := gitSvc.PushContext(ctx, branch); pushErr != nil {
		return "", fmt.Errorf("push PR branch: %w", pushErr)
	}

	cmd := exec.CommandContext(ctx, ghPath, "pr", "create", "--repo", repoSpec,
		"--base", base, "--head", branch,
		"--title", title, "--body-file", "-")
	cmd.Dir = gitSvc.Root()
	cmd.Stdin = strings.NewReader(body)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		details := strings.TrimSpace(stderr.String() + "\n" + string(out))
		return "", fmt.Errorf("create GitHub PR: %w: %s", err, details)
	}
	return strings.TrimSpace(string(out)), nil
}

func validateGitHubOrigin(ctx context.Context, ghPath string, gitSvc *git.Service) (string, error) {
	originURL, err := gitSvc.OriginURL()
	if err != nil {
		return "", fmt.Errorf("validate GitHub origin: %w", err)
	}
	repoSpec, err := githubRepoSpec(originURL)
	if err != nil {
		return "", fmt.Errorf("validate GitHub origin: %w", err)
	}
	pushURLs, err := gitSvc.OriginPushURLs()
	if err != nil {
		return "", fmt.Errorf("validate GitHub origin: %w", err)
	}
	for _, pushURL := range pushURLs {
		pushRepoSpec, pushErr := githubRepoSpec(pushURL)
		if pushErr != nil {
			return "", fmt.Errorf("validate GitHub origin push destination: %w", pushErr)
		}
		if !strings.EqualFold(pushRepoSpec, repoSpec) {
			return "", fmt.Errorf("validate GitHub origin: push destination %q does not match PR repository %q", pushRepoSpec, repoSpec)
		}
	}
	cmd := exec.CommandContext(ctx, ghPath, "repo", "view", repoSpec,
		"--json", "nameWithOwner", "--jq", ".nameWithOwner")
	cmd.Dir = gitSvc.Root()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("validate GitHub origin with gh: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if strings.TrimSpace(string(out)) == "" {
		return "", errors.New("validate GitHub origin with gh: repository lookup returned no name")
	}
	return repoSpec, nil
}

func githubRepoSpec(remoteURL string) (string, error) {
	remoteURL = strings.TrimSpace(remoteURL)
	if remoteURL == "" {
		return "", errors.New("origin URL is empty")
	}

	var host, repoPath string
	if strings.Contains(remoteURL, "://") {
		parsed, err := url.Parse(remoteURL)
		if err != nil || parsed.Hostname() == "" {
			return "", errors.New("origin is not a valid hosted repository URL")
		}
		host, repoPath = parsed.Hostname(), parsed.Path
	} else {
		colon := strings.IndexByte(remoteURL, ':')
		if colon <= 0 || strings.ContainsAny(remoteURL[:colon], `/\\`) {
			return "", errors.New("origin is not a GitHub repository URL")
		}
		host = remoteURL[:colon]
		if at := strings.LastIndexByte(host, '@'); at >= 0 {
			host = host[at+1:]
		}
		repoPath = remoteURL[colon+1:]
	}

	parts := strings.Split(strings.TrimSuffix(strings.Trim(repoPath, "/"), ".git"), "/")
	if host == "" || len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", errors.New("origin is not a GitHub owner/repository URL")
	}
	if strings.EqualFold(host, "github.com") {
		return parts[0] + "/" + parts[1], nil
	}
	return host + "/" + parts[0] + "/" + parts[1], nil
}

func runCloseoutCommand(ctx context.Context, o opts, cfg *config.Config, colors *progress.Colors) error {
	if cfg.VcsCommand == "" || cfg.VcsCommand == "git" {
		if _, err := os.Stat(".git"); err != nil {
			return errors.New("must run from repository root (no .git directory found); run from the repo root")
		}
	}
	gitSvc, err := openGitService(colors, cfg.VcsCommand)
	if err != nil {
		return fmt.Errorf("open git repo: %w", err)
	}
	target := closeoutTarget{identifier: o.PlanFile, plansDir: cfg.PlansDir}
	if reportRequested(o) {
		return runReportCommand(ctx, gitSvc, target, os.Stdout)
	}
	rep := cmux.New("", cmux.Models{})
	if mergeRequested(o) {
		return runMergeCommand(ctx, gitSvc, o.Merge, target, rep, os.Stdout)
	}
	return runPRCommand(ctx, gitSvc, o.PR, target, rep, os.Stdout)
}

// buildPRTitleBody derives PR metadata from the plan associated with branch. Completed plans
// are preferred, while the active plans directory covers worktree runs whose archival commit
// exists only on the base branch.
func buildPRTitleBody(repoRoot, plansDir, branch string, stats git.DiffStats) (title, body string, err error) {
	title = branch
	planPath, err := findPRPlan(repoRoot, plansDir, branch)
	if err != nil {
		return "", "", err
	}
	var overview string
	if planPath != "" {
		content, readErr := readPRPlan(repoRoot, planPath)
		if readErr != nil {
			return "", "", fmt.Errorf("read PR plan: %w", readErr)
		}
		title, overview = parsePRPlan(string(content), branch)
	}

	statsText := fmt.Sprintf("## Changes\n\n- Files changed: %d\n- Additions: %d\n- Deletions: %d", stats.Files, stats.Additions, stats.Deletions)
	if overview == "" {
		return title, statsText, nil
	}
	return title, overview + "\n\n" + statsText, nil
}

const (
	maxPRPlanSize           int64 = 1 << 20
	maxPRProgressHeaderSize int64 = 64 << 10
	maxPRTitleRunes               = 256
	maxPRBodyRunes                = 65_536
)

func validatePRMetadata(title, body string) error {
	if utf8.RuneCountInString(title) > maxPRTitleRunes {
		return fmt.Errorf("PR title exceeds %d-character GitHub limit", maxPRTitleRunes)
	}
	if utf8.RuneCountInString(body) > maxPRBodyRunes {
		return fmt.Errorf("PR body exceeds %d-character GitHub limit", maxPRBodyRunes)
	}
	return nil
}

// readPRPlan reads a bounded regular file below repoRoot without following symlinked path
// components. The identity check also rejects a file swapped between inspection and open.
func readPRPlan(repoRoot, path string) ([]byte, error) {
	root, err := filepath.Abs(repoRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve repository root: %w", err)
	}
	target, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve plan path: %w", err)
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errors.New("plan path is outside repository root")
	}

	current := root
	var inspected os.FileInfo
	for component := range strings.SplitSeq(rel, string(filepath.Separator)) {
		current = filepath.Join(current, component)
		inspected, err = os.Lstat(current)
		if err != nil {
			return nil, fmt.Errorf("inspect plan path: %w", err)
		}
		if inspected.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("plan path contains a symlink")
		}
	}
	if inspected == nil || !inspected.Mode().IsRegular() {
		return nil, errors.New("plan is not a regular file")
	}
	if inspected.Size() > maxPRPlanSize {
		return nil, fmt.Errorf("plan exceeds %d-byte size limit", maxPRPlanSize)
	}

	f, err := os.Open(target) //nolint:gosec // every component was constrained and inspected above
	if err != nil {
		return nil, fmt.Errorf("open plan: %w", err)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect opened plan: %w", err)
	}
	if !opened.Mode().IsRegular() || !os.SameFile(inspected, opened) {
		return nil, errors.New("plan changed while being opened")
	}
	content, err := io.ReadAll(io.LimitReader(f, maxPRPlanSize+1))
	if err != nil {
		return nil, fmt.Errorf("read plan: %w", err)
	}
	if int64(len(content)) > maxPRPlanSize {
		return nil, fmt.Errorf("plan exceeds %d-byte size limit", maxPRPlanSize)
	}
	return content, nil
}

// plansDirPath resolves the configured plans directory against repoRoot. an empty setting falls
// back to the embedded default so PR metadata keeps working without loaded configuration, and an
// absolute setting inside the repository is re-anchored at repoRoot so the resulting plan paths
// stay comparable to the root Git reports even when the checkout sits behind a symlink.
func plansDirPath(repoRoot, plansDir string) string {
	if plansDir == "" {
		plansDir = filepath.Join("docs", "plans")
	}
	if !filepath.IsAbs(plansDir) {
		return filepath.Join(repoRoot, plansDir)
	}
	root, rootErr := filepath.EvalSymlinks(repoRoot)
	dir, dirErr := filepath.EvalSymlinks(plansDir)
	if rootErr != nil || dirErr != nil {
		return plansDir
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return plansDir
	}
	return filepath.Join(repoRoot, rel)
}

func findPRPlan(repoRoot, plansDir, branch string) (string, error) {
	recordedPath, err := findRecordedPRPlan(repoRoot, branch)
	if err != nil {
		return "", err
	}
	if recordedPath != "" {
		return recordedPath, nil
	}

	root := plansDirPath(repoRoot, plansDir)
	if !pathWithin(root, repoRoot) {
		// readPRPlan confines plan reads to the repository, so a plans_dir pointing outside it
		// yields no metadata and a stats-only PR body rather than a fatal read error
		return "", nil
	}
	dirs := []string{filepath.Join(root, "completed"), root}
	var fallbackPath string
	for _, dir := range dirs {
		exactPath, candidateFallback, findErr := findPRPlanInDir(repoRoot, dir, branch)
		if findErr != nil {
			return "", findErr
		}
		if exactPath != "" {
			return exactPath, nil
		}
		if fallbackPath == "" {
			fallbackPath = candidateFallback
		}
	}
	return fallbackPath, nil
}

func findPRPlanInDir(repoRoot, dir, branch string) (exactPath, fallbackPath string, err error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("list PR plans in %q: %w", dir, err)
	}

	var exactTime time.Time
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".md" || plan.ExtractBranchName(entry.Name()) != branch {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return "", "", fmt.Errorf("inspect associated PR plan %q: %w", entry.Name(), infoErr)
		}
		if exactPath == "" || info.ModTime().After(exactTime) {
			exactPath, exactTime = filepath.Join(dir, entry.Name()), info.ModTime()
		}
	}

	var fallbackTime time.Time
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".md" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		content, readErr := readPRPlan(repoRoot, path)
		if readErr != nil {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		if planMentionsBranch(string(content), branch) &&
			(fallbackPath == "" || info.ModTime().After(fallbackTime)) {
			fallbackPath, fallbackTime = path, info.ModTime()
		}
	}
	return exactPath, fallbackPath, nil
}

// findRecordedPRPlan uses the progress header's exact branch-to-plan association. This covers
// arbitrary --branch overrides without guessing from a slash-delimited branch basename.
func findRecordedPRPlan(repoRoot, branch string) (string, error) {
	assocs, err := readProgressAssociations(repoRoot)
	if err != nil {
		return "", err
	}
	var matched string
	var matchedTime time.Time
	for _, assoc := range assocs {
		// planPath is empty when the recorded plan names no file inside the repository; the PR body
		// is read from it, so only a repo-contained path is usable here
		if assoc.branch != branch || assoc.planPath == "" {
			continue
		}
		if matched == "" || assoc.modTime.After(matchedTime) {
			matched, matchedTime = assoc.planPath, assoc.modTime
		}
	}
	return matched, nil
}

// recordedBranchForPlan returns the branch the most recent run associated with planFile, or an
// empty string when no run recorded it. A plan filename only implies a branch when the run used
// no --branch override, so close-out resolution consults the recorded association first rather
// than merging and deleting an unrelated branch that happens to carry the derived name.
// progressRoots are the checkouts that can hold the records, which progressRecordRoots resolves;
// the newest matching record across all of them wins.
func recordedBranchForPlan(progressRoots []string, planFile string) (string, error) {
	target := planAssociationKey(planFile)
	var assocs []progressAssociation
	for _, root := range progressRoots {
		found, err := readProgressAssociations(root)
		if err != nil {
			return "", err
		}
		assocs = append(assocs, found...)
	}
	var matched string
	var matchedTime time.Time
	for _, assoc := range assocs {
		// match the path the record actually names, not its repo-contained resolution: this lookup
		// only needs the branch, so a plan the repository does not contain - an out-of-tree
		// plans_dir, or a checkout moved since the run - must still supply it
		if planAssociationKey(assoc.recordedPlan) != target {
			continue
		}
		// a review-only or plan-creation run over the same plan writes its own record, in the same
		// directory and with a later mtime than the run that created the branch. its Branch header
		// names whatever was checked out then, so honoring it would resolve the close-out to an
		// unrelated branch and merge and delete it
		if !recordedBranchIsFeature(assoc.mode) {
			continue
		}
		if matched == "" || assoc.modTime.After(matchedTime) {
			matched, matchedTime = assoc.branch, assoc.modTime
		}
	}
	return matched, nil
}

// planAssociationKey reduces a plan path to the identity used to match a progress record against a
// resolved plan file. loopai already keys plans by filename everywhere - branch derivation, PR plan
// lookup, and completed/ archiving all do - and matching that way survives the ways the two paths
// legitimately diverge: a case-insensitive filesystem handing back the caller's spelling, the
// record naming the completed/ copy while the lookup found the active one, the record living in
// the primary checkout while the lookup ran in a linked worktree, and a plans directory outside
// the repository. Comparing absolute paths misses all of them, and a miss is the dangerous
// direction: it falls back to deriving the branch from the filename, which is exactly what the
// recorded value exists to override.
func planAssociationKey(path string) string {
	return strings.ToLower(filepath.Base(path))
}

// progressAssociation pairs a branch with the plan file a past run recorded for it.
type progressAssociation struct {
	recordedPlan string // plan path exactly as the record names it
	planPath     string // recordedPlan resolved inside repoRoot, empty when it names no file there
	branch       string
	mode         string // run mode from the record header, empty when the record names none
	modTime      time.Time
}

// recordedBranchIsFeature reports whether a record's mode means its Branch header names the
// branch that run created. only task-executing modes create one; --review, --external-only, and
// plan creation all record whatever branch happened to be checked out, which is unrelated to the
// plan and may be the base branch or "unknown" on detached HEAD. an unrecognized or absent mode
// is accepted, since dropping a valid association falls back to deriving the branch from the plan
// filename - exactly what the recorded value exists to override.
func recordedBranchIsFeature(mode string) bool {
	switch processor.Mode(mode) {
	case processor.ModeReview, processor.ModeCodexOnly, processor.ModePlan:
		return false
	default:
		return true
	}
}

// readProgressAssociations collects the branch-to-plan pairings recorded in progress headers.
// records naming no plan at all are skipped; a plan the repository does not contain still yields a
// pair with an empty planPath, since only the PR-metadata consumer needs a readable in-repo file.
func readProgressAssociations(repoRoot string) ([]progressAssociation, error) {
	dir := filepath.Join(repoRoot, ".loopai", "progress")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list progress records: %w", err)
	}

	var assocs []progressAssociation
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".txt" || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		info, infoErr := entry.Info()
		if infoErr != nil {
			return nil, fmt.Errorf("inspect progress record %q: %w", entry.Name(), infoErr)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		f, openErr := os.Open(path) //nolint:gosec // direct regular-file child of the fixed progress directory
		if openErr != nil {
			return nil, fmt.Errorf("open progress record %q: %w", entry.Name(), openErr)
		}
		content, readErr := io.ReadAll(io.LimitReader(f, maxPRProgressHeaderSize))
		closeErr := f.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read progress record %q: %w", entry.Name(), readErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close progress record %q: %w", entry.Name(), closeErr)
		}
		planPath, branch, mode := parseProgressAssociation(string(content))
		if branch == "" || planPath == "" || planPath == "(no plan - review only)" {
			continue
		}
		assocs = append(assocs, progressAssociation{
			recordedPlan: planPath,
			planPath:     resolveRecordedPlan(repoRoot, planPath),
			branch:       branch,
			mode:         mode,
			modTime:      info.ModTime(),
		})
	}
	return assocs, nil
}

// parseProgressAssociation reads the association fields from a progress record's header block.
// Parsing stops at the dashed separator or blank line that closes the header, never at a set of
// collected fields: Mode is absent from records written before the header carried it, so requiring
// it would run the scan into the log body, where executor output beginning with "Plan: " or
// "Branch: " would overwrite the header values and misdirect the close-out to another branch.
func parseProgressAssociation(content string) (planPath, branch, mode string) {
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "---") {
			break
		}
		switch {
		case strings.HasPrefix(line, "Plan: "):
			planPath = strings.TrimSpace(strings.TrimPrefix(line, "Plan: "))
		case strings.HasPrefix(line, "Branch: "):
			branch = strings.TrimSpace(strings.TrimPrefix(line, "Branch: "))
		case strings.HasPrefix(line, "Mode: "):
			mode = strings.TrimSpace(strings.TrimPrefix(line, "Mode: "))
		}
	}
	return planPath, branch, mode
}

func resolveRecordedPlan(repoRoot, recorded string) string {
	candidate := recorded
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(repoRoot, candidate)
	}
	if filepath.Base(filepath.Dir(candidate)) != "completed" {
		completed := filepath.Join(filepath.Dir(candidate), "completed", filepath.Base(candidate))
		if resolved := recordedPlanInRepo(repoRoot, completed); resolved != "" {
			return resolved
		}
	}
	return recordedPlanInRepo(repoRoot, candidate)
}

// recordedPlanInRepo returns path re-anchored at repoRoot when it names a regular file inside the
// repository, and an empty string otherwise. A progress record stores the path the run saw, while
// Git reports worktree roots with symlinks resolved, so a purely lexical containment test drops
// valid records wherever the checkout sits behind a symlink - every macOS temporary directory,
// via /var and /tmp. Re-anchoring rather than returning the recorded spelling keeps the result
// acceptable to readPRPlan's own containment check.
func recordedPlanInRepo(repoRoot, path string) string {
	// Lstat, not Stat: a symlinked plan is not a regular file and must not resolve
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	if pathWithin(path, repoRoot) {
		return path
	}
	root, rootErr := filepath.EvalSymlinks(repoRoot)
	dir, dirErr := filepath.EvalSymlinks(filepath.Dir(path))
	if rootErr != nil || dirErr != nil {
		return ""
	}
	resolved := filepath.Join(dir, filepath.Base(path))
	rel, err := filepath.Rel(root, resolved)
	if err != nil || !pathWithin(resolved, root) {
		return ""
	}
	return filepath.Join(repoRoot, rel)
}

func planMentionsBranch(content, branch string) bool {
	if branch == "" {
		return false
	}
	for searchFrom := 0; searchFrom+len(branch) <= len(content); {
		relative := strings.Index(content[searchFrom:], branch)
		if relative < 0 {
			return false
		}
		idx := searchFrom + relative
		beforeOK := branchBoundaryBefore(content, idx)
		after := idx + len(branch)
		afterOK := branchBoundaryAfter(content, after)
		if beforeOK && afterOK {
			return true
		}
		searchFrom = idx + 1
	}
	return false
}

func branchBoundaryBefore(content string, idx int) bool {
	if idx == 0 {
		return true
	}
	if content[idx-1] != '.' {
		return !isBranchTokenByte(content[idx-1])
	}
	return idx == 1 || !isBranchTokenByte(content[idx-2])
}

func branchBoundaryAfter(content string, idx int) bool {
	if idx == len(content) {
		return true
	}
	if content[idx] != '.' {
		return !isBranchTokenByte(content[idx])
	}
	return idx+1 == len(content) || !isBranchTokenByte(content[idx+1])
}

func isBranchTokenByte(ch byte) bool {
	return ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' ||
		ch == '-' || ch == '_' || ch == '.' || ch == '/'
}

func parsePRPlan(content, fallbackTitle string) (title, overview string) {
	title = fallbackTitle
	lines := strings.Split(content, "\n")
	for _, line := range lines {
		if heading, ok := strings.CutPrefix(line, "# "); ok && strings.TrimSpace(heading) != "" {
			title = strings.TrimSpace(heading)
			break
		}
	}

	overviewStart := -1
	for idx, line := range lines {
		if strings.TrimSpace(line) == "## Overview" {
			overviewStart = idx + 1
			continue
		}
		if overviewStart >= 0 && strings.HasPrefix(strings.TrimSpace(line), "## ") {
			overview = strings.TrimSpace(strings.Join(lines[overviewStart:idx], "\n"))
			return title, overview
		}
	}
	if overviewStart >= 0 {
		overview = strings.TrimSpace(strings.Join(lines[overviewStart:], "\n"))
	}
	return title, overview
}

// initLocal creates .loopai/ config directory in current project.
// requires running from repository root to avoid creating config in a subdirectory
// that would never be found during normal execution.
func initLocal(configDir string) error {
	// check for the Git repository root marker to prevent creating
	// config in subdirectories where loopai won't find it during normal execution.
	// when a custom VCS backend is configured (not "git"), validate the repo
	// by running the configured command with rev-parse --show-toplevel.
	hasGit := fileExists(".git")
	if !hasGit {
		cfg, loadErr := config.LoadReadOnly(configDir)
		if loadErr != nil || cfg.VcsCommand == "" || cfg.VcsCommand == "git" {
			return errors.New("must run from repository root (no .git directory found); cd to the repository root before running --init")
		}
		// custom VCS backend configured — validate repo root using the backend command
		if validErr := validateRepoRoot(cfg.VcsCommand); validErr != nil {
			return fmt.Errorf("must run from repository root (%w)", validErr)
		}
	}

	const localDir = ".loopai"
	if err := config.InitLocal(localDir); err != nil {
		return fmt.Errorf("init local config: %w", err)
	}
	fmt.Printf("local config initialized in %s/\n", localDir)
	return nil
}

// fileExists returns true if the path exists (file or directory).
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// validateRepoRoot runs the configured VCS command to check we're at the repo root.
// stricter than newExternalBackend (which only validates "inside a repo"):
// here we require cwd == repo root so .loopai/ is created at the right level.
func validateRepoRoot(vcsCommand string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, vcsCommand, "rev-parse", "--show-toplevel")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("custom VCS backend %q cannot validate repository: %w\n%s", vcsCommand, err, strings.TrimSpace(string(out)))
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		return errors.New("VCS returned empty repository root")
	}
	// resolve symlinks for consistent comparison (macOS /var -> /private/var)
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return fmt.Errorf("resolve repo root: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("get working directory: %w", err)
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	if root != cwd {
		return fmt.Errorf("not at repository root (root is %s); cd %q and re-run", root, root)
	}
	return nil
}

// dumpDefaults extracts raw embedded defaults to the specified directory.
func dumpDefaults(dir string) error {
	if err := config.DumpDefaults(dir); err != nil {
		return fmt.Errorf("dump defaults: %w", err)
	}
	fmt.Printf("defaults extracted to %s\n", dir)
	return nil
}

// toRelPath converts an absolute path to relative (from cwd). returns original on error.
func toRelPath(p string) string {
	cwd, err := os.Getwd()
	if err != nil {
		return p
	}
	rel, err := filepath.Rel(cwd, p)
	if err != nil {
		return p
	}
	// if relative path escapes too far (e.g. worktree -> main repo), use absolute path instead
	if strings.HasPrefix(rel, "../../") {
		return p
	}
	return rel
}

// isResetOnly returns true if --reset was the only meaningful flag/arg specified.
// this allows reset to work standalone (exit after reset) while also supporting
// combined usage like "loopai --reset docs/plans/feature.md".
func isResetOnly(o opts) bool {
	return o.PlanFile == "" &&
		!o.Review &&
		!o.ExternalOnly &&
		!o.TasksOnly &&
		!o.Serve &&
		o.PlanDescription == "" &&
		len(o.Watch) == 0 &&
		o.DumpDefaults == "" &&
		!o.Init
}

// startInterruptWatcher prints immediate feedback when context is canceled.
// if graceful shutdown doesn't complete within 5 seconds, force exits.
// cleanup, if not nil, is called only on the force-exit (5s timeout) path before
// os.Exit; it gets an additional bounded wait (2s, via runCleanupBounded) so a
// stuck cleanup cannot prevent the exit — worst-case total is ~7s after cancel.
// returns a cleanup function that must be called (via defer) to prevent goroutine leaks.
func startInterruptWatcher(ctx context.Context, cleanup func()) func() {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			fmt.Fprintf(os.Stderr, "\ninterrupting... (force exit in 5s)\n")
			select {
			case <-time.After(5 * time.Second):
				fmt.Fprintf(os.Stderr, "force exit\n")
				runCleanupBounded(cleanup, 2*time.Second)
				os.Exit(1)
			case <-done:
			}
		case <-done:
		}
	}()
	return func() { close(done) }
}

// forceExitCleanup builds the callback the interrupt watcher runs right before os.Exit on the
// force-exit path. the holders run concurrently but the callback waits for all of them: a stuck
// git worktree removal must not be what leaves the cmux spinner hanging forever, and vice versa,
// while runCleanupBounded's timeout bounds the total. spawning a holder without waiting would
// simply lose the race against os.Exit, which never runs defers.
func forceExitCleanup(restoreTerminal func(), holders ...*cleanupHolder) func() {
	return func() {
		restoreTerminal()
		var wg sync.WaitGroup
		for _, h := range holders {
			wg.Go(h.call)
		}
		wg.Wait()
	}
}

// runCleanupBounded runs cleanup in a separate goroutine and waits for it to
// finish, but no longer than timeout. this bounds the force-exit path: cleanup
// shares a sync.Once with the graceful shutdown's deferred worktree cleanup, so
// when that cleanup is already in flight and stuck (e.g. a hanging git worktree
// remove), calling it directly would block inside Once.Do forever and os.Exit
// would never be reached.
func runCleanupBounded(cleanup func(), timeout time.Duration) {
	if cleanup == nil {
		return
	}
	doneCh := make(chan struct{})
	go func() {
		cleanup()
		close(doneCh)
	}()
	select {
	case <-doneCh:
	case <-time.After(timeout):
		fmt.Fprintf(os.Stderr, "cleanup did not finish in time, exiting anyway\n")
	}
}

// applyFinalizeOverride applies --finalize and then --skip-finalize, so skipping wins
// over an explicit mode given in the same invocation.
func applyFinalizeOverride(o opts, cfg *config.Config) {
	if o.Finalize != "" {
		cfg.Finalize = o.Finalize
		cfg.FinalizeSet = true
	}
	if o.SkipFinalize {
		cfg.Finalize = config.FinalizeNone
		cfg.FinalizeSet = true
	}
}

// applyReportingOverrides resolves optional host reporting. A --journal-dir run reports to its host
// through the journal, so Orca titles are turned off as for a detached run: no setup title is left
// on a terminal no reporter finishes, and launch history records a plain CLI launch.
func applyReportingOverrides(o opts, cfg *config.Config) {
	cfg.Orca = enabledByCLI(cfg.Orca, o.Orca) && o.JournalDir == ""
}

// applyWorktreeOverride resolves worktree mode: --worktree enables it, --journal-dir disables it, and
// --commit needs it enabled from either the flag or config. A --journal-dir run executes in the
// checkout its host prepared, so a use_worktree config value must not move it into a worktree of its
// own; --worktree itself is refused with the flag by validateJournalDirFlags.
func applyWorktreeOverride(o opts, cfg *config.Config) error {
	if o.Worktree {
		cfg.WorktreeEnabled = true
	}
	if o.JournalDir != "" {
		cfg.WorktreeEnabled = false
	}
	if o.Commit && !cfg.WorktreeEnabled {
		return errors.New("--commit requires --worktree")
	}
	return nil
}

// applyCLIOverrides applies CLI flag overrides to config.
// uses opts.*Set bools (populated by markFlagsSet) to detect explicitly-set zero values
// so that e.g. --idle-timeout 0 can disable a non-zero config value.
// returns an error if a post-merge validation fails (e.g. --pass-claude-md requires
// codex executor, which may come from config file rather than CLI).
func applyCLIOverrides(o opts, cfg *config.Config) error {
	applyFinalizeOverride(o, cfg)
	if o.ReviewCadence != "" {
		cfg.ReviewCadence = o.ReviewCadence
		cfg.ReviewCadenceSet = true
	}
	if o.PreserveAnthropicAPIKey {
		cfg.PreserveAnthropicAPIKey = true
	}
	applyReportingOverrides(o, cfg)
	if err := applyWorktreeOverride(o, cfg); err != nil {
		return err
	}
	if o.Wait > 0 || (o.Wait == 0 && o.waitSet) {
		cfg.WaitOnLimit = o.Wait
		cfg.WaitOnLimitSet = true
	}
	if o.SessionTimeout > 0 || (o.SessionTimeout == 0 && o.sessionTimeoutSet) {
		cfg.SessionTimeout = o.SessionTimeout
		cfg.SessionTimeoutSet = true
	}
	if o.IdleTimeout > 0 || (o.IdleTimeout == 0 && o.idleTimeoutSet) {
		cfg.IdleTimeout = o.IdleTimeout
		cfg.IdleTimeoutSet = true
	}
	if o.claudeCommandSet {
		cfg.ClaudeCommand = o.ClaudeCommand
	}
	if o.claudeArgsSet {
		cfg.ClaudeArgs = o.ClaudeArgs
		cfg.ClaudeArgsSet = true
	}
	if o.codexArgsSet {
		// assigning unconditionally under the set guard is what clears an inherited
		// config value on an explicit --codex-args=; empty extras append nothing, so
		// unlike claude args there is nothing downstream that needs "set" vs "unset"
		cfg.CodexArgs = o.CodexArgs
	}
	if o.externalReviewersSet {
		cfg.ExternalReviewers = o.ExternalReviewers
		cfg.ExternalReviewersSet = true
	}
	if o.customReviewScriptSet {
		cfg.CustomReviewScript = o.CustomReviewScript
	}
	return applyPhaseProviders(o, cfg)
}

// applyPhaseProviders merges --pass-claude-md and stores the provider resolved for every
// phase in cfg, where the processor reads it.
func applyPhaseProviders(o opts, cfg *config.Config) error {
	if o.PassClaudeMd {
		cfg.PassClaudeMd = true
	}
	providers, err := resolvePhaseProviders(o, cfg)
	if err != nil {
		return err
	}
	cfg.PlanProvider, cfg.TaskProvider, cfg.ReviewProvider = providers.Plan, providers.Task, providers.Review
	return nil
}

func enabledByCLI(configured, requested bool) bool {
	return configured || requested
}

// phaseProviders is the provider each phase runs on, taken from its spec's prefix.
type phaseProviders struct {
	Plan, Task, Review string
}

// resolvePhaseProviders resolves the provider of every phase after config merging. An unset
// task_model means claude by default, not by inference, and an unset plan_model or
// review_model inherits task_model whole, provider included. An invalid spec resolves to
// claude here; startup validation reports it. --pass-claude-md needs a codex executor to
// read it, so it is rejected unless the task or the review phase runs on codex.
func resolvePhaseProviders(o opts, cfg *config.Config) (phaseProviders, error) {
	providers := phaseProviders{
		Plan:   specProvider(resolvePlanSpec(o, cfg)),
		Task:   specProvider(resolveSpec(o.TaskModel, cfg.TaskModel)),
		Review: specProvider(resolveReviewSpec(o, cfg)),
	}
	if (o.PassClaudeMd || cfg.PassClaudeMd) &&
		providers.Task != config.ExecutorCodex && providers.Review != config.ExecutorCodex {
		// an invalid spec resolved to claude above, so it is what tripped the gate: a config
		// that still reads task_model = gpt-6.2-astra must get the prefixed rewrite, not this
		if specErr := validateModelSpecs(o, cfg); specErr != nil {
			return providers, specErr
		}
		return providers, errors.New("--pass-claude-md / pass_claude_md requires codex as the task or review provider, " +
			"e.g. --task-model codex:<model>")
	}
	return providers, nil
}

// isFlagSet returns true if the named CLI flag was explicitly provided on the command line.
func isFlagSet(parser *flags.Parser, name string) bool {
	if parser == nil {
		return false
	}
	opt := parser.FindOptionByLongName(name)
	// IsSet alone also reports true when go-flags applied a `default:"..."` tag value
	// (e.g. max-external-iterations, review-patience), which would make every run look
	// like an explicit CLI invocation; only a non-default set counts as user-provided.
	return opt != nil && opt.IsSet() && !opt.IsSetDefault()
}

// resolveMaxIterations returns the effective max iterations value.
// precedence: explicit CLI flag > config file > built-in default (50).
// CLI value of 0 means "not set" (go-flags default when no default tag).
func resolveMaxIterations(cliValue int, cfg *config.Config) int {
	if cliValue > 0 {
		return cliValue
	}
	if cfg.MaxIterationsSet {
		return cfg.MaxIterations
	}
	return 50
}

// resolveDefaultBranch returns the default branch using precedence: CLI flag > config > auto-detect.
func resolveDefaultBranch(cliRef, configBranch, autoDetected string) string {
	if cliRef != "" {
		return cliRef
	}
	if configBranch != "" {
		return configBranch
	}
	return autoDetected
}

// remoteBranchPrefix is the remote-tracking form branch auto-detection may produce
// (e.g. "origin/main"); it names the same branch as the local ref without it.
const remoteBranchPrefix = "origin/"

// resolveBaseRefs resolves the two bases a run needs: branchBase for non-worktree branch creation
// and diffBase for review diffs and the {{DEFAULT_BRANCH}} template variable. In worktree mode,
// branchBase remains the configured/auto-detected default because worktree creation uses current
// HEAD; --base-ref is purely a diff base. branchMode says whether the run creates a branch at all:
// review modes never do, so their --base-ref is also a pure diff base.
func resolveBaseRefs(gitSvc *git.Service, cliBaseRef, configBranch string, branchMode, worktreeMode bool) (branchBase, diffBase string, err error) {
	autoDetected := gitSvc.GetDefaultBranch()
	diffBase = resolveDefaultBranch(cliBaseRef, configBranch, autoDetected)
	defaultBranch := resolveDefaultBranch("", configBranch, autoDetected)

	if !branchMode || cliBaseRef == "" || worktreeMode {
		return defaultBranch, diffBase, nil
	}

	branchBase, err = resolveBranchBase(cliBaseRef, localBranchRef(gitSvc, cliBaseRef), defaultBranch,
		getCurrentBranch(gitSvc))
	if err != nil {
		return "", "", err
	}
	return branchBase, diffBase, nil
}

// localBranchRef returns the local branch named by ref, or "" when ref names something else.
// a remote-tracking form like "origin/main" resolves to the local branch it tracks, because
// that is exactly what branch auto-detection produces and what the rest of the code compares
// against after stripping the prefix.
func localBranchRef(gitSvc *git.Service, ref string) string {
	if gitSvc.BranchExists(ref) {
		return ref
	}
	if local := strings.TrimPrefix(ref, remoteBranchPrefix); local != ref && gitSvc.BranchExists(local) {
		return local
	}
	return ""
}

// resolveFinalize reports whether the finalize base sync runs for req and the base branch it merges.
// finalizeModeFor decides whether it runs; without a git service the base stays empty and the
// phase reports itself blocked.
func resolveFinalize(req executePlanRequest) (enabled bool, base string) {
	if finalizeModeFor(req) == config.FinalizeNone {
		return false, ""
	}
	if req.GitSvc != nil {
		base = finalizeBaseBranch(req.GitSvc, req.BaseRef, req.Config.DefaultBranch)
	}
	return true, base
}

// finalizeBaseBranch returns the branch finalize merges from origin: the branch --base-ref names
// when it is a local branch or an origin/ remote-tracking branch, otherwise the configured or
// auto-detected default branch, without the origin/ prefix. A commit-hash --base-ref is a diff
// base only and has no remote counterpart.
func finalizeBaseBranch(gitSvc *git.Service, baseRef, configBranch string) string {
	if local := localBranchRef(gitSvc, baseRef); local != "" {
		return local
	}
	// a remote-only base such as origin/release must not fall back to merging the default branch
	if name := strings.TrimPrefix(baseRef, remoteBranchPrefix); name != baseRef && name != "" {
		if ok, err := gitSvc.RevisionExistsContext(context.Background(), "refs/remotes/"+baseRef); err == nil && ok {
			return name
		}
	}
	return strings.TrimPrefix(resolveDefaultBranch("", configBranch, gitSvc.GetDefaultBranch()), remoteBranchPrefix)
}

// finalizeModeFor returns the finalize mode that applies to req: none when finalize is off, for a
// chain member other than the last, and under --tasks-only, which never reaches the finalize
// phase. Review-only modes review a branch they did not create, so pr and merge degrade to sync.
func finalizeModeFor(req executePlanRequest) string {
	if req.Config == nil || req.ChainNotLast {
		return config.FinalizeNone
	}
	mode := req.Config.EffectiveFinalize()
	switch req.Mode {
	case processor.ModeFull:
		return mode
	case processor.ModeReview, processor.ModeCodexOnly:
		if mode == config.FinalizePR || mode == config.FinalizeMerge {
			return config.FinalizeSync
		}
		return mode
	default:
		return config.FinalizeNone
	}
}

// finalizeStartupWarning explains a configured finalize mode the run cannot honor, or returns "".
func finalizeStartupWarning(req executePlanRequest) string {
	if req.Config == nil || req.ChainNotLast {
		return ""
	}
	configured, effective := req.Config.EffectiveFinalize(), finalizeModeFor(req)
	switch {
	case configured == effective:
		return ""
	case effective == config.FinalizeNone:
		return fmt.Sprintf("finalize = %s has no effect under --tasks-only, which runs no review pipeline", configured)
	default:
		return fmt.Sprintf("finalize = %s opens a pull request only for plan execution; "+
			"--review and --external-only sync with the base only", configured)
	}
}

// reviewCadenceFor returns the review cadence that applies to req: the configured cadence in full
// mode with at least one external reviewer, otherwise end, since only the full pipeline has a
// task phase to review after and an empty chain has nobody to run.
func reviewCadenceFor(req executePlanRequest) string {
	if req.Mode != processor.ModeFull || len(req.ExternalReview.Reviewers) == 0 {
		return config.ReviewCadenceEnd
	}
	return req.Config.EffectiveReviewCadence()
}

// reviewCadenceStartupWarning explains a configured review_cadence = task the run cannot honor,
// or returns "".
func reviewCadenceStartupWarning(req executePlanRequest) string {
	if req.Config.EffectiveReviewCadence() != config.ReviewCadenceTask {
		return ""
	}
	switch req.Mode {
	case processor.ModeFull:
		if len(req.ExternalReview.Reviewers) == 0 {
			return "review_cadence = task has no external reviewers to run; tasks run without per-task review"
		}
		return ""
	case processor.ModeReview:
		return "review_cadence = task has no effect under --review, which runs no task phase"
	case processor.ModeCodexOnly:
		return "review_cadence = task has no effect under --external-only, which runs no task phase"
	case processor.ModeTasksOnly:
		return "review_cadence = task has no effect under --tasks-only, which runs no review pipeline"
	default:
		return ""
	}
}

// finalizeResult is the finalize outcome of a successful run: the base sync from the processor
// and the pull request steps that follow plan archival. incomplete is a finalize stop: the plan's
// work succeeded and the run stays green, so it is reported like an incomplete plan archive.
type finalizeResult struct {
	mode       string
	sync       processor.FinalizeOutcome
	prURL      string
	prOpened   bool
	merged     bool
	incomplete error
}

func (f finalizeResult) syncSucceeded() bool {
	switch f.sync.Status {
	case processor.FinalizeUpToDate, processor.FinalizeMerged, processor.FinalizeResolved:
		return true
	default:
		return false
	}
}

// summaryLines returns the completion-summary lines of a finalize that got somewhere; the
// incomplete reason is printed separately, last.
func (f finalizeResult) summaryLines() []string {
	var lines []string
	if f.syncSucceeded() {
		lines = append(lines, "finalize: "+f.sync.Summary())
	}
	switch {
	case f.prURL != "":
		lines = append(lines, "PR: "+f.prURL)
	case f.prOpened:
		lines = append(lines, "PR opened")
	}
	if f.merged {
		lines = append(lines, "PR merged")
	}
	return lines
}

// statusNote is the short outcome appended to the cmux and Orca done status.
func (f finalizeResult) statusNote() string {
	switch {
	case f.incomplete != nil:
		return "finalize incomplete"
	case f.merged:
		return "PR merged"
	case f.prOpened:
		return "PR opened"
	case f.syncSucceeded():
		return "synced"
	default:
		return ""
	}
}

// notifyText renders the outcome as one notification line.
func (f finalizeResult) notifyText() string {
	var parts []string
	if f.syncSucceeded() {
		parts = append(parts, f.sync.Summary())
	}
	switch {
	case f.merged:
		parts = append(parts, "PR merged")
	case f.prOpened:
		parts = append(parts, "PR opened")
	}
	if f.incomplete != nil {
		parts = append(parts, "incomplete: "+f.incomplete.Error())
	}
	return strings.Join(parts, "; ")
}

// annotate adds the finalize outcome to a completion notification.
func (f finalizeResult) annotate(result notify.Result) notify.Result {
	result.Finalize = f.notifyText()
	result.PRURL = f.prURL
	return result
}

// finalizeLogger receives finalize progress so it lands in the run's progress log.
type finalizeLogger interface {
	Print(format string, args ...any)
	Warn(format string, args ...any)
}

// runFinalizeCloseout completes finalize after plan archival. For pr and merge it pushes the plan
// branch and opens a pull request, and for merge it also waits for the PR checks and merges the
// PR on GitHub. A blocked or missing base sync opens no PR. Every failure becomes the result's
// incomplete reason rather than a run error. It never touches the local base branch and never
// removes a worktree: loopai's own --worktree is removed by the caller as on any run.
func runFinalizeCloseout(ctx context.Context, req executePlanRequest, synced processor.FinalizeOutcome,
	report string, log finalizeLogger) finalizeResult {
	res := finalizeResult{mode: finalizeModeFor(req), sync: synced}
	if res.mode == config.FinalizeNone {
		return res
	}
	switch {
	case synced.Status == processor.FinalizeBlocked:
		res.incomplete = errors.New("base sync " + synced.Summary())
	case !res.syncSucceeded():
		res.incomplete = errors.New("base sync did not run")
	case res.mode != config.FinalizeSync:
		res.incomplete = openFinalizePR(ctx, req, &res, report, log)
	}
	if res.incomplete != nil {
		log.Warn("finalize incomplete: %v", res.incomplete)
	}
	return res
}

// openFinalizePR pushes the plan branch, opens its pull request, and under finalize = merge waits
// for the checks and merges it. It records progress in res and returns the reason it stopped.
func openFinalizePR(ctx context.Context, req executePlanRequest, res *finalizeResult, report string, log finalizeLogger) error {
	ghPath, err := exec.LookPath("gh")
	if err != nil {
		return fmt.Errorf("finalize = %s requires GitHub CLI (gh) in PATH; install it from https://cli.github.com/", res.mode)
	}
	gitSvc := req.GitSvc
	branch, err := gitSvc.CurrentBranch()
	if err != nil {
		return fmt.Errorf("read plan branch: %w", err)
	}
	if branch == "" {
		return errors.New("the plan checkout is on a detached HEAD")
	}
	base := strings.TrimPrefix(res.sync.Base, remoteBranchPrefix)
	if branch == base {
		return fmt.Errorf("plan branch %q is the base branch", branch)
	}
	head, err := gitSvc.HeadHash()
	if err != nil {
		return fmt.Errorf("read plan branch head: %w", err)
	}
	target := closeoutTarget{plansDir: req.Config.PlansDir, statsBase: res.sync.Base, report: report}
	prURL, err := createPullRequest(ctx, ghPath, gitSvc, branch, base, target)
	if err != nil {
		return fmt.Errorf("open pull request: %w", err)
	}
	res.prOpened, res.prURL = true, prURL
	log.Print("finalize: opened pull request %s", prURL)
	if res.mode != config.FinalizeMerge {
		return nil
	}
	if prURL == "" {
		return errors.New("gh printed no pull request URL, so the PR was not merged")
	}
	timeout := req.Config.EffectiveFinalizeChecksTimeout()
	log.Print("finalize: waiting up to %s for pull request checks", timeout)
	// the checks wait emits no output and can outlast the keep-awake idle window
	unpinAwake := req.KeepAwake.Pin()
	err = waitForPRChecks(ctx, ghPath, gitSvc.Root(), prURL, timeout)
	unpinAwake()
	if err != nil {
		return err
	}
	if err := mergePullRequest(ctx, ghPath, gitSvc.Root(), prURL, req.Config.EffectiveFinalizeMergeMethod(), head); err != nil {
		return err
	}
	res.merged = true
	log.Print("finalize: merged pull request %s", prURL)
	return nil
}

// finalizeNoChecksGrace bounds how long finalize = merge keeps asking a fresh PR for checks:
// GitHub registers check suites asynchronously, so "no checks reported" right after creation
// does not yet mean the repository runs none. Tests shorten both values.
var (
	finalizeNoChecksGrace = time.Minute
	finalizeNoChecksRetry = 10 * time.Second
)

// waitForPRChecks waits for the PR checks through gh pr checks --watch, bounded by timeout. A PR
// that still reports no checks once the grace period ends is treated as having none; branch
// protection still applies to the merge that follows.
func waitForPRChecks(ctx context.Context, ghPath, dir, prURL string, timeout time.Duration) error {
	checksCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	graceEnd := time.Now().Add(finalizeNoChecksGrace)
	for {
		out, err := runGH(checksCtx, ghPath, dir, "pr", "checks", prURL, "--watch", "--fail-fast")
		if err == nil {
			return nil
		}
		if checksCtx.Err() != nil {
			return checksWaitError(ctx, checksCtx, timeout)
		}
		if !strings.Contains(out, "no checks reported") {
			return fmt.Errorf("PR checks failed: %s", ghFailureDetail(out, err))
		}
		if !time.Now().Before(graceEnd) {
			return nil
		}
		select {
		case <-checksCtx.Done():
			return checksWaitError(ctx, checksCtx, timeout)
		case <-time.After(finalizeNoChecksRetry):
		}
	}
}

func checksWaitError(parent, checksCtx context.Context, timeout time.Duration) error {
	if parent.Err() == nil && errors.Is(checksCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("PR checks did not finish within %s", timeout)
	}
	return fmt.Errorf("wait for PR checks: %w", checksCtx.Err())
}

// mergePullRequest merges the PR on GitHub with the configured method. --match-head-commit makes
// GitHub refuse the merge when the PR head moved past the commit loopai pushed. No branch is
// deleted and the local base branch is never touched. gh also exits 0 when a merge queue only
// enqueued the PR, so the PR's state is read back before the merge is reported.
func mergePullRequest(ctx context.Context, ghPath, dir, prURL, method, head string) error {
	out, err := runGH(ctx, ghPath, dir, "pr", "merge", prURL, "--"+method, "--match-head-commit", head)
	if err != nil {
		return fmt.Errorf("merge pull request: %s", ghFailureDetail(out, err))
	}
	out, err = runGH(ctx, ghPath, dir, "pr", "view", prURL, "--json", "state", "--jq", ".state")
	if err != nil {
		return fmt.Errorf("confirm pull request merge: %s", ghFailureDetail(out, err))
	}
	if state := strings.TrimSpace(out); state != "MERGED" {
		return fmt.Errorf("gh pr merge left the pull request %s; a merge queue or auto-merge may still merge it", state)
	}
	return nil
}

// runGH runs gh in dir and returns its combined output. WaitDelay keeps a descendant that
// inherited the output pipe from holding the call past a canceled context.
func runGH(ctx context.Context, ghPath, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, ghPath, args...)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// ghFailureDetailLimit bounds the gh output quoted in a finalize stop reason.
const ghFailureDetailLimit = 400

// ghFailureDetail condenses gh output into one bounded line for a finalize stop reason. It keeps
// the tail, where gh pr checks --watch prints its last, failing table.
func ghFailureDetail(out string, err error) string {
	var lines []string
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if line = strings.Join(strings.Fields(line), " "); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return err.Error()
	}
	const keepLines = 6
	if len(lines) > keepLines {
		lines = lines[len(lines)-keepLines:]
	}
	detail := []rune(strings.Join(lines, "; "))
	if len(detail) > ghFailureDetailLimit {
		detail = append([]rune("…"), detail[len(detail)-ghFailureDetailLimit:]...)
	}
	return string(detail)
}

// resolveBranchBase decides which ref is the base for non-worktree branch creation.
// cliRefBranch is the local branch --base-ref names, empty when it names anything else: a commit
// hash is a valid diff base but cannot be branched from, so the configured/auto-detected default
// branch stays in place. Worktree mode bypasses this function because its branch is cut from
// current HEAD and --base-ref is used only for diffs.
// a branch base is honored only from that branch itself, since branch creation cuts from HEAD:
// from another branch CreateBranchForPlan reads the mismatch as "already on a feature branch" and
// skips silently, which would leave the whole run committing onto the default branch.
func resolveBranchBase(cliRef, cliRefBranch, defaultBranch, currentBranch string) (string, error) {
	if cliRef == "" {
		return defaultBranch, nil
	}
	if cliRefBranch == "" {
		return defaultBranch, nil
	}
	if !sameBranch(currentBranch, cliRefBranch) && sameBranch(currentBranch, defaultBranch) {
		return "", fmt.Errorf("--base-ref %q names a branch but the checkout is on %q; run \"git checkout %s\" "+
			"to work off it, or drop --base-ref to work off %s", cliRef, currentBranch, cliRefBranch, currentBranch)
	}
	return cliRefBranch, nil
}

// sameBranch reports whether branch is the one ref names, tolerating the remote-tracking form
// the same way git.Service compares against the default branch.
func sameBranch(branch, ref string) bool {
	return branch == strings.TrimPrefix(ref, remoteBranchPrefix)
}

// ensureRepoHasCommits checks that the repository has at least one commit.
// If the repository is empty, prompts the user to create an initial commit. A nil stdin means no
// one can answer, so an empty repository is an error instead of a prompt.
func ensureRepoHasCommits(
	ctx context.Context,
	gitSvc *git.Service,
	stdin io.Reader,
	stdout io.Writer,
	titles *orca.Reporter,
) error {
	if stdin == nil {
		if err := gitSvc.EnsureHasCommits(func() bool { return false }); err != nil {
			if errors.Is(err, git.ErrInitialCommitDeclined) {
				return errors.New("repository has no commits: create an initial commit first, loopai needs one to create feature branches")
			}
			return fmt.Errorf("ensure has commits: %w", err)
		}
		return nil
	}
	// track if we actually created a commit
	createdCommit := false
	promptFn := func() bool {
		return titles.WithInputWait(func() bool {
			fmt.Fprintln(stdout, "repository has no commits")
			fmt.Fprintln(stdout, "loopai needs at least one commit to create feature branches.")
			fmt.Fprintln(stdout)
			if !input.AskYesNo(ctx, "create initial commit?", stdin, stdout) {
				return false
			}
			createdCommit = true
			return true
		})
	}

	if err := gitSvc.EnsureHasCommits(promptFn); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("create initial commit: %w", ctx.Err())
		}
		return fmt.Errorf("ensure has commits: %w", err)
	}
	if createdCommit {
		fmt.Fprintln(stdout, "created initial commit")
	}
	return nil
}
