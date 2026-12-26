package git

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/umputun/ralphex/pkg/plan"
)

//go:generate moq -out mocks/logger.go -pkg mocks -skip-ensure -fmt goimports . Logger

// Logger provides logging for git operations output.
// Compatible with *color.Color and standard log.Logger.
// The return values from Printf are ignored by Service methods.
type Logger interface {
	Printf(format string, args ...any) (int, error)
}

// backend defines the low-level git operations interface.
type backend interface {
	root() string
	headHash() (string, error)
	hasCommits() (bool, error)
	currentBranch() (string, error)
	getDefaultBranch() string
	branchExists(name string) bool
	createBranch(name string) error
	checkoutBranch(name string) error
	diffFingerprint() (string, error)
	isDirty() (bool, error)
	fileHasChanges(path string) (bool, error)
	isIgnored(path string) (bool, error)
	fileAt(rev, rel string) (content string, found bool, err error)
	lastCommitWith(rev, text string, paths ...string) (string, error)
	hasChangesOtherThan(path string) ([]string, error)
	operationInProgress() (string, error)
	hasChangesIn(paths ...string) (bool, error)
	add(path string) error
	moveFile(src, dst string) error
	commit(msg string) error
	commitFiles(msg string, paths ...string) error
	createInitialCommit(msg string) error
	diffStats(baseBranch string) (DiffStats, error)
	addWorktree(path, branch string, createBranch bool) error
	removeWorktree(path string) error
	pruneWorktrees() error
}

// addPlanMessage starts the message of the commit that puts a plan on its feature branch.
// branchKeepsPlan looks for it to find the plan as the user last gave it.
const addPlanMessage = "add plan: "

// DiffStats holds statistics about changes between two commits.
type DiffStats struct {
	Files     int // number of files changed
	Additions int // lines added
	Deletions int // lines deleted
}

// Service provides git operations for ralphex workflows.
// It is the single public API for the git package.
type Service struct {
	repo    backend
	log     Logger
	trailer string // optional trailer line appended to all commits
}

// NewService opens a git repository and returns a Service.
// path is the path to the repository (use "." for current directory).
// log is used for progress output during operations.
// vcsCmd optionally specifies the vcs command to use (default: "git").
func NewService(path string, log Logger, vcsCmd ...string) (*Service, error) {
	command := "git"
	if len(vcsCmd) > 0 && vcsCmd[0] != "" {
		command = vcsCmd[0]
	}
	b, err := newExternalBackend(path, command)
	if err != nil {
		return nil, err
	}
	return &Service{repo: b, log: log}, nil
}

// SetCommitTrailer sets an optional trailer line appended to all commit messages.
// when set, a blank line and the trailer are appended after the commit message.
func (s *Service) SetCommitTrailer(trailer string) {
	s.trailer = trailer
}

// appendTrailer appends the configured trailer to a commit message.
// returns the message unchanged when no trailer is configured.
func (s *Service) appendTrailer(msg string) string {
	if s.trailer == "" {
		return msg
	}
	return msg + "\n\n" + s.trailer
}

// Root returns the absolute path to the repository root.
func (s *Service) Root() string {
	return s.repo.root()
}

// HeadHash returns the current HEAD commit hash as a hex string.
func (s *Service) HeadHash() (string, error) {
	return s.repo.headHash()
}

// DiffFingerprint returns a hash of the current working tree state (tracked diffs + untracked file content).
// used for stalemate detection - if the fingerprint changes between rounds, Claude made edits.
func (s *Service) DiffFingerprint() (string, error) {
	return s.repo.diffFingerprint()
}

// CurrentBranch returns the name of the current branch, or empty string for detached HEAD state.
func (s *Service) CurrentBranch() (string, error) {
	branch, err := s.repo.currentBranch()
	if err != nil {
		return "", fmt.Errorf("current branch: %w", err)
	}
	return branch, nil
}

// IsDefaultBranch returns true if the current branch matches the given default branch.
// strips "origin/" prefix from defaultBranch for comparison (auto-detect may return "origin/main").
// when defaultBranch is empty, falls back to checking "main" and "master".
func (s *Service) IsDefaultBranch(defaultBranch string) (bool, error) {
	branch, err := s.repo.currentBranch()
	if err != nil {
		return false, fmt.Errorf("is default branch: %w", err)
	}
	return s.matchesDefaultBranch(branch, defaultBranch), nil
}

// matchesDefaultBranch checks if branch matches the given default branch.
// strips "origin/" prefix from defaultBranch for comparison.
// when defaultBranch is empty, falls back to checking "main" and "master".
func (s *Service) matchesDefaultBranch(branch, defaultBranch string) bool {
	if defaultBranch == "" {
		return branch == "main" || branch == "master"
	}
	normalized := strings.TrimPrefix(defaultBranch, "origin/")
	return branch == normalized
}

// GetDefaultBranch returns the default branch name.
// detects from origin/HEAD or common branch names (main, master, trunk, develop).
func (s *Service) GetDefaultBranch() string {
	return s.repo.getDefaultBranch()
}

// HasCommits returns true if the repository has at least one commit.
func (s *Service) HasCommits() (bool, error) {
	has, err := s.repo.hasCommits()
	if err != nil {
		return false, fmt.Errorf("has commits: %w", err)
	}
	return has, nil
}

// CreateBranch creates a new branch and switches to it.
func (s *Service) CreateBranch(name string) error {
	if err := s.repo.createBranch(name); err != nil {
		return fmt.Errorf("create branch: %w", err)
	}
	return nil
}

// EffectiveBranchName returns branchOverride when set, otherwise derives the branch name from planFile.
func (s *Service) EffectiveBranchName(planFile, branchOverride string) string {
	if branchOverride != "" {
		return branchOverride
	}
	return plan.ExtractBranchName(planFile)
}

// preparePlanBranch validates state, extracts branch name, and checks plan file status.
// returns branch name and whether the plan file has uncommitted changes.
// when worktreeMode is true, returns error if not on the default branch or when a git operation is
// unfinished; ordinary uncommitted files in the source checkout are reported but not fatal.
// when worktreeMode is false, returns empty branch name if not on the default branch (caller should
// skip), and any uncommitted change other than the plan file is an error.
// defaultBranch is the resolved default branch name (e.g. "main", "develop", "origin/main").
// branchOverride, when non-empty, is used directly instead of deriving from planFile.
func (s *Service) preparePlanBranch(planFile string, worktreeMode bool, defaultBranch, branchOverride string) (string, bool, error) {
	currentBranch, err := s.repo.currentBranch()
	if err != nil {
		return "", false, fmt.Errorf("check current branch: %w", err)
	}

	if worktreeMode {
		// a worktree forks committed HEAD and carries none of an unfinished operation's index
		// or staged state, so an unfinished operation makes the source checkout an unsound base
		// to fork from. checked ahead of the branch guard because a rebase or a checked-out
		// bisect detaches HEAD, and that guard would otherwise report an empty branch name for
		// a repository that is mid-operation.
		op, opErr := s.repo.operationInProgress()
		if opErr != nil {
			return "", false, fmt.Errorf("check for unfinished git operation: %w", opErr)
		}
		if op != "" {
			return "", false, fmt.Errorf("cannot create worktree: %s in progress in %s\n\n"+
				"ralphex does not start a worktree run while the source checkout has an "+
				"unfinished git operation; finish or abort it first", op, s.repo.root())
		}
	}

	if !s.matchesDefaultBranch(currentBranch, defaultBranch) {
		if worktreeMode {
			expected := strings.TrimPrefix(defaultBranch, "origin/")
			if expected == "" {
				expected = "main/master"
			}
			return "", false, fmt.Errorf("worktree creation requires %s branch, currently on %q", expected, currentBranch)
		}
		return "", false, nil // already on feature branch, caller should skip
	}

	branchName := s.EffectiveBranchName(planFile, branchOverride)

	// check for uncommitted changes to files other than the plan
	dirtyFiles, err := s.repo.hasChangesOtherThan(planFile)
	if err != nil {
		return "", false, fmt.Errorf("check uncommitted files: %w", err)
	}
	if len(dirtyFiles) > 0 {
		fileList := s.formatDirtyFiles(dirtyFiles)
		if !worktreeMode {
			return "", false, fmt.Errorf("cannot create branch %q: worktree has uncommitted changes\n\n"+
				"uncommitted files:\n%s\n\n"+
				"ralphex needs to create a feature branch from %s to isolate plan work.\n\n"+
				"options:\n"+
				"  git stash && ralphex %s && git stash pop   # stash changes temporarily\n"+
				"  git commit -am \"wip\"                       # commit changes first\n"+
				"  ralphex --review                           # skip branch creation (review-only mode)",
				branchName, fileList, currentBranch, planFile)
		}
		// ordinary source-checkout changes are not copied into the worktree. an uncommitted
		// selected plan is handled separately below and by CreateWorktreeForPlan.
		s.log.Printf("warning: source checkout has uncommitted files not copied into the worktree\n"+
			"an uncommitted selected plan is handled separately\n\n"+
			"uncommitted files:\n%s\n", fileList)
	}

	// check if plan file needs to be committed (untracked, modified, or staged)
	planHasChanges, err := s.repo.fileHasChanges(planFile)
	if err != nil {
		return "", false, fmt.Errorf("check plan file status: %w", err)
	}

	return branchName, planHasChanges, nil
}

// CreateBranchForPlan creates or switches to a feature branch for plan execution.
// If already on a feature branch (not the default branch), returns nil immediately.
// If on the default branch, extracts branch name from plan file and creates/switches to it.
// If plan file has uncommitted changes and is the only dirty file, auto-commits it.
// An existing branch that has the plan only in completed/ is an error, and it stays checked out.
// defaultBranch is the resolved default branch name (e.g. "main", "develop").
// branchOverride, when non-empty, is used directly instead of deriving the name from planFile.
func (s *Service) CreateBranchForPlan(planFile, defaultBranch, branchOverride string) error {
	planFile = s.resolveFilesystemCase(planFile)
	branchName, planHasChanges, err := s.preparePlanBranch(planFile, false, defaultBranch, branchOverride)
	if err != nil {
		return err
	}
	if branchName == "" {
		return nil // already on feature branch
	}

	// create or switch to branch
	if s.repo.branchExists(branchName) {
		s.log.Printf("switching to existing branch: %s\n", branchName)
		if err := s.repo.checkoutBranch(branchName); err != nil {
			return fmt.Errorf("checkout branch %s: %w", branchName, err)
		}
		if err := s.checkArchivedPlan(planFile, branchName); err != nil {
			return err
		}
	} else {
		s.log.Printf("creating branch: %s\n", branchName)
		if err := s.repo.createBranch(branchName); err != nil {
			return fmt.Errorf("create branch %s: %w", branchName, err)
		}
	}

	// auto-commit plan file if it was the only uncommitted file
	if planHasChanges {
		s.log.Printf("committing plan file: %s\n", filepath.Base(planFile))
		if err := s.repo.add(planFile); err != nil {
			return fmt.Errorf("stage plan file: %w", err)
		}
		if err := s.repo.commit(s.appendTrailer(addPlanMessage + branchName)); err != nil {
			return fmt.Errorf("commit plan file: %w", err)
		}
	}

	return nil
}

// CreateWorktreeForPlan creates an isolated git worktree for plan execution.
// must be called from the default branch (same guard as CreateBranchForPlan).
// derives branch name from plan file, creates worktree at .ralphex/worktrees/<branch>.
// returns (worktree path, planNeedsCommit, error). when planNeedsCommit is true the caller
// must commit the plan file in the worktree context (via CommitPlanFile on the worktree's
// git service) so the commit lands on the feature branch rather than the default branch.
// defaultBranch is the resolved default branch name (e.g. "main", "develop").
// branchOverride, when non-empty, is used directly instead of deriving the name from planFile.
// ordinary uncommitted files in the source checkout are logged but do not block creation. an
// uncommitted selected plan is copied into the worktree and committed on the feature branch, unless
// that branch already has it and the plan was not edited since: its copy then holds the finished tasks.
// an ignored plan that was never committed is an error: the worktree would not contain it. so is a plan that the
// worktree has only in completed/, see checkArchivedPlan.
func (s *Service) CreateWorktreeForPlan(planFile, defaultBranch, branchOverride string) (string, bool, error) {
	planFile = s.resolveFilesystemCase(planFile)

	// an existing worktree directory means another instance may already be running this plan
	earlyBranch := s.EffectiveBranchName(planFile, branchOverride)
	wtPath := filepath.Join(s.repo.root(), ".ralphex", "worktrees", earlyBranch)

	// prune stale worktree entries first
	if pruneErr := s.repo.pruneWorktrees(); pruneErr != nil {
		s.log.Printf("warning: prune worktrees: %v\n", pruneErr)
	}

	// check if worktree directory already exists
	if _, statErr := os.Stat(wtPath); statErr == nil {
		return "", false, fmt.Errorf("worktree already exists at %s, another instance may be running", wtPath)
	}

	branchName, planHasChanges, err := s.preparePlanBranch(planFile, true, defaultBranch, branchOverride)
	if err != nil {
		return "", false, err
	}

	// without the plan in the worktree, the run would fall back to an archived plan of the same name
	ignored, err := s.repo.isIgnored(planFile)
	if err != nil {
		return "", false, fmt.Errorf("check if plan is ignored: %w", err)
	}
	if ignored {
		return "", false, fmt.Errorf("plan %s is ignored and not committed, so the worktree would not contain it; "+
			"run git add -f and git commit on it first, and if branch %q already exists, pass a new one with --branch",
			planFile, branchName)
	}

	// checked before the worktree exists, so a failed check leaves nothing to clean up
	if planHasChanges && s.repo.branchExists(branchName) {
		keep, keepErr := s.branchKeepsPlan(planFile, branchName)
		if keepErr != nil {
			return "", false, fmt.Errorf("compare plan with branch %q: %w", branchName, keepErr)
		}
		if keep {
			s.log.Printf("branch %s already has this plan, using its copy; pass a new --branch to start over\n", branchName)
			planHasChanges = false
		}
	}

	// create worktree with branch
	if s.repo.branchExists(branchName) {
		s.log.Printf("creating worktree with existing branch: %s\n", branchName)
		if err := s.repo.addWorktree(wtPath, branchName, false); err != nil {
			return "", false, fmt.Errorf("add worktree with existing branch: %w", err)
		}
	} else {
		s.log.Printf("creating worktree with new branch: %s\n", branchName)
		if err := s.repo.addWorktree(wtPath, branchName, true); err != nil {
			return "", false, fmt.Errorf("add worktree with new branch: %w", err)
		}
	}

	// copy plan file into worktree so the caller can commit it on the feature branch.
	// without this, the plan file only exists in main's working tree (not committed to HEAD).
	if planHasChanges {
		if cpErr := s.copyToWorktree(planFile, wtPath); cpErr != nil {
			_ = s.repo.removeWorktree(wtPath)
			return "", false, fmt.Errorf("copy plan to worktree: %w", cpErr)
		}
	}

	rel, planErr := s.relativeInRepo(planFile)
	if planErr == nil {
		planErr = s.checkArchivedPlan(filepath.Join(wtPath, rel), branchName)
	}
	if planErr != nil {
		_ = s.repo.removeWorktree(wtPath)
		return "", false, planErr
	}

	return wtPath, planHasChanges, nil
}

// branchKeepsPlan reports whether the copy of a plan on an existing branch stays. It does when planFile equals it,
// so there is nothing to commit, and when HEAD does not have the plan and planFile was not edited since the last
// "add plan" commit put it on the branch: copying it again would then only undo the ticks of the finished tasks.
// The branch may hold the plan under the other date form of its name. A plan that the branch holds only in
// completed/ does not count.
func (s *Service) branchKeepsPlan(planFile, branch string) (bool, error) {
	source, err := os.ReadFile(filepath.Clean(planFile))
	if err != nil {
		return false, fmt.Errorf("read plan: %w", err)
	}
	rel, err := s.relativeInRepo(planFile)
	if err != nil {
		return false, err
	}

	// git may store other line endings than the file has, and the backend trims the end of its output
	sameAsSource := func(text string) bool {
		normalize := func(text string) string {
			return strings.TrimRight(strings.ReplaceAll(text, "\r\n", "\n"), " \t\r\n")
		}
		return normalize(text) == normalize(string(source))
	}

	ref := "refs/heads/" + branch
	onBranch, found, err := s.planAt(ref, rel)
	if err != nil || !found {
		return false, err
	}
	if sameAsSource(onBranch) {
		return true, nil
	}

	// a change to a committed plan is an edit, also when it only unticks a plan that a merge brought to HEAD
	if _, committed, headErr := s.planAt("HEAD", rel); headErr != nil || committed {
		return false, headErr
	}

	added, err := s.repo.lastCommitWith(ref, addPlanMessage+branch, s.planNames(rel)...)
	if err != nil {
		return false, fmt.Errorf("last added plan: %w", err)
	}
	if added == "" {
		return false, nil
	}
	before, _, err := s.planAt(added, rel)
	if err != nil {
		return false, err
	}
	return sameAsSource(before), nil
}

// checkArchivedPlan returns an error when the checked out branch has the plan the run will read at planFile only in
// completed/: no task of it would start, and a different plan committed under the same name would be reported as done.
func (s *Service) checkArchivedPlan(planFile, branch string) error {
	if _, err := os.Stat(planFile); !os.IsNotExist(err) {
		return nil
	}
	for _, path := range plan.CandidatePaths(planFile)[1:] {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if filepath.Dir(path) == filepath.Dir(planFile) {
			return nil
		}
		return fmt.Errorf("branch %q has this plan only in completed/, so no task of it would run; "+
			"for a new plan, run it from the default branch with a new branch name in --branch; "+
			"to repeat the reviews of a finished one, run ralphex --review on %q", branch, branch)
	}
	return nil
}

// planNames returns the names git may have for a plan: its own one, and the other date form of it if there is one.
func (s *Service) planNames(rel string) []string {
	names := []string{filepath.ToSlash(rel)}
	if alt := plan.AltDateBasename(filepath.Base(rel)); alt != "" {
		names = append(names, filepath.ToSlash(filepath.Join(filepath.Dir(rel), alt)))
	}
	return names
}

// planAt returns the plan in the commit rev points to, under its own name or else the other date form of it.
func (s *Service) planAt(rev, rel string) (content string, found bool, err error) {
	for _, name := range s.planNames(rel) {
		content, found, err = s.repo.fileAt(rev, name)
		if err != nil {
			return "", false, fmt.Errorf("find plan: %w", err)
		}
		if found {
			return content, true, nil
		}
	}
	return "", false, nil
}

// relativeInRepo returns the path of a file relative to the repository root. A link is followed to its target.
func (s *Service) relativeInRepo(file string) (string, error) {
	abs, err := filepath.Abs(file)
	if err != nil {
		return "", fmt.Errorf("resolve path: %w", err)
	}
	// resolve symlinks to match s.repo.root() which is also resolved (via EvalSymlinks in NewService)
	if abs, err = filepath.EvalSymlinks(abs); err != nil {
		return "", fmt.Errorf("eval symlinks: %w", err)
	}
	rel, err := filepath.Rel(s.repo.root(), abs)
	if err != nil {
		return "", fmt.Errorf("relative path: %w", err)
	}
	return rel, nil
}

// CommitPlanFile stages and commits a plan file on the current branch.
// mainRepoRoot is the root of the main repository, used to compute the plan file's
// relative path when the service operates inside a worktree.
// the plan file path is resolved to actual on-disk case before staging
// to handle case-insensitive filesystems (macOS APFS).
func (s *Service) CommitPlanFile(planFile, mainRepoRoot string) error {
	branchName, err := s.repo.currentBranch()
	if err != nil || branchName == "" {
		branchName = plan.ExtractBranchName(planFile)
	}
	s.log.Printf("committing plan file: %s\n", filepath.Base(planFile))

	// compute the plan file's relative path from the main repo root, then resolve
	// it inside this repo's root. this is needed because planFile is absolute and
	// may point to the main repo's working tree, which is outside the worktree.
	absPlan, err := filepath.Abs(planFile)
	if err != nil {
		return fmt.Errorf("resolve plan path: %w", err)
	}
	// resolve symlinks so both paths use the same prefix (macOS /var -> /private/var)
	if resolved, evalErr := filepath.EvalSymlinks(absPlan); evalErr == nil {
		absPlan = resolved
	}
	relPlan, err := filepath.Rel(mainRepoRoot, absPlan)
	if err != nil {
		return fmt.Errorf("relative plan path: %w", err)
	}
	localPlan := filepath.Join(s.repo.root(), relPlan)
	localPlan = s.resolveFilesystemCase(localPlan)

	if err := s.repo.add(localPlan); err != nil {
		return fmt.Errorf("stage plan file: %w", err)
	}
	if err := s.repo.commit(s.appendTrailer(addPlanMessage + branchName)); err != nil {
		return fmt.Errorf("commit plan file: %w", err)
	}
	return nil
}

// copyToWorktree copies a file from the main repo working tree into the worktree,
// preserving its relative path from the repo root.
func (s *Service) copyToWorktree(srcPath, wtPath string) error {
	relPath, err := s.relativeInRepo(srcPath)
	if err != nil {
		return err
	}

	dstPath := filepath.Join(wtPath, relPath)
	if err = os.MkdirAll(filepath.Dir(dstPath), 0o750); err != nil {
		return fmt.Errorf("create directories: %w", err)
	}

	src, err := os.Open(filepath.Clean(srcPath))
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer src.Close()

	dst, err := os.Create(dstPath) //nolint:gosec // plan file doesn't need restricted perms
	if err != nil {
		return fmt.Errorf("create destination: %w", err)
	}
	defer dst.Close()

	if _, err := io.Copy(dst, src); err != nil {
		return fmt.Errorf("copy file: %w", err)
	}
	return nil
}

// resolveFilesystemCase returns the path with the actual on-disk filename case.
// reads the parent directory and finds a case-insensitive match for the basename.
// falls back to the original path if the directory can't be read or no match is found.
// this handles macOS APFS case-insensitive filesystems where git tracks one case
// but the caller may provide a different case.
func (s *Service) resolveFilesystemCase(path string) string {
	dir := filepath.Dir(path)
	base := filepath.Base(path)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return path
	}

	var foldMatch string
	for _, entry := range entries {
		if entry.Name() == base {
			return path // exact match, no case resolution needed
		}
		if foldMatch == "" && strings.EqualFold(entry.Name(), base) {
			foldMatch = filepath.Join(dir, entry.Name())
		}
	}
	if foldMatch != "" {
		return foldMatch
	}
	return path
}

// RemoveWorktree removes a git worktree at the given path.
// no-op if the worktree directory doesn't exist or was already removed.
func (s *Service) RemoveWorktree(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil // already removed
	}
	if err := s.repo.removeWorktree(path); err != nil {
		return fmt.Errorf("remove worktree: %w", err)
	}
	s.log.Printf("removed worktree: %s\n", path)
	return nil
}

// MovePlanToCompleted moves a plan file to the completed/ subdirectory and commits.
// The commit is restricted to the plan paths, so unrelated staged changes in the
// repository are left staged rather than swept into it.
// Creates the completed/ directory if it doesn't exist.
// archived is the path in completed/, with the name the plan has after a rename during the run. It is empty when
// the move failed. If the run archived the plan itself and completed/ has both date forms, archived is the one
// named as planFile, which may be an earlier plan.
// Uses git mv if the file is tracked, falls back to os.Rename for untracked files.
// A plan git has no change for is moved without a commit, and movedOnly is true: it is outside the
// repository, or git tracks neither copy because it ignores completed/ as well as the plan.
// If the source file doesn't exist but the destination does, logs a message and returns nil. movedOnly is true
// there unless git confirms that the move is committed: any change in completed/ or a failed check counts as not.
// Also returns nil when the source is missing and a basename with the alternate date-prefix
// convention (YYYY-MM-DD ↔ YYYYMMDD) exists in completed/, treating an LLM-driven
// date-format rename as already-moved.
// When the source is missing but a file with the alternate date-prefix exists alongside it
// (in-place rename, e.g. git mv 2026-05-12-foo.md 20260512-foo.md), the renamed file is
// used as the source so the move can complete with its current name.
// If the source still exists and completed/ already has a file with its name (e.g. from a prior
// same-day run with the same slug), returns an error and leaves both files in place.
func (s *Service) MovePlanToCompleted(planFile string) (archived string, movedOnly bool, err error) {
	// create completed directory
	completedDir := filepath.Join(filepath.Dir(planFile), "completed")
	if err = os.MkdirAll(completedDir, 0o750); err != nil {
		return "", false, fmt.Errorf("create completed dir: %w", err)
	}

	sourceFile, destPath, done := s.resolvePlanMoveTargets(planFile, completedDir)
	if done {
		return destPath, !s.archiveCommitted(planFile, destPath), nil
	}

	// use git mv
	err = s.repo.moveFile(sourceFile, destPath)
	onDisk := s.resolveFilesystemCase(sourceFile)
	if _, statErr := os.Stat(sourceFile); err != nil && statErr == nil && onDisk != sourceFile {
		// git mv needs the name git tracks, and on macOS the caller may hold it in another case. a source
		// that is gone is not looked up: the match would be another plan
		sourceFile, destPath = onDisk, filepath.Join(completedDir, filepath.Base(onDisk))
		err = s.repo.moveFile(sourceFile, destPath)
	}
	if err != nil {
		// git mv refuses an existing destination but os.Rename replaces it without a word, and an
		// uncommitted archive copy has no other copy anywhere. lstat so a symlink is the collision
		// rather than whatever it points at.
		if _, statErr := os.Lstat(destPath); statErr == nil {
			return "", false, fmt.Errorf("move plan: %s already exists, refusing to overwrite it with %s "+
				"- resolve by hand and re-run", destPath, sourceFile)
		}
		// fallback for anything git mv refuses, an untracked source most commonly
		if renameErr := os.Rename(sourceFile, destPath); renameErr != nil {
			return "", false, fmt.Errorf("move plan: %w", renameErr)
		}
		// planFile is checked too: git may track the plan under the name it had before a rename during the
		// run. when the check fails, the commit runs and reports the error.
		if changed, statusErr := s.repo.hasChangesIn(planFile, sourceFile, destPath); statusErr == nil && !changed {
			s.log.Printf("moved plan to %s without a commit\n", destPath)
			return destPath, true, nil
		}
		// stage the new location - log if fails but continue
		if addErr := s.repo.add(destPath); addErr != nil {
			s.log.Printf("warning: failed to stage moved plan: %v\n", addErr)
		}
	}

	// the names the plan had before the move belong to the commit only when git has a change there:
	// without its deletion the plan stays active, and naming a path git does not know fails the whole
	// commit. when the check fails, the commit runs and reports the error.
	commitPaths := []string{destPath}
	for _, name := range slices.Compact([]string{sourceFile, planFile}) {
		if changed, statusErr := s.repo.fileHasChanges(name); statusErr != nil || changed {
			commitPaths = append(commitPaths, name)
		}
	}

	// commit the move, restricted to the plan paths. a bare commit would take the whole
	// index of whichever checkout this runs in, sweeping anything the run left staged there
	// into a commit named for the plan move.
	commitMsg := "move completed plan: " + filepath.Base(sourceFile)
	if err = s.repo.commitFiles(s.appendTrailer(commitMsg), commitPaths...); err != nil {
		return "", false, fmt.Errorf("commit plan move: %w", err)
	}

	s.log.Printf("moved plan to %s\n", destPath)
	return destPath, false, nil
}

// archiveCommitted reports whether a plan that the run archived itself is committed. A failed check is a no: the
// caller then keeps the worktree, which may hold the only copy.
func (s *Service) archiveCommitted(planFile, archived string) bool {
	// all of completed/, because archived may be an earlier plan and the one of this run may have another name.
	// archived itself too: git may have completed/ under another path, a link's target or another letter case, and
	// then finds only the file
	changed, err := s.repo.hasChangesIn(append(s.planNames(planFile), archived, filepath.Dir(archived))...)
	if err != nil {
		s.log.Printf("warning: failed to check the archived plan: %v\n", err)
	}
	if err != nil || changed {
		return false
	}
	// git status does not show an ignored copy. the error is not logged: a plan outside the repository ends here too
	ignored, err := s.repo.isIgnored(archived)
	return err == nil && !ignored
}

// resolvePlanMoveTargets determines the source and destination for MovePlanToCompleted,
// accounting for files already moved to completed/ or renamed between the dashed
// (YYYY-MM-DD) and compact (YYYYMMDD) date-prefix conventions. done=true means the plan
// is already archived - the source is gone and a completed/ copy is there under either
// basename - and nothing more, because the caller reports a done move as archived.
// A source that still exists returns done=false whatever sits in completed/, so a
// same-basename collision reaches the move path and fails there rather than passing for
// a successful archive.
// Probe order mirrors plan.CandidatePaths (pkg/plan/altdate.go): the in-place
// alternate source is checked before any completed/ probe so a current renamed file
// wins over a stale completed/ copy left from a prior run.
func (s *Service) resolvePlanMoveTargets(planFile, completedDir string) (sourceFile, destPath string, done bool) {
	destPath = filepath.Join(completedDir, filepath.Base(planFile))
	sourceFile = planFile

	if _, err := os.Stat(planFile); !os.IsNotExist(err) {
		return sourceFile, destPath, false
	}

	altBase := plan.AltDateBasename(filepath.Base(planFile))

	// file may have been renamed in place (same dir, alt basename) — use it as source.
	// checked before completed/ probes so a current renamed file wins over a stale
	// completed/<original> copy from a prior run.
	if altBase != "" {
		altSourcePath := filepath.Join(filepath.Dir(planFile), altBase)
		if _, altSrcErr := os.Stat(altSourcePath); altSrcErr == nil {
			// a stale completed/<altBase> alongside the active source is a collision, not an
			// archived plan. done=false so it reaches the move path and fails there: the caller
			// treats done=true as archived, and this plan is not.
			return altSourcePath, filepath.Join(completedDir, altBase), false
		}
	}

	if _, destErr := os.Stat(destPath); destErr == nil {
		s.log.Printf("plan already in completed/\n")
		return sourceFile, destPath, true
	}

	if altBase == "" {
		return sourceFile, destPath, false
	}

	altDestPath := filepath.Join(completedDir, altBase)
	if _, altErr := os.Stat(altDestPath); altErr == nil {
		s.log.Printf("plan already in completed/ (renamed: %s)\n", altBase)
		return sourceFile, altDestPath, true
	}

	return sourceFile, destPath, false
}

// EnsureHasCommits checks that the repository has at least one commit.
// If the repository is empty, calls promptFn to ask user whether to create initial commit.
// promptFn should return true to create the commit, false to abort.
// Returns error if repo is empty and user declined or promptFn returned false.
func (s *Service) EnsureHasCommits(promptFn func() bool) error {
	hasCommits, err := s.repo.hasCommits()
	if err != nil {
		return fmt.Errorf("check commits: %w", err)
	}
	if hasCommits {
		return nil
	}

	// prompt user to create initial commit
	if !promptFn() {
		return errors.New("no commits - please create initial commit manually")
	}

	// create the commit
	if err := s.repo.createInitialCommit(s.appendTrailer("initial commit")); err != nil {
		return fmt.Errorf("create initial commit: %w", err)
	}
	return nil
}

// DiffStats returns change statistics between baseBranch and HEAD.
// returns zero stats if baseBranch doesn't exist or HEAD equals baseBranch.
func (s *Service) DiffStats(baseBranch string) (DiffStats, error) {
	return s.repo.diffStats(baseBranch)
}

// EnsureLocalGitignore creates .ralphex/.gitignore with patterns for runtime artifacts
// (progress/ and worktrees/). this keeps ignore rules self-contained inside .ralphex/
// instead of modifying the project's root .gitignore.
// idempotent: does nothing if the file already exists with the expected content.
func (s *Service) EnsureLocalGitignore() error {
	ralphexDir := filepath.Join(s.repo.root(), ".ralphex")
	if err := os.MkdirAll(ralphexDir, 0o750); err != nil {
		return fmt.Errorf("create .ralphex dir: %w", err)
	}

	gitignorePath := filepath.Join(ralphexDir, ".gitignore")
	const content = ".gitignore\nprogress/\nworktrees/\n"

	if existing, err := os.ReadFile(gitignorePath); err == nil { //nolint:gosec // .gitignore is world-readable
		if string(existing) == content {
			return nil
		}
	}

	if err := os.WriteFile(gitignorePath, []byte(content), 0o644); err != nil { //nolint:gosec // .gitignore needs world-readable
		return fmt.Errorf("write .ralphex/.gitignore: %w", err)
	}

	s.log.Printf("created .ralphex/.gitignore\n")
	return nil
}

// FileHasChanges returns true if the given file has uncommitted changes (staged or unstaged).
func (s *Service) FileHasChanges(path string) (bool, error) {
	changed, err := s.repo.fileHasChanges(path)
	if err != nil {
		return false, fmt.Errorf("file has changes %q: %w", path, err)
	}
	return changed, nil
}

// formatDirtyFiles formats a list of dirty file paths for display in error messages.
// truncates to 10 files with "and N more" suffix.
func (s *Service) formatDirtyFiles(files []string) string {
	const maxFiles = 10
	var b strings.Builder
	for i, f := range files {
		if i >= maxFiles {
			fmt.Fprintf(&b, "  ... and %d more", len(files)-maxFiles)
			break
		}
		fmt.Fprintf(&b, "  %s\n", f)
	}
	return strings.TrimRight(b.String(), "\n")
}
