package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// errOutsideRepository marks a path that has no parent directory inside the repository.
var errOutsideRepository = errors.New("outside repository root")

// externalBackend implements the backend interface by shelling out to the git CLI.
type externalBackend struct {
	path    string // absolute path to repository root
	command string // vcs command to use (default: "git")
}

// newExternalBackend creates an externalBackend that shells out to the given vcs command.
// validates the path is inside a repository using rev-parse.
func newExternalBackend(path, command string) (*externalBackend, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve path: %w", err)
	}

	// validate path is a repo and get the toplevel
	cmd := exec.CommandContext(context.Background(), command, "rev-parse", "--show-toplevel")
	cmd.Dir = absPath
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			return nil, fmt.Errorf("open git repository %s: %s", absPath, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("open git repository %s: %w", absPath, err)
	}

	root := strings.TrimSpace(string(out))

	// resolve symlinks for consistent path comparison (macOS /var -> /private/var)
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("eval symlinks: %w", err)
	}

	return &externalBackend{path: root, command: command}, nil
}

// run executes a git command and returns its stdout with trailing whitespace removed.
// leading whitespace is preserved (important for porcelain format parsing).
// stderr is left out because git also prints warnings there when it succeeds, and callers parse the result.
// on failure, returns error with both stdout and stderr for diagnostics.
func (e *externalBackend) run(args ...string) (string, error) {
	cmd := exec.CommandContext(context.Background(), e.command, args...)
	cmd.Dir = e.path
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stdout.String() + stderr.String())
		if msg != "" {
			return "", fmt.Errorf("%s %s: %s", e.command, args[0], msg)
		}
		return "", fmt.Errorf("%s %s: %w", e.command, args[0], err)
	}
	return strings.TrimRight(stdout.String(), " \t\n\r"), nil
}

// compile-time check: externalBackend must satisfy the backend interface
var _ backend = (*externalBackend)(nil)

// root returns the absolute path to the repository root.
func (e *externalBackend) root() string {
	return e.path
}

// headHash returns the current HEAD commit hash.
func (e *externalBackend) headHash() (string, error) {
	out, err := e.run("rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("get HEAD: %w", err)
	}
	return out, nil
}

// diffFingerprint returns a sha256 hash of the working tree state (tracked diffs + untracked file content).
// includes untracked file content hashes so that edits to existing untracked files are detected,
// not just new file creation.
func (e *externalBackend) diffFingerprint() (string, error) {
	out, err := e.run("diff", "HEAD")
	if err != nil {
		return "", fmt.Errorf("diff fingerprint: %w", err)
	}
	untracked, err := e.run("ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return "", fmt.Errorf("diff fingerprint (untracked): %w", err)
	}

	h := sha256.New()
	h.Write([]byte(out))
	h.Write([]byte{0})

	// for each untracked file, include both name and content hash so that edits
	// to existing untracked files change the fingerprint (not just new file creation).
	// -z flag produces null-terminated output, safe for filenames with special characters
	if untracked != "" {
		for name := range strings.SplitSeq(untracked, "\x00") {
			if name == "" {
				continue
			}
			h.Write([]byte(name))
			h.Write([]byte{0})
			// git hash-object computes blob hash from file content
			if blobHash, hashErr := e.run("hash-object", "--", name); hashErr == nil {
				h.Write([]byte(blobHash))
			}
			h.Write([]byte{0})
		}
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// hasCommits returns true if the repository has at least one commit.
func (e *externalBackend) hasCommits() (bool, error) {
	cmd := exec.CommandContext(context.Background(), e.command, "rev-parse", "HEAD")
	cmd.Dir = e.path
	cmd.Env = append(os.Environ(), "LC_ALL=C") // force English stderr for reliable parsing
	if _, err := cmd.Output(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 128 {
			// git outputs "ambiguous argument 'HEAD'" when HEAD doesn't exist (empty repo);
			// other exit-128 causes (corruption, permission errors) propagate as errors.
			// note: must use cmd.Output() (not cmd.Run()) so ExitError.Stderr is populated.
			stderr := strings.ToLower(string(exitErr.Stderr))
			if strings.Contains(stderr, "ambiguous argument") {
				return false, nil // no commits (empty repo, HEAD not found)
			}
			return false, fmt.Errorf("check HEAD: %s", strings.TrimSpace(string(exitErr.Stderr)))
		}
		return false, fmt.Errorf("check HEAD: %w", err) // unexpected exit code or exec failure
	}
	return true, nil
}

// currentBranch returns the name of the current branch, or empty string for detached HEAD.
func (e *externalBackend) currentBranch() (string, error) {
	cmd := exec.CommandContext(context.Background(), e.command, "symbolic-ref", "--short", "HEAD")
	cmd.Dir = e.path
	cmd.Env = append(os.Environ(), "LC_ALL=C") // force English stderr for reliable parsing
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 128 {
			// only treat as "detached HEAD" when stderr indicates symbolic-ref failure;
			// other exit-128 causes (corruption, permission errors) should propagate as errors
			stderr := strings.ToLower(string(exitErr.Stderr))
			if strings.Contains(stderr, "not a symbolic ref") {
				return "", nil // detached HEAD (symbolic-ref fails when not on a branch)
			}
			return "", fmt.Errorf("get current branch: %s", strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", fmt.Errorf("get current branch: %w", err) // unexpected exit code or exec failure
	}
	return strings.TrimSpace(string(out)), nil
}

// getDefaultBranch returns the default branch name.
// detects from origin/HEAD symbolic reference, falls back to checking common branch names.
func (e *externalBackend) getDefaultBranch() string {
	// try origin/HEAD first
	cmd := exec.CommandContext(context.Background(), e.command, "symbolic-ref", "refs/remotes/origin/HEAD")
	cmd.Dir = e.path
	out, err := cmd.Output()
	if err == nil {
		ref := strings.TrimSpace(string(out))
		// ref is like "refs/remotes/origin/main"
		if strings.HasPrefix(ref, "refs/remotes/origin/") {
			branchName := ref[len("refs/remotes/origin/"):]

			// check if local branch exists
			if e.refExists("refs/heads/" + branchName) {
				return branchName
			}
			// local branch doesn't exist, return remote-tracking ref
			return "origin/" + branchName
		}
	}

	// fallback: check which common branch names exist
	for _, name := range []string{"main", "master", "trunk", "develop"} {
		if e.refExists("refs/heads/" + name) {
			return name
		}
	}

	return "master"
}

// branchExists checks if a branch with the given name exists.
func (e *externalBackend) branchExists(name string) bool {
	return e.refExists("refs/heads/" + name)
}

// createBranch creates a new branch and switches to it.
func (e *externalBackend) createBranch(name string) error {
	_, err := e.run("checkout", "-b", name)
	if err != nil {
		return fmt.Errorf("create branch: %w", err)
	}
	return nil
}

// checkoutBranch switches to an existing branch.
func (e *externalBackend) checkoutBranch(name string) error {
	_, err := e.run("checkout", name)
	if err != nil {
		return fmt.Errorf("checkout branch: %w", err)
	}
	return nil
}

// isDirty returns true if the worktree has uncommitted changes (staged or modified tracked files).
func (e *externalBackend) isDirty() (bool, error) {
	out, err := e.run("status", "--porcelain")
	if err != nil {
		return false, fmt.Errorf("get status: %w", err)
	}
	if out == "" {
		return false, nil
	}

	// check each line - only count tracked changes (not untracked files marked with ??)
	for line := range strings.SplitSeq(out, "\n") {
		if line == "" {
			continue
		}
		// untracked files (lines starting with "??") don't count as dirty
		if strings.HasPrefix(line, "??") {
			continue
		}
		return true, nil
	}
	return false, nil
}

// fileHasChanges returns true if the given file has uncommitted changes.
func (e *externalBackend) fileHasChanges(path string) (bool, error) {
	rel, err := e.toRelative(path)
	if err != nil {
		return false, err
	}

	// use -uall to list individual files, not collapsed directories
	out, err := e.run("status", "--porcelain", "-uall", "--", rel)
	if err != nil {
		return false, fmt.Errorf("check file status: %w", err)
	}
	return out != "", nil
}

// isIgnored returns true if the file matches an ignore rule and is not tracked.
func (e *externalBackend) isIgnored(path string) (bool, error) {
	rel, err := e.toRelative(path)
	if err != nil {
		return false, err
	}

	// not e.run: it drops the exit code when git also writes a warning or a trace to stderr
	cmd := exec.CommandContext(context.Background(), e.command, "check-ignore", "-q", "--", rel)
	cmd.Dir = e.path
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil {
		return true, nil
	}
	// exit code 1 is the "not ignored" answer, anything else is a failure
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("check ignored file: %w: %s", err, strings.TrimSpace(stderr.String()))
}

// fileAt returns the content of a file in the commit rev points to, and whether the commit has it.
func (e *externalBackend) fileAt(rev, rel string) (content string, found bool, err error) {
	entry, err := e.run("ls-tree", rev, "--", rel)
	if err != nil {
		return "", false, fmt.Errorf("look for %s in %s: %w", rel, rev, err)
	}
	if entry == "" {
		return "", false, nil
	}
	content, err = e.run("cat-file", "blob", rev+":"+rel)
	if err != nil {
		return "", false, fmt.Errorf("read %s in %s: %w", rel, rev, err)
	}
	return content, true, nil
}

// lastCommitWith returns the newest commit of rev that HEAD does not have, that changed one of paths and has text
// in its subject, or an empty string when there is none. text has to end the subject or be followed by a space
// there: a commit hook may add something, but "add plan: auth-tokens" is not "add plan: auth".
func (e *externalBackend) lastCommitWith(rev, text string, paths ...string) (string, error) {
	args := make([]string, 0, 6+len(paths))
	// without ^HEAD, a clone made with --filter=tree:0 fetches the trees of its whole history here. without
	// --full-history, git skips one side of a merge when both sides have the same text.
	args = append(args, "rev-list", "--full-history", "--format=%H %s", rev, "^HEAD", "--")
	for _, path := range paths {
		args = append(args, ":(literal)"+path)
	}
	out, err := e.run(args...)
	if err != nil {
		return "", fmt.Errorf("find commit in %s: %w", rev, err)
	}
	// rev-list also prints a "commit <hash>" line before each formatted one, which never has the text
	for line := range strings.Lines(out) {
		hash, subject, _ := strings.Cut(strings.TrimSpace(line), " ")
		if strings.Contains(subject+" ", text+" ") {
			return hash, nil
		}
	}
	return "", nil
}

// touchedInCommits reports whether a commit of rev that HEAD does not have added object at one of paths, or changed or
// removed it there.
func (e *externalBackend) touchedInCommits(rev, object string, paths ...string) (bool, error) {
	args := make([]string, 0, 6+len(paths))
	args = append(args, "log", "--format=%H", "--find-object="+object, rev, "^HEAD", "--")
	for _, path := range paths {
		args = append(args, ":(literal)"+path)
	}
	out, err := e.run(args...)
	if err != nil {
		return false, fmt.Errorf("find %s in %s: %w", object, rev, err)
	}
	return out != "", nil
}

// operationMarkers maps git state paths to the unfinished operations they signal.
var operationMarkers = []struct{ path, operation string }{
	{"MERGE_HEAD", "merge"},
	{"CHERRY_PICK_HEAD", "cherry-pick"},
	{"REVERT_HEAD", "revert"},
	{"rebase-apply", "rebase or am"},
	{"rebase-merge", "rebase"},
	{"BISECT_START", "bisect"},
}

// operationInProgress returns the name of an unfinished git operation, or empty when there is none.
// the marker paths are the only signal: once conflicts are resolved and staged, an in-progress merge
// is indistinguishable from ordinary staged work in status output.
func (e *externalBackend) operationInProgress() (string, error) {
	for _, m := range operationMarkers {
		out, err := e.run("rev-parse", "--git-path", m.path)
		if err != nil {
			return "", fmt.Errorf("resolve %s path: %w", m.path, err)
		}
		markerPath := strings.TrimSpace(out)
		if !filepath.IsAbs(markerPath) {
			markerPath = filepath.Join(e.path, markerPath)
		}
		if _, statErr := os.Stat(markerPath); statErr == nil {
			return m.operation, nil
		} else if !os.IsNotExist(statErr) {
			return "", fmt.Errorf("check %s marker: %w", m.path, statErr)
		}
	}
	return "", nil
}

// hasChangesOtherThan returns the list of dirty file paths (excluding the given file).
// a path that differs from the given file only by case is excluded only when sameFileOnDisk accepts it.
// this includes modified/deleted tracked files, staged changes, and untracked files (excluding gitignored).
// an empty slice means no other changes.
func (e *externalBackend) hasChangesOtherThan(path string) ([]string, error) {
	rel, err := e.toRelative(path)
	if err != nil {
		return nil, err
	}

	// use -uall to list individual files, not collapsed directories
	out, err := e.run("status", "--porcelain", "-uall")
	if err != nil {
		return nil, fmt.Errorf("get status: %w", err)
	}

	if out == "" {
		return nil, nil
	}

	var dirty []string
	for line := range strings.SplitSeq(out, "\n") {
		if line == "" {
			continue
		}
		// extract file path from porcelain output: "XY path" or "XY path -> newpath"
		filePath := e.extractPathFromPorcelain(line)
		if filePath == rel || (strings.EqualFold(filePath, rel) && e.sameFileOnDisk(rel, filePath)) {
			continue
		}
		dirty = append(dirty, filePath)
	}
	return dirty, nil
}

// sameFileOnDisk reports whether other, a spelling of rel that differs only by case, names the
// same file as rel on disk. a missing rel reports true, so a caller holding a differently-cased
// path still matches; a missing other is a deleted separate file and reports false.
func (e *externalBackend) sameFileOnDisk(rel, other string) bool {
	relInfo, err := os.Lstat(filepath.Join(e.path, rel))
	if err != nil {
		return true
	}
	otherInfo, err := os.Lstat(filepath.Join(e.path, other))
	if err != nil {
		return false
	}
	return os.SameFile(relInfo, otherInfo)
}

// hasChangesIn reports whether git sees a change in any of the paths. a path outside the repository has none.
// a scoped status comes first, because git may print a name in another form than the caller holds, such as an
// accent that macOS stores decomposed. it misses a file that git tracks in another case, so the names in the
// full status are then compared without case.
func (e *externalBackend) hasChangesIn(paths ...string) (bool, error) {
	var rels []string
	for _, path := range paths {
		rel, err := e.relativeOnDisk(path)
		if errors.Is(err, errOutsideRepository) {
			continue
		}
		if err != nil {
			return false, err
		}
		rels = append(rels, rel)
	}
	if len(rels) == 0 {
		return false, nil
	}

	out, err := e.run(append([]string{"status", "--porcelain", "-uall", "--"}, rels...)...)
	if err != nil {
		return false, fmt.Errorf("check file status: %w", err)
	}
	if out != "" {
		return true, nil
	}

	// without --no-renames a staged rename is one line, and only its new path would be compared
	out, err = e.run("status", "--porcelain", "-uall", "--no-renames")
	if err != nil {
		return false, fmt.Errorf("get status: %w", err)
	}
	for line := range strings.SplitSeq(out, "\n") {
		changed := e.extractPathFromPorcelain(line)
		if slices.ContainsFunc(rels, func(rel string) bool { return strings.EqualFold(rel, changed) }) {
			return true, nil
		}
	}
	return false, nil
}

// relativeOnDisk is toRelative for a caller that has to know whether the path is really outside the repository.
// it looks for the root among the parents with os.SameFile, because on macOS the root may be spelled in another
// case. errOutsideRepository means that no parent is the root; any other error means that it could not tell.
func (e *externalBackend) relativeOnDisk(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return e.toRelative(path)
	}
	root, err := os.Stat(e.path)
	if err != nil {
		return "", fmt.Errorf("stat repository root: %w", err)
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", fmt.Errorf("resolve directory of %q: %w", path, err)
	}
	for parent := dir; ; parent = filepath.Dir(parent) {
		info, statErr := os.Stat(parent)
		if statErr != nil {
			return "", fmt.Errorf("stat parent of %q: %w", path, statErr)
		}
		if os.SameFile(root, info) {
			rel, relErr := filepath.Rel(parent, filepath.Join(dir, filepath.Base(path)))
			if relErr != nil {
				return "", fmt.Errorf("relative path of %q: %w", path, relErr)
			}
			return filepath.ToSlash(rel), nil
		}
		if parent == filepath.Dir(parent) {
			return "", errOutsideRepository
		}
	}
}

// add stages a file for commit.
func (e *externalBackend) add(path string) error {
	rel, err := e.toRelative(path)
	if err != nil {
		return err
	}
	_, err = e.run("add", "--", rel)
	if err != nil {
		return fmt.Errorf("add file: %w", err)
	}
	return nil
}

// moveFile moves a file using git mv.
func (e *externalBackend) moveFile(src, dst string) error {
	srcRel, err := e.toRelative(src)
	if err != nil {
		return fmt.Errorf("invalid source path: %w", err)
	}
	dstRel, err := e.toRelative(dst)
	if err != nil {
		return fmt.Errorf("invalid destination path: %w", err)
	}
	_, err = e.run("mv", "--", srcRel, dstRel)
	if err != nil {
		return fmt.Errorf("move file: %w", err)
	}
	return nil
}

// commit creates a commit with the given message.
func (e *externalBackend) commit(msg string) error {
	_, err := e.run("commit", "-m", msg)
	if err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// commitFiles creates a commit restricted to the given paths only.
// other staged files remain staged but are excluded from this commit.
func (e *externalBackend) commitFiles(msg string, paths ...string) error {
	if len(paths) == 0 {
		return errors.New("commit files: no paths provided")
	}
	args := []string{"commit", "-m", msg, "--"}
	for _, p := range paths {
		rel, err := e.toRelative(p)
		if err != nil {
			return err
		}
		args = append(args, rel)
	}
	if _, err := e.run(args...); err != nil {
		return fmt.Errorf("commit files: %w", err)
	}
	return nil
}

// createInitialCommit stages all non-ignored files and creates an initial commit.
func (e *externalBackend) createInitialCommit(msg string) error {
	// git add -A respects .gitignore natively
	_, err := e.run("add", "-A")
	if err != nil {
		return fmt.Errorf("stage files: %w", err)
	}

	// check if anything was staged
	out, err := e.run("status", "--porcelain")
	if err != nil {
		return fmt.Errorf("check status: %w", err)
	}
	if out == "" {
		return errors.New("no files to commit")
	}

	_, err = e.run("commit", "-m", msg)
	if err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// diffStats returns change statistics between baseBranch and HEAD.
// returns zero stats if baseBranch doesn't exist or HEAD equals baseBranch.
func (e *externalBackend) diffStats(baseBranch string) (DiffStats, error) {
	// check if base branch exists (try local, remote, origin/ prefix)
	baseRef := e.resolveRef(baseBranch)
	if baseRef == "" {
		return DiffStats{}, nil
	}

	// check if HEAD equals base
	headHash, err := e.headHash()
	if err != nil {
		return DiffStats{}, nil //nolint:nilerr // no HEAD means no stats
	}

	baseCmd := exec.CommandContext(context.Background(), e.command, "rev-parse", baseRef)
	baseCmd.Dir = e.path
	baseOut, err := baseCmd.Output()
	if err != nil {
		return DiffStats{}, nil //nolint:nilerr // can't resolve base, return zero
	}
	if strings.TrimSpace(string(baseOut)) == headHash {
		return DiffStats{}, nil
	}

	// get numstat
	out, err := e.run("diff", "--numstat", baseRef+"...HEAD")
	if err != nil {
		return DiffStats{}, fmt.Errorf("diff numstat: %w", err)
	}

	if out == "" {
		return DiffStats{}, nil
	}

	var result DiffStats
	for line := range strings.SplitSeq(out, "\n") {
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 3 {
			continue
		}
		// binary files show "-" for additions/deletions
		if parts[0] == "-" || parts[1] == "-" {
			result.Files++
			continue
		}
		additions, _ := strconv.Atoi(parts[0])
		deletions, _ := strconv.Atoi(parts[1])
		result.Files++
		result.Additions += additions
		result.Deletions += deletions
	}
	return result, nil
}

// resolveRef tries to resolve a branch name to a valid git ref.
// checks local branch, remote tracking (origin/<name>), "origin/" prefixed names,
// and finally arbitrary refs like commit hashes or tags via rev-parse.
func (e *externalBackend) resolveRef(branchName string) string {
	// try local branch
	if e.refExists("refs/heads/" + branchName) {
		return branchName
	}

	// try remote tracking branch
	if e.refExists("refs/remotes/origin/" + branchName) {
		return "origin/" + branchName
	}

	// try as-is for "origin/" prefixed names
	if strings.HasPrefix(branchName, "origin/") {
		remoteName := branchName[7:]
		if e.refExists("refs/remotes/origin/" + remoteName) {
			return branchName
		}
	}

	// try as arbitrary ref (commit hash, tag, etc.) via rev-parse
	cmd := exec.CommandContext(context.Background(), e.command, "rev-parse", "--verify", "--quiet", branchName)
	cmd.Dir = e.path
	if cmd.Run() == nil {
		return branchName
	}

	return ""
}

// refExists checks if a git reference exists.
func (e *externalBackend) refExists(ref string) bool {
	cmd := exec.CommandContext(context.Background(), e.command, "show-ref", "--verify", "--quiet", ref)
	cmd.Dir = e.path
	return cmd.Run() == nil
}

// toRelative converts a path to be relative to the repository root, always with forward slashes.
// git speaks forward slashes on every platform, both in its own output (status --porcelain) and in
// the paths it accepts as arguments, while filepath.Clean and filepath.Rel yield backslashes on
// windows - an unconverted result would never match the paths git reports back.
func (e *externalBackend) toRelative(path string) (string, error) {
	if !filepath.IsAbs(path) {
		cleaned := filepath.Clean(path)
		if strings.HasPrefix(cleaned, "..") {
			return "", fmt.Errorf("path %q escapes repository root", path)
		}
		return filepath.ToSlash(cleaned), nil
	}

	// resolve symlinks for consistent comparison (macOS /var -> /private/var)
	resolved, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		// if can't resolve, use original path
		resolved = filepath.Dir(path)
	}
	path = filepath.Join(resolved, filepath.Base(path))

	rel, err := filepath.Rel(e.path, path)
	if err != nil {
		return "", fmt.Errorf("path outside repository: %w", err)
	}
	if strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("path %q is outside repository root %q", path, e.path)
	}
	return filepath.ToSlash(rel), nil
}

// addWorktree creates a git worktree at the given path.
// when createBranch is true, creates a new branch with `git worktree add <path> -b <branch>`.
// when createBranch is false, uses existing branch with `git worktree add <path> <branch>`.
func (e *externalBackend) addWorktree(path, branch string, createBranch bool) error {
	var args []string
	if createBranch {
		args = []string{"worktree", "add", path, "-b", branch}
	} else {
		args = []string{"worktree", "add", path, branch}
	}
	_, err := e.run(args...)
	if err != nil {
		return fmt.Errorf("add worktree: %w", err)
	}
	return nil
}

// removeWorktree removes a git worktree at the given path.
func (e *externalBackend) removeWorktree(path string) error {
	_, err := e.run("worktree", "remove", "--force", path)
	if err != nil {
		return fmt.Errorf("remove worktree: %w", err)
	}
	return nil
}

// pruneWorktrees prunes stale worktree entries.
func (e *externalBackend) pruneWorktrees() error {
	_, err := e.run("worktree", "prune")
	if err != nil {
		return fmt.Errorf("prune worktrees: %w", err)
	}
	return nil
}

// extractPathFromPorcelain extracts file path from git status --porcelain output.
// format: "XY path" or "XY original -> renamed"
func (e *externalBackend) extractPathFromPorcelain(line string) string {
	if len(line) < 4 {
		return ""
	}
	// skip the 2-char status code and space
	path := line[3:]
	// handle renames: "XY old -> new"
	if idx := strings.Index(path, " -> "); idx >= 0 {
		path = path[idx+4:]
	}
	// git C-quotes a path with spaces, quotes, backslashes or control bytes, and with the default
	// core.quotePath also non-ASCII bytes, so a name in a non-Latin script arrives as "\344\277\256...".
	// unquote it back to the plain name, otherwise comparing it to the path the caller holds never matches.
	if strings.HasPrefix(path, `"`) {
		if unquoted, err := strconv.Unquote(path); err == nil {
			return unquoted
		}
	}
	return path
}
