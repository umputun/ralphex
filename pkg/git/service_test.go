package git

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockLogger implements Logger interface for testing.
type mockLogger struct {
	logs []string
}

func (m *mockLogger) Printf(format string, args ...any) (int, error) {
	m.logs = append(m.logs, fmt.Sprintf(format, args...))
	return 0, nil
}

// noopLogger returns a no-op logger.
func noopServiceLogger() Logger {
	return &mockLogger{}
}

func TestNewService(t *testing.T) {
	t.Run("opens valid repo", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		assert.NotNil(t, svc)

		// resolve symlinks for consistent path comparison (macOS /var -> /private/var)
		expected, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)
		assert.Equal(t, expected, svc.Root())
	})

	t.Run("fails on non-repo", func(t *testing.T) {
		dir := t.TempDir()
		_, err := NewService(dir, noopServiceLogger())
		assert.Error(t, err)
	})

	t.Run("accepts custom vcs command", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger(), "git")
		require.NoError(t, err)
		assert.NotNil(t, svc)

		// verify it works normally with explicit "git"
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.NotEmpty(t, branch)
	})

	t.Run("defaults to git when vcs command is empty", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger(), "")
		require.NoError(t, err)
		assert.NotNil(t, svc)
	})

	t.Run("defaults to git when no vcs command provided", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		assert.NotNil(t, svc)
	})

	t.Run("fails with invalid vcs command", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		_, err := NewService(dir, noopServiceLogger(), "nonexistent-vcs")
		require.Error(t, err)
	})
}

func TestService_IsDefaultBranch(t *testing.T) {
	t.Run("returns true for master with empty default", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		isDefault, err := svc.IsDefaultBranch("")
		require.NoError(t, err)
		assert.True(t, isDefault)
	})

	t.Run("returns true for main with empty default", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		err = svc.CreateBranch("main")
		require.NoError(t, err)

		isDefault, err := svc.IsDefaultBranch("")
		require.NoError(t, err)
		assert.True(t, isDefault)
	})

	t.Run("returns true for master with explicit default", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		isDefault, err := svc.IsDefaultBranch("master")
		require.NoError(t, err)
		assert.True(t, isDefault)
	})

	t.Run("returns true for develop branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		err = svc.CreateBranch("develop")
		require.NoError(t, err)

		isDefault, err := svc.IsDefaultBranch("develop")
		require.NoError(t, err)
		assert.True(t, isDefault)
	})

	t.Run("returns true for trunk branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		err = svc.CreateBranch("trunk")
		require.NoError(t, err)

		isDefault, err := svc.IsDefaultBranch("trunk")
		require.NoError(t, err)
		assert.True(t, isDefault)
	})

	t.Run("strips origin prefix from default branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// on master, default branch "origin/master" should match after stripping prefix
		isDefault, err := svc.IsDefaultBranch("origin/master")
		require.NoError(t, err)
		assert.True(t, isDefault)
	})

	t.Run("returns false for feature branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		err = svc.CreateBranch("feature-test")
		require.NoError(t, err)

		isDefault, err := svc.IsDefaultBranch("master")
		require.NoError(t, err)
		assert.False(t, isDefault)
	})

	t.Run("returns false for detached HEAD", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		hash, err := svc.HeadHash()
		require.NoError(t, err)

		// checkout commit directly via git CLI to create detached HEAD
		runGit(t, dir, "checkout", hash)

		// re-open service to pick up detached HEAD state
		svc, err = NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		isDefault, err := svc.IsDefaultBranch("")
		require.NoError(t, err)
		assert.False(t, isDefault)
	})
}

func TestService_CreateBranchForPlan(t *testing.T) {
	t.Run("returns nil on feature branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create and switch to feature branch
		err = svc.CreateBranch("feature-test")
		require.NoError(t, err)

		log := &mockLogger{}
		svc.log = log

		err = svc.CreateBranchForPlan(filepath.Join(dir, "docs", "plans", "feature.md"), "master", "")
		require.NoError(t, err)

		// should not have logged anything (no branch created)
		assert.Empty(t, log.logs)

		// should still be on feature-test
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "feature-test", branch)
	})

	t.Run("creates branch from plan file name", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "add-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.NoError(t, err)

		// should have created branch
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "add-feature", branch)

		// should have logged creation
		assert.Len(t, log.logs, 2) // creating branch + committing plan
	})

	t.Run("switches to existing branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create the branch first but stay on master
		err = svc.CreateBranch("existing-feature")
		require.NoError(t, err)
		err = svc.repo.checkoutBranch("master")
		require.NoError(t, err)

		log := &mockLogger{}
		svc.log = log

		// create plan file with matching name
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "existing-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.NoError(t, err)

		// should have switched to existing branch
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "existing-feature", branch)

		// first log should mention "switching"
		assert.Contains(t, log.logs[0], "switching")
	})

	t.Run("fails with other uncommitted changes", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		// create another uncommitted file
		otherFile := filepath.Join(dir, "other.txt")
		require.NoError(t, os.WriteFile(otherFile, []byte("other content"), 0o600))

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "worktree has uncommitted changes")
		assert.Contains(t, err.Error(), "other.txt")
	})

	t.Run("auto-commits plan file if only dirty file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create untracked plan file (the only dirty file)
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "new-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# New Feature Plan"), 0o600))

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.NoError(t, err)

		// should have created branch and committed plan
		assert.Len(t, log.logs, 2)
		assert.Contains(t, log.logs[1], "committing plan file")

		// verify plan was committed
		hasChanges, err := svc.repo.fileHasChanges(planFile)
		require.NoError(t, err)
		assert.False(t, hasChanges, "plan file should be committed")
	})

	t.Run("does not commit if plan already committed", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create and commit plan file while on master
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "committed-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		log := &mockLogger{}
		svc.log = log

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.NoError(t, err)

		// should only have one log (creating branch, no committing)
		assert.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], "creating branch")
	})

	t.Run("strips date prefix from branch name", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create plan file with date prefix
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "2024-01-15-add-auth.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.NoError(t, err)

		// branch name should not have date prefix
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "add-auth", branch)
	})

	t.Run("creates branch from develop as default branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// switch to develop branch (simulating gitflow default)
		require.NoError(t, svc.CreateBranch("develop"))

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "gitflow-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		log := &mockLogger{}
		svc.log = log

		err = svc.CreateBranchForPlan(planFile, "develop", "")
		require.NoError(t, err)

		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "gitflow-feature", branch)
		assert.Len(t, log.logs, 2) // creating branch + committing plan
	})

	t.Run("skips branch creation with origin prefix default", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// switch to feature branch
		require.NoError(t, svc.CreateBranch("feature-x"))

		log := &mockLogger{}
		svc.log = log

		// default branch is "origin/master" but we're on feature-x, should skip
		err = svc.CreateBranchForPlan(filepath.Join(dir, "docs", "plans", "feature.md"), "origin/master", "")
		require.NoError(t, err)
		assert.Empty(t, log.logs) // no branch created
	})

	t.Run("commits plan file with case-mismatched path", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create plan file with specific case
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "Branch-Case.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Branch Case Plan"), 0o600))

		// call CreateBranchForPlan with lowercase path (different case)
		lowercasePlan := filepath.Join(plansDir, "branch-case.md")
		err = svc.CreateBranchForPlan(lowercasePlan, "master", "")
		require.NoError(t, err, "should succeed despite case mismatch in plan file path")

		// verify branch created (name derived from resolved on-disk case)
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "Branch-Case", branch)

		// verify plan was committed (no uncommitted changes)
		hasChanges, err := svc.repo.fileHasChanges(planFile)
		require.NoError(t, err)
		assert.False(t, hasChanges, "plan file should be committed")
	})

	t.Run("refuses a staged case-twin of the plan", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "Plan.md")
		twinFile := filepath.Join(plansDir, "plan.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, os.WriteFile(twinFile, []byte("# Twin"), 0o600))
		skipIfSameFile(t, planFile, twinFile)

		runGit(t, dir, "add", "docs/plans/plan.md")

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "uncommitted changes")
		assert.Contains(t, err.Error(), "docs/plans/plan.md")

		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "master", branch)
		assert.Contains(t, runGit(t, dir, "status", "--porcelain"), "A  docs/plans/plan.md")
	})

	t.Run("commits both sides of a plan renamed with git mv", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		oldPlan := filepath.Join(plansDir, "old-plan.md")
		newPlan := filepath.Join(plansDir, "new-plan.md")
		require.NoError(t, os.WriteFile(oldPlan, []byte("# Plan"), 0o600))
		runGit(t, dir, "add", "docs/plans/old-plan.md")
		runGit(t, dir, "commit", "-m", "add old plan")

		runGit(t, dir, "mv", "docs/plans/old-plan.md", "docs/plans/new-plan.md")
		require.NoError(t, svc.CreateBranchForPlan(newPlan, "master", ""))

		assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
		files := runGit(t, dir, "ls-tree", "-r", "--name-only", "HEAD")
		assert.Contains(t, files, "docs/plans/new-plan.md")
		assert.NotContains(t, files, "docs/plans/old-plan.md")
	})

	t.Run("commits a case-only rename of the plan", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		oldPlan := filepath.Join(plansDir, "feature.md")
		newPlan := filepath.Join(plansDir, "Feature.md")
		require.NoError(t, os.WriteFile(oldPlan, []byte("# Plan"), 0o600))
		runGit(t, dir, "add", "docs/plans/feature.md")
		runGit(t, dir, "commit", "-m", "add plan")

		runGit(t, dir, "mv", "docs/plans/feature.md", "docs/plans/Feature.md")
		require.NoError(t, svc.CreateBranchForPlan(newPlan, "master", ""))

		assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
		files := runGit(t, dir, "ls-tree", "-r", "--name-only", "HEAD")
		assert.Contains(t, files, "docs/plans/Feature.md")
		assert.NotContains(t, files, "docs/plans/feature.md")
		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "Feature", branch)
	})

	t.Run("branch override used instead of plan filename", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, &mockLogger{})
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "2026-04-30-some-long-generated-name.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		err = svc.CreateBranchForPlan(planFile, "master", "my-custom-branch")
		require.NoError(t, err)

		branch, err := svc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "my-custom-branch", branch)
	})
}

// failingStatusBackend is a backend whose check for changes always fails.
type failingStatusBackend struct{ backend }

func (failingStatusBackend) hasChangesIn(...string) (bool, error) {
	return false, errors.New("status failed")
}

func TestService_MovePlanToCompleted(t *testing.T) {
	t.Run("moves tracked file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create and commit plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		log := &mockLogger{}
		svc.log = log

		_, _, err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		// original file should not exist
		_, err = os.Stat(planFile)
		assert.True(t, os.IsNotExist(err))

		// completed file should exist
		completedPath := filepath.Join(plansDir, "completed", "feature.md")
		_, err = os.Stat(completedPath)
		require.NoError(t, err)

		// should have logged the move
		assert.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], "moved plan")
	})

	t.Run("moves untracked file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create untracked plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "untracked-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		_, _, err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		// original file should not exist
		_, err = os.Stat(planFile)
		assert.True(t, os.IsNotExist(err))

		// completed file should exist
		completedPath := filepath.Join(plansDir, "completed", "untracked-feature.md")
		_, err = os.Stat(completedPath)
		require.NoError(t, err)
	})

	t.Run("leaves unrelated staged changes out of the commit", func(t *testing.T) {
		// pins #435: the archive commit swept unrelated work staged in the main checkout
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		unrelated := filepath.Join(dir, "unrelated.txt")
		require.NoError(t, os.WriteFile(unrelated, []byte("wip"), 0o600))
		require.NoError(t, svc.repo.add(unrelated))

		_, _, err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		files := runGit(t, dir, "show", "--name-status", "--format=", "HEAD")
		assert.NotContains(t, files, "unrelated.txt", "unrelated staged file must stay out of the archive commit")
		assert.Contains(t, files, "docs/plans/completed/feature.md")
		assert.Contains(t, files, "docs/plans/feature.md",
			"git mv stages the source deletion, so the source must be committed too or the rename is half recorded")

		tree := runGit(t, dir, "ls-tree", "-r", "--name-only", "HEAD", "docs/")
		assert.NotContains(t, tree, "docs/plans/feature.md\n",
			"plan must not survive at its original path in HEAD")

		assert.Equal(t, "A  unrelated.txt\n", runGit(t, dir, "status", "--porcelain", "--", unrelated),
			"unrelated file must remain staged, not unstaged or discarded")
	})

	t.Run("leaves unrelated staged changes out of the commit for untracked plan", func(t *testing.T) {
		// untracked plan takes the os.Rename fallback, which stages only the destination
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "untracked.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		unrelated := filepath.Join(dir, "unrelated.txt")
		require.NoError(t, os.WriteFile(unrelated, []byte("wip"), 0o600))
		require.NoError(t, svc.repo.add(unrelated))

		_, _, err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		files := runGit(t, dir, "show", "--name-status", "--format=", "HEAD")
		assert.NotContains(t, files, "unrelated.txt", "unrelated staged file must stay out of the archive commit")
		assert.Contains(t, files, "docs/plans/completed/untracked.md")

		assert.Equal(t, "A  unrelated.txt\n", runGit(t, dir, "status", "--porcelain", "--", unrelated),
			"unrelated file must remain staged, not unstaged or discarded")
	})

	t.Run("moves a plan git does not track without a commit", func(t *testing.T) {
		tests := []struct {
			name            string
			gitignore       string
			planOutsideRepo bool
		}{
			{name: "ignored plans directory", gitignore: "docs/plans/\n"},
			{name: "ignored completed directory", gitignore: "completed/\n"},
			{name: "outside the repository", planOutsideRepo: true},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				dir := setupExternalTestRepo(t)
				log := &mockLogger{}
				svc, err := NewService(dir, log)
				require.NoError(t, err)

				require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(tc.gitignore), 0o600))
				runGit(t, dir, "add", ".gitignore")
				runGit(t, dir, "commit", "-m", "add gitignore")
				headBefore, err := svc.HeadHash()
				require.NoError(t, err)

				plansDir := filepath.Join(dir, "docs", "plans")
				if tc.planOutsideRepo {
					plansDir = t.TempDir()
				}
				require.NoError(t, os.MkdirAll(plansDir, 0o750))
				planFile := filepath.Join(plansDir, "feature.md")
				require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

				_, movedOnly, err := svc.MovePlanToCompleted(planFile)
				require.NoError(t, err)

				assert.True(t, movedOnly)
				assert.NoFileExists(t, planFile)
				assert.FileExists(t, filepath.Join(plansDir, "completed", "feature.md"))
				headAfter, err := svc.HeadHash()
				require.NoError(t, err)
				assert.Equal(t, headBefore, headAfter)
				assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
				require.Len(t, log.logs, 1, "no staging warning")
				assert.Contains(t, log.logs[0], "moved plan")
			})
		}
	})

	t.Run("commits the move of a tracked plan in an ignored directory", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("docs/plans/\n"), 0o600))
		runGit(t, dir, "add", "-f", ".gitignore", "docs/plans/feature.md")
		runGit(t, dir, "commit", "-m", "add plan")

		_, movedOnly, err := svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		assert.False(t, movedOnly)
		files := runGit(t, dir, "ls-tree", "-r", "--name-only", "HEAD", "docs/")
		assert.Equal(t, "docs/plans/completed/feature.md\n", files)
		assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
	})

	repoIgnoringTrackedPlan := func(t *testing.T, name string) (svc *Service, dir, planFile string) {
		t.Helper()
		dir = setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile = filepath.Join(dir, "docs", "plans", name)
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("docs/plans/\n"), 0o600))
		runGit(t, dir, "add", "-f", ".gitignore", "docs/plans/"+name)
		runGit(t, dir, "commit", "-m", "add plan")
		return svc, dir, planFile
	}

	t.Run("commits an ignored plan when completed is not ignored", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("docs/plans/*.md\n"), 0o600))
		runGit(t, dir, "add", ".gitignore")
		runGit(t, dir, "commit", "-m", "add gitignore")
		planFile := filepath.Join(dir, "docs", "plans", "feature.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		_, movedOnly, err := svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		assert.False(t, movedOnly)
		assert.Equal(t, "docs/plans/completed/feature.md\n", runGit(t, dir, "ls-tree", "-r", "--name-only", "HEAD", "docs/"))
	})

	t.Run("commits an untracked plan whose name git prints in another form", func(t *testing.T) {
		for _, rel := range []string{"docs/plans/A -> B/fix.md", "docs/plans/cafe\u0301.md"} {
			t.Run(rel, func(t *testing.T) {
				dir := setupExternalTestRepo(t)
				svc, err := NewService(dir, noopServiceLogger())
				require.NoError(t, err)
				planFile := filepath.Join(dir, filepath.FromSlash(rel))
				if err = os.MkdirAll(filepath.Dir(planFile), 0o750); err != nil {
					t.Skipf("name not allowed here: %v", err)
				}
				require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

				_, movedOnly, err := svc.MovePlanToCompleted(planFile)
				require.NoError(t, err)

				assert.False(t, movedOnly)
				assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
			})
		}
	})

	t.Run("reports a renamed plan removed from the index but not committed", func(t *testing.T) {
		// only the source has a change: the caller holds the old name and completed/ is ignored
		svc, dir, sourceFile := repoIgnoringTrackedPlan(t, "20260512-foo.md")
		runGit(t, dir, "rm", "--cached", "docs/plans/20260512-foo.md")

		_, _, err := svc.MovePlanToCompleted(filepath.Join(filepath.Dir(sourceFile), "2026-05-12-foo.md"))
		require.ErrorContains(t, err, "commit plan move")
		assert.Equal(t, "D  docs/plans/20260512-foo.md\n", runGit(t, dir, "status", "--porcelain"))
	})

	t.Run("reports a tracked plan renamed during the run", func(t *testing.T) {
		svc, dir, planFile := repoIgnoringTrackedPlan(t, "2026-05-12-foo.md")
		require.NoError(t, os.Rename(planFile, filepath.Join(filepath.Dir(planFile), "20260512-foo.md")))

		_, _, err := svc.MovePlanToCompleted(planFile)
		require.ErrorContains(t, err, "commit plan move")
		assert.Equal(t, " D docs/plans/2026-05-12-foo.md\n", runGit(t, dir, "status", "--porcelain"))
	})

	// a finished plan stays active in docs/plans when the deletion of its old name is not committed
	t.Run("commits the names a plan had before the move", func(t *testing.T) {
		const dashed, compact = "docs/plans/2026-05-12-foo.md", "docs/plans/20260512-foo.md"
		tests := []struct {
			name     string
			steps    [][]string
			archived string
		}{
			{name: "committed plan renamed by mv", archived: "20260512-foo.md",
				steps: [][]string{{"git", "add", dashed}, {"git", "commit", "-m", "add"}, {"mv", dashed, compact}}},
			{name: "committed plan renamed by git mv", archived: "20260512-foo.md",
				steps: [][]string{{"git", "add", dashed}, {"git", "commit", "-m", "add"}, {"git", "mv", dashed, compact}}},
			{name: "renamed copy committed without the deletion", archived: "20260512-foo.md",
				steps: [][]string{{"git", "add", dashed}, {"git", "commit", "-m", "add"}, {"mv", dashed, compact},
					{"git", "add", compact}, {"git", "commit", "-m", "add renamed"}}},
			{name: "staged plan renamed by mv", archived: "20260512-foo.md",
				steps: [][]string{{"git", "add", dashed}, {"mv", dashed, compact}}},
			{name: "staged plan not renamed", archived: "2026-05-12-foo.md", steps: [][]string{{"git", "add", dashed}}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				dir := setupExternalTestRepo(t)
				svc, err := NewService(dir, noopServiceLogger())
				require.NoError(t, err)
				planFile := filepath.Join(dir, dashed)
				require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
				require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
				for _, step := range tc.steps {
					if step[0] == "git" {
						runGit(t, dir, step[1:]...)
						continue
					}
					require.NoError(t, os.Rename(filepath.Join(dir, step[1]), filepath.Join(dir, step[2])))
				}

				_, movedOnly, err := svc.MovePlanToCompleted(planFile)
				require.NoError(t, err)

				assert.False(t, movedOnly)
				assert.Equal(t, "docs/plans/completed/"+tc.archived+"\n",
					runGit(t, dir, "ls-tree", "-r", "--name-only", "HEAD", "docs/"))
				assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
			})
		}
	})

	t.Run("commits an untracked plan renamed during the run", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		planFile := filepath.Join(dir, "docs", "plans", "2026-05-12-foo.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(planFile), "20260512-foo.md"), []byte("# Plan"), 0o600))

		_, movedOnly, err := svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		assert.False(t, movedOnly)
		assert.Equal(t, "docs/plans/completed/20260512-foo.md\n",
			runGit(t, dir, "ls-tree", "-r", "--name-only", "HEAD", "docs/"))
		assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
	})

	t.Run("reports a failed status check", func(t *testing.T) {
		svc, dir, planFile := repoIgnoringTrackedPlan(t, "tracked.md")
		planFile = filepath.Join(filepath.Dir(planFile), "ignored.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		svc.repo = failingStatusBackend{svc.repo}

		_, _, err := svc.MovePlanToCompleted(planFile)
		require.ErrorContains(t, err, "commit plan move")
		assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
	})

	t.Run("leaves another plan alone when the plan is gone", func(t *testing.T) {
		svc, dir, other := repoIgnoringTrackedPlan(t, "Plan.md")
		planFile := filepath.Join(filepath.Dir(other), "plan.md")
		if _, err := os.Stat(planFile); err == nil {
			t.Skip("filesystem is case-insensitive")
		}

		_, _, err := svc.MovePlanToCompleted(planFile)
		require.ErrorContains(t, err, "move plan")
		assert.FileExists(t, other)
		assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
	})

	t.Run("plan entered in another case", func(t *testing.T) {
		tests := []struct {
			name            string
			enteredPath     string
			gitignore       string
			otherCaseOnDisk bool
			wantCommit      bool
		}{
			{name: "file name", enteredPath: "Proj/docs/plans/plan.md", gitignore: "completed/\n", wantCommit: true},
			{name: "file name on disk", enteredPath: "Proj/docs/plans/Plan.md", gitignore: "*.log\n", otherCaseOnDisk: true, wantCommit: true},
			{name: "plans directory", enteredPath: "Proj/docs/Plans/Plan.md", gitignore: "completed/\n"},
			{name: "repository directory", enteredPath: "proj/docs/plans/Plan.md", gitignore: "*.log\n"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				parent, dir := t.TempDir(), setupExternalTestRepo(t)
				require.NoError(t, os.Rename(dir, filepath.Join(parent, "Proj")))
				dir = filepath.Join(parent, "Proj")
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "docs", "plans", "Plan.md"), []byte("# Plan"), 0o600))
				if _, err := os.Stat(filepath.Join(parent, "proj")); err != nil {
					t.Skip("filesystem is case-sensitive")
				}
				planFile := filepath.Join(parent, filepath.FromSlash(tc.enteredPath))
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(tc.gitignore), 0o600))
				runGit(t, dir, "add", ".gitignore", "docs/plans/Plan.md")
				runGit(t, dir, "commit", "-m", "add plan")
				if tc.otherCaseOnDisk {
					plans, tmp := filepath.Join(dir, "docs", "plans"), filepath.Join(parent, "tmp.md")
					require.NoError(t, os.Rename(filepath.Join(plans, "Plan.md"), tmp))
					require.NoError(t, os.Rename(tmp, filepath.Join(plans, "plan.md")))
				}
				svc, err := NewService(dir, noopServiceLogger())
				require.NoError(t, err)

				_, movedOnly, err := svc.MovePlanToCompleted(planFile)
				if !tc.wantCommit {
					require.Error(t, err, "the deletion of docs/plans/Plan.md is not committed")
					return
				}
				require.NoError(t, err)
				assert.False(t, movedOnly)
				assert.Equal(t, "docs/plans/completed/Plan.md\n", runGit(t, dir, "ls-tree", "-r", "--name-only", "HEAD", "docs/"))
				assert.Empty(t, runGit(t, dir, "status", "--porcelain"))
			})
		}
	})

	t.Run("creates completed directory", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		// verify completed dir doesn't exist
		completedDir := filepath.Join(plansDir, "completed")
		_, err = os.Stat(completedDir)
		require.True(t, os.IsNotExist(err))

		_, _, err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		// completed dir should now exist
		info, err := os.Stat(completedDir)
		require.NoError(t, err)
		assert.True(t, info.IsDir())
	})

	t.Run("returns nil if already moved to completed", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create completed directory with plan file already there (simulating prior move)
		plansDir := filepath.Join(dir, "docs", "plans")
		completedDir := filepath.Join(plansDir, "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		completedPath := filepath.Join(completedDir, "already-moved.md")
		require.NoError(t, os.WriteFile(completedPath, []byte("# Plan"), 0o600))
		runGit(t, dir, "add", "docs")
		runGit(t, dir, "commit", "-m", "archive plan")

		// source file does not exist
		planFile := filepath.Join(plansDir, "already-moved.md")
		_, err = os.Stat(planFile)
		require.True(t, os.IsNotExist(err))

		// should return nil (not error)
		_, movedOnly, err := svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)
		assert.False(t, movedOnly)

		// should have logged skip message
		require.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], "already in completed")
	})

	t.Run("does not report an archive as committed when git cannot tell", func(t *testing.T) {
		svc, dir, planFile := repoIgnoringTrackedPlan(t, "feature.md")
		require.NoError(t, os.MkdirAll(filepath.Join(filepath.Dir(planFile), "completed"), 0o750))
		runGit(t, dir, "mv", "docs/plans/feature.md", "docs/plans/completed/feature.md")
		runGit(t, dir, "commit", "-m", "archive plan")
		_, movedOnly, err := svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)
		require.False(t, movedOnly)

		log := &mockLogger{}
		svc.repo, svc.log = failingStatusBackend{svc.repo}, log
		_, movedOnly, err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)
		assert.True(t, movedOnly)
		assert.Contains(t, strings.Join(log.logs, ""), "status failed")
	})

	t.Run("does not report an archive outside the repository as committed", func(t *testing.T) {
		svc, err := NewService(setupExternalTestRepo(t), noopServiceLogger())
		require.NoError(t, err)
		outside := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(outside, "completed"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(outside, "completed", "feature.md"), []byte("# Plan"), 0o600))

		_, movedOnly, err := svc.MovePlanToCompleted(filepath.Join(outside, "feature.md"))
		require.NoError(t, err)
		assert.True(t, movedOnly)
	})

	t.Run("returns nil if renamed to compact date in completed", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// simulate prior move that also renamed dashed → compact date prefix
		plansDir := filepath.Join(dir, "docs", "plans")
		completedDir := filepath.Join(plansDir, "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		completedPath := filepath.Join(completedDir, "20260512-foo.md")
		require.NoError(t, os.WriteFile(completedPath, []byte("# Plan"), 0o600))

		// caller still references the original dashed-format path
		planFile := filepath.Join(plansDir, "2026-05-12-foo.md")
		_, err = os.Stat(planFile)
		require.True(t, os.IsNotExist(err))

		_, _, err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		require.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], "already in completed")
		assert.Contains(t, log.logs[0], "renamed")
		assert.Contains(t, log.logs[0], "20260512-foo.md")
	})

	t.Run("returns nil if renamed to dashed date in completed", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// simulate prior move that also renamed compact → dashed date prefix
		plansDir := filepath.Join(dir, "docs", "plans")
		completedDir := filepath.Join(plansDir, "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		completedPath := filepath.Join(completedDir, "2026-05-12-foo.md")
		require.NoError(t, os.WriteFile(completedPath, []byte("# Plan"), 0o600))

		// caller still references the original compact-format path
		planFile := filepath.Join(plansDir, "20260512-foo.md")
		_, err = os.Stat(planFile)
		require.True(t, os.IsNotExist(err))

		_, _, err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		require.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], "already in completed")
		assert.Contains(t, log.logs[0], "renamed")
		assert.Contains(t, log.logs[0], "2026-05-12-foo.md")
	})

	t.Run("moves file renamed in place to compact date", func(t *testing.T) {
		// caller references original dashed path, file was renamed in place to compact
		// e.g. git mv docs/plans/2026-05-12-foo.md docs/plans/20260512-foo.md
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		renamedPath := filepath.Join(plansDir, "20260512-foo.md")
		require.NoError(t, os.WriteFile(renamedPath, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(renamedPath))
		require.NoError(t, svc.repo.commit("add plan with renamed basename"))

		// caller still passes the original dashed path
		planFile := filepath.Join(plansDir, "2026-05-12-foo.md")
		_, err = os.Stat(planFile)
		require.True(t, os.IsNotExist(err))

		_, _, err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		// renamed source should be gone
		_, err = os.Stat(renamedPath)
		assert.True(t, os.IsNotExist(err))

		// destination uses the renamed basename
		completedPath := filepath.Join(plansDir, "completed", "20260512-foo.md")
		_, err = os.Stat(completedPath)
		require.NoError(t, err)
	})

	t.Run("moves file renamed in place to dashed date", func(t *testing.T) {
		// mirror: caller references compact, file renamed in place to dashed
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		renamedPath := filepath.Join(plansDir, "2026-05-12-foo.md")
		require.NoError(t, os.WriteFile(renamedPath, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(renamedPath))
		require.NoError(t, svc.repo.commit("add plan with renamed basename"))

		planFile := filepath.Join(plansDir, "20260512-foo.md")
		_, err = os.Stat(planFile)
		require.True(t, os.IsNotExist(err))

		_, _, err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		_, err = os.Stat(renamedPath)
		assert.True(t, os.IsNotExist(err))

		completedPath := filepath.Join(plansDir, "completed", "2026-05-12-foo.md")
		_, err = os.Stat(completedPath)
		require.NoError(t, err)
	})

	t.Run("in-place rename wins over stale completed copy", func(t *testing.T) {
		// caller passes original dashed path. file was renamed in place to compact AND a stale
		// completed/<original-basename> exists from a prior run. the in-place rename is the
		// active plan and must be moved; the stale completed/ copy must not short-circuit.
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))

		// active plan at compact basename (renamed in place)
		renamedPath := filepath.Join(plansDir, "20260512-foo.md")
		require.NoError(t, os.WriteFile(renamedPath, []byte("# Plan (current)"), 0o600))
		require.NoError(t, svc.repo.add(renamedPath))
		require.NoError(t, svc.repo.commit("add plan with renamed basename"))

		// stale completed copy at original (dashed) basename from a prior run
		completedDir := filepath.Join(plansDir, "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		stalePath := filepath.Join(completedDir, "2026-05-12-foo.md")
		require.NoError(t, os.WriteFile(stalePath, []byte("# Plan (stale)"), 0o600))

		// caller still references the original dashed path
		planFile := filepath.Join(plansDir, "2026-05-12-foo.md")
		_, err = os.Stat(planFile)
		require.True(t, os.IsNotExist(err))

		_, _, err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		// renamed source should be gone (was moved, not abandoned)
		_, err = os.Stat(renamedPath)
		assert.True(t, os.IsNotExist(err), "active in-place renamed file should have been moved")

		// destination uses the renamed basename
		movedPath := filepath.Join(completedDir, "20260512-foo.md")
		movedContent, err := os.ReadFile(movedPath) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "# Plan (current)", string(movedContent), "moved file should contain current content")

		// stale completed copy is left in place (not our responsibility to clean up)
		staleContent, err := os.ReadFile(stalePath) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "# Plan (stale)", string(staleContent))
	})

	t.Run("collision between in-place rename and stale completed/<altBase> fails without clobbering", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))

		// active plan at compact basename (renamed in place, tracked)
		renamedPath := filepath.Join(plansDir, "20260512-foo.md")
		require.NoError(t, os.WriteFile(renamedPath, []byte("# Plan (current)"), 0o600))
		require.NoError(t, svc.repo.add(renamedPath))
		require.NoError(t, svc.repo.commit("add plan with renamed basename"))

		// stale completed copy at compact basename from a prior run with same slug+date
		completedDir := filepath.Join(plansDir, "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		stalePath := filepath.Join(completedDir, "20260512-foo.md")
		require.NoError(t, os.WriteFile(stalePath, []byte("# Plan (stale)"), 0o600))

		// caller references the original dashed path
		planFile := filepath.Join(plansDir, "2026-05-12-foo.md")
		_, err = os.Stat(planFile)
		require.True(t, os.IsNotExist(err))

		statusBefore := runGit(t, dir, "status", "--porcelain")

		_, _, err = svc.MovePlanToCompleted(planFile)
		require.Error(t, err, "a collision is not an archived plan and must not report success")
		assert.Contains(t, err.Error(), "refusing to overwrite")

		activeContent, err := os.ReadFile(renamedPath) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "# Plan (current)", string(activeContent), "active in-place renamed file must be preserved")

		staleContent, err := os.ReadFile(stalePath) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "# Plan (stale)", string(staleContent), "stale completed copy must be preserved")

		assert.Equal(t, statusBefore, runGit(t, dir, "status", "--porcelain"), "no dangling source deletion")
		assert.Empty(t, log.logs, "a refused move must not log an archive line")
	})

	t.Run("collision with an uncommitted completed copy of the same basename fails without clobbering", func(t *testing.T) {
		// pins docs/backlog/plan-archive-same-basename-collision-clobbers.md: os.Rename replaced a
		// never-committed archive copy and MovePlanToCompleted returned nil
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "20260512-foo.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan (active)"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		completedDir := filepath.Join(plansDir, "completed")
		require.NoError(t, os.MkdirAll(completedDir, 0o750))
		archivedPath := filepath.Join(completedDir, "20260512-foo.md")
		require.NoError(t, os.WriteFile(archivedPath, []byte("# Plan (earlier run)"), 0o600))

		statusBefore := runGit(t, dir, "status", "--porcelain")

		_, _, err = svc.MovePlanToCompleted(planFile)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing to overwrite")

		archivedContent, err := os.ReadFile(archivedPath) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "# Plan (earlier run)", string(archivedContent), "uncommitted archive copy is unrecoverable if lost")

		activeContent, err := os.ReadFile(planFile) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, "# Plan (active)", string(activeContent))

		assert.Equal(t, statusBefore, runGit(t, dir, "status", "--porcelain"), "no dangling source deletion")
	})
}

func TestService_MovePlanToCompleted_archivedByRun(t *testing.T) {
	runSteps := func(t *testing.T, dir string, steps [][]string) {
		t.Helper()
		for _, step := range steps {
			switch step[0] {
			case "git":
				runGit(t, dir, step[1:]...)
			case "mv":
				require.NoError(t, os.Rename(filepath.Join(dir, step[1]), filepath.Join(dir, step[2])))
			case "write":
				require.NoError(t, os.WriteFile(filepath.Join(dir, step[1]), []byte(step[2]), 0o600))
			}
		}
	}

	t.Run("tells whether the run committed its own archive", func(t *testing.T) {
		const dashed, compact = "docs/plans/2026-05-12-foo.md", "docs/plans/20260512-foo.md"
		const archivedDashed, archivedCompact = "docs/plans/completed/2026-05-12-foo.md", "docs/plans/completed/20260512-foo.md"
		commit := []string{"git", "commit", "-am", "archive"}
		tests := []struct {
			name      string
			earlier   bool
			steps     [][]string
			movedOnly bool
		}{
			{name: "committed", steps: [][]string{{"git", "mv", dashed, archivedDashed}, commit}},
			{name: "renamed and committed", steps: [][]string{{"git", "mv", dashed, archivedCompact}, commit}},
			{name: "moved by mv", steps: [][]string{{"mv", dashed, archivedDashed}}, movedOnly: true},
			{name: "moved by git mv", steps: [][]string{{"git", "mv", dashed, archivedDashed}}, movedOnly: true},
			{name: "only the deletion committed", steps: [][]string{{"mv", dashed, archivedDashed}, commit}, movedOnly: true},
			{name: "only the copy committed", movedOnly: true, steps: [][]string{{"mv", dashed, archivedDashed},
				{"git", "add", archivedDashed}, {"git", "commit", "-m", "archive"}}},
			{name: "edited after the commit", movedOnly: true,
				steps: [][]string{{"git", "mv", dashed, archivedDashed}, commit, {"write", archivedDashed, "- [x] step"}}},
			{name: "completed ignored", movedOnly: true, steps: [][]string{{"write", ".gitignore", "completed/\n"},
				{"git", "add", ".gitignore"}, {"mv", dashed, archivedDashed}, commit}},
			{name: "only the deletion committed, next to an earlier plan", earlier: true, movedOnly: true,
				steps: [][]string{{"mv", dashed, archivedCompact}, commit}},
			{name: "under a name of its own, next to an earlier plan", earlier: true, movedOnly: true,
				steps: [][]string{{"mv", dashed, "docs/plans/completed/foo-2.md"}, commit}},
			{name: "renamed and committed, then only the copy committed", movedOnly: true,
				steps: [][]string{{"git", "mv", dashed, compact}, commit, {"mv", compact, archivedCompact},
					{"git", "add", archivedCompact}, {"git", "commit", "-m", "archive"}}},
			{name: "committed next to an earlier plan", earlier: true,
				steps: [][]string{{"git", "mv", dashed, archivedCompact}, commit}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				dir := setupExternalTestRepo(t)
				svc, err := NewService(dir, noopServiceLogger())
				require.NoError(t, err)
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans", "completed"), 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(dir, dashed), []byte("# Plan"), 0o600))
				if tc.earlier {
					require.NoError(t, os.WriteFile(filepath.Join(dir, archivedDashed), []byte("# Earlier"), 0o600))
				}
				runGit(t, dir, "add", "docs")
				runGit(t, dir, "commit", "-m", "add plan")
				runSteps(t, dir, tc.steps)

				_, movedOnly, err := svc.MovePlanToCompleted(filepath.Join(dir, dashed))
				require.NoError(t, err)
				assert.Equal(t, tc.movedOnly, movedOnly)
			})
		}
	})

	t.Run("finds an uncommitted archive that git has under another path", func(t *testing.T) {
		const feature, archived = "docs/plans/feature.md", "docs/plans/completed/feature.md"
		commit := []string{"git", "commit", "-am", "archive"}
		tests := []struct {
			name      string
			link      bool
			earlier   string
			entered   string
			steps     [][]string
			movedOnly bool
		}{
			{name: "completed is a link, only the deletion committed", link: true, earlier: "docs/done/old.md", entered: feature,
				steps: [][]string{{"mv", feature, archived}, commit}, movedOnly: true},
			{name: "completed is a link, committed", link: true, earlier: "docs/done/old.md", entered: feature,
				steps: [][]string{{"git", "mv", feature, "docs/done/feature.md"}, commit}},
			{name: "completed in another case, only the deletion committed", earlier: "docs/plans/Completed/old.md", entered: feature,
				steps: [][]string{{"mv", feature, archived}, commit}, movedOnly: true},
			{name: "completed in another case, committed", earlier: "docs/plans/Completed/old.md", entered: feature,
				steps: [][]string{{"mv", feature, archived}, {"git", "add", "docs"}, commit}},
			{name: "plan entered in another case, edited after the commit", earlier: "docs/plans/completed/old.md",
				entered: "Docs/plans/feature.md", movedOnly: true,
				steps: [][]string{{"git", "mv", feature, archived}, commit, {"write", archived, "- [x] step"}}},
			{name: "plan entered in another case, committed", earlier: "docs/plans/completed/old.md",
				entered: "Docs/plans/feature.md", steps: [][]string{{"git", "mv", feature, archived}, commit}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				dir := setupExternalTestRepo(t)
				svc, err := NewService(dir, noopServiceLogger())
				require.NoError(t, err)
				for _, file := range []string{feature, tc.earlier} {
					require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o750))
					require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte("# Plan"), 0o600))
				}
				if tc.link {
					if err = os.Symlink("../done", filepath.Join(dir, "docs", "plans", "completed")); err != nil {
						t.Skipf("symlinks not available: %v", err)
					}
				} else if _, err = os.Stat(filepath.Join(dir, "DOCS")); err != nil {
					t.Skip("filesystem is case-sensitive")
				}
				runGit(t, dir, "add", "docs")
				runGit(t, dir, "commit", "-m", "add plan")
				runSteps(t, dir, tc.steps)

				_, movedOnly, err := svc.MovePlanToCompleted(filepath.Join(dir, tc.entered))
				require.NoError(t, err)
				assert.Equal(t, tc.movedOnly, movedOnly)
			})
		}
	})
}

func TestService_EnsureHasCommits(t *testing.T) {
	t.Run("returns nil when repo has commits", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		promptCalled := false
		promptFn := func() bool {
			promptCalled = true
			return true
		}

		err = svc.EnsureHasCommits(promptFn)
		require.NoError(t, err)

		// prompt should not have been called
		assert.False(t, promptCalled)
	})

	t.Run("creates initial commit when user accepts", func(t *testing.T) {
		// create empty repo (no commits)
		dir := t.TempDir()
		runGit(t, dir, "init")
		runGit(t, dir, "config", "user.email", "test@test.com")
		runGit(t, dir, "config", "user.name", "test")
		runGit(t, dir, "config", "commit.gpgsign", "false")

		// create a file to commit
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test"), 0o600))

		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		promptCalled := false
		promptFn := func() bool {
			promptCalled = true
			return true
		}

		err = svc.EnsureHasCommits(promptFn)
		require.NoError(t, err)

		// prompt should have been called
		assert.True(t, promptCalled)

		// repo should now have commits
		hasCommits, err := svc.HasCommits()
		require.NoError(t, err)
		assert.True(t, hasCommits)
	})

	t.Run("creates initial commit with trailer when configured", func(t *testing.T) {
		dir := t.TempDir()
		runGit(t, dir, "init")
		runGit(t, dir, "config", "user.email", "test@test.com")
		runGit(t, dir, "config", "user.name", "test")
		runGit(t, dir, "config", "commit.gpgsign", "false")

		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test"), 0o600))

		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		svc.SetCommitTrailer("Co-authored-by: ralphex <noreply@ralphex.com>")

		err = svc.EnsureHasCommits(func() bool { return true })
		require.NoError(t, err)

		// verify trailer in commit message
		out := runGit(t, dir, "log", "-1", "--format=%B")
		assert.Contains(t, out, "Co-authored-by: ralphex <noreply@ralphex.com>")
	})

	t.Run("returns error when user declines", func(t *testing.T) {
		// create empty repo (no commits)
		dir := t.TempDir()
		runGit(t, dir, "init")
		runGit(t, dir, "config", "user.email", "test@test.com")
		runGit(t, dir, "config", "user.name", "test")
		runGit(t, dir, "config", "commit.gpgsign", "false")

		// create a file so we're not completely empty
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test"), 0o600))

		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		promptFn := func() bool { return false }

		err = svc.EnsureHasCommits(promptFn)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no commits")
	})

	t.Run("returns error when no files to commit", func(t *testing.T) {
		// create empty repo with no files
		dir := t.TempDir()
		runGit(t, dir, "init")
		runGit(t, dir, "config", "user.email", "test@test.com")
		runGit(t, dir, "config", "user.name", "test")
		runGit(t, dir, "config", "commit.gpgsign", "false")

		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		promptFn := func() bool { return true }

		err = svc.EnsureHasCommits(promptFn)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no files to commit")
	})
}

func TestService_EnsureLocalGitignore(t *testing.T) {
	t.Run("creates .ralphex/.gitignore", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		err = svc.EnsureLocalGitignore()
		require.NoError(t, err)
		assert.Len(t, log.logs, 1)
		assert.Contains(t, log.logs[0], ".ralphex/.gitignore")

		gitignorePath := filepath.Join(dir, ".ralphex", ".gitignore")
		content, err := os.ReadFile(gitignorePath) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, ".gitignore\nprogress/\nworktrees/\n", string(content))
	})

	t.Run("idempotent when content matches", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".ralphex"), 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, ".ralphex", ".gitignore"),
			[]byte(".gitignore\nprogress/\nworktrees/\n"), 0o600))

		err = svc.EnsureLocalGitignore()
		require.NoError(t, err)
		assert.Empty(t, log.logs, "should not log when content already matches")
	})

	t.Run("overwrites stale content", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".ralphex"), 0o750))
		require.NoError(t, os.WriteFile(
			filepath.Join(dir, ".ralphex", ".gitignore"),
			[]byte("old-content\n"), 0o600))

		err = svc.EnsureLocalGitignore()
		require.NoError(t, err)
		assert.Len(t, log.logs, 1)

		content, err := os.ReadFile(filepath.Join(dir, ".ralphex", ".gitignore")) //nolint:gosec // test file
		require.NoError(t, err)
		assert.Equal(t, ".gitignore\nprogress/\nworktrees/\n", string(content))
	})

	t.Run("creates .ralphex dir if missing", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		_, err = os.Stat(filepath.Join(dir, ".ralphex"))
		assert.True(t, os.IsNotExist(err))

		err = svc.EnsureLocalGitignore()
		require.NoError(t, err)

		info, err := os.Stat(filepath.Join(dir, ".ralphex"))
		require.NoError(t, err)
		assert.True(t, info.IsDir())
	})

	t.Run("does not modify root .gitignore", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		rootGitignore := filepath.Join(dir, ".gitignore")
		_, err = os.Stat(rootGitignore)
		rootExistedBefore := !os.IsNotExist(err)

		err = svc.EnsureLocalGitignore()
		require.NoError(t, err)

		if !rootExistedBefore {
			_, err = os.Stat(rootGitignore)
			assert.True(t, os.IsNotExist(err), "root .gitignore should not be created")
		}
	})
}

func TestService_GetDefaultBranch(t *testing.T) {
	t.Run("returns detected default branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		branch := svc.GetDefaultBranch()
		assert.Equal(t, "master", branch)
	})

	t.Run("returns main when main branch exists", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create main branch
		err = svc.CreateBranch("main")
		require.NoError(t, err)

		branch := svc.GetDefaultBranch()
		assert.Equal(t, "main", branch)
	})
}

func TestService_DiffStats(t *testing.T) {
	t.Run("returns zero stats when on same branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		stats, err := svc.DiffStats("master")
		require.NoError(t, err)
		assert.Equal(t, 0, stats.Files)
		assert.Equal(t, 0, stats.Additions)
		assert.Equal(t, 0, stats.Deletions)
	})

	t.Run("returns zero stats for nonexistent branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		stats, err := svc.DiffStats("nonexistent")
		require.NoError(t, err)
		assert.Equal(t, 0, stats.Files)
	})

	t.Run("returns stats for changes on feature branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create feature branch
		err = svc.CreateBranch("feature")
		require.NoError(t, err)

		// add a new file
		newFile := filepath.Join(dir, "feature.txt")
		require.NoError(t, os.WriteFile(newFile, []byte("line1\nline2\n"), 0o600))
		require.NoError(t, svc.repo.add("feature.txt"))
		require.NoError(t, svc.repo.commit("add feature file"))

		stats, err := svc.DiffStats("master")
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Files)
		assert.Equal(t, 2, stats.Additions)
		assert.Equal(t, 0, stats.Deletions)
	})

	t.Run("returns stats using commit hash as base ref", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// get initial commit hash to use as base ref
		baseHash := strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))

		// create feature branch with changes
		err = svc.CreateBranch("feature")
		require.NoError(t, err)

		newFile := filepath.Join(dir, "feature.txt")
		require.NoError(t, os.WriteFile(newFile, []byte("line1\nline2\nline3\n"), 0o600))
		require.NoError(t, svc.repo.add("feature.txt"))
		require.NoError(t, svc.repo.commit("add feature file"))

		// use commit hash instead of branch name
		stats, err := svc.DiffStats(baseHash)
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Files)
		assert.Equal(t, 3, stats.Additions)
		assert.Equal(t, 0, stats.Deletions)

		// also works with short hash (7 chars)
		shortHash := baseHash[:7]
		stats, err = svc.DiffStats(shortHash)
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Files)
		assert.Equal(t, 3, stats.Additions)
		assert.Equal(t, 0, stats.Deletions)
	})
}

func TestService_CreateWorktreeForPlan(t *testing.T) {
	t.Run("creates worktree with new branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "add-worktree.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "master", "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit, "untracked plan file should need commit")
		assert.Contains(t, wtPath, filepath.Join(".ralphex", "worktrees", "add-worktree"))

		// verify worktree exists and is on the correct branch
		wtSvc, err := NewService(wtPath, noopServiceLogger())
		require.NoError(t, err)
		branch, err := wtSvc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "add-worktree", branch)

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("creates worktree with existing branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create the branch first but stay on master
		require.NoError(t, svc.CreateBranch("existing-feature"))
		require.NoError(t, svc.repo.checkoutBranch("master"))

		// create plan file with matching name
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "existing-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		log := &mockLogger{}
		svc.log = log

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "master", "")
		require.NoError(t, err)
		assert.False(t, planNeedsCommit, "already-committed plan file should not need commit")

		// verify worktree uses existing branch
		wtSvc, err := NewService(wtPath, noopServiceLogger())
		require.NoError(t, err)
		branch, err := wtSvc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "existing-feature", branch)

		assert.Contains(t, log.logs[0], "existing branch")

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("fails when not on default branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// switch to feature branch
		require.NoError(t, svc.CreateBranch("feature"))

		planFile := filepath.Join(dir, "docs", "plans", "feature.md")
		_, _, err = svc.CreateWorktreeForPlan(planFile, "master", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires master branch")
	})

	t.Run("reports the operation, not an empty branch, when HEAD is detached mid-rebase", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		markerDir := strings.TrimSpace(runGit(t, dir, "rev-parse", "--git-path", "rebase-merge"))
		if !filepath.IsAbs(markerDir) {
			markerDir = filepath.Join(dir, markerDir)
		}
		require.NoError(t, os.MkdirAll(markerDir, 0o750))
		runGit(t, dir, "checkout", "--detach", "HEAD")

		planFile := filepath.Join(dir, "docs", "plans", "feature.md")
		_, _, err = svc.CreateWorktreeForPlan(planFile, "master", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "rebase in progress")
		assert.NotContains(t, err.Error(), `currently on ""`)
	})

	t.Run("fails with fallback error when empty default branch on feature", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// switch to feature branch
		require.NoError(t, svc.CreateBranch("feature"))

		planFile := filepath.Join(dir, "docs", "plans", "feature.md")
		_, _, err = svc.CreateWorktreeForPlan(planFile, "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires main/master branch")
	})

	t.Run("fails when not on develop default branch", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// switch to feature branch
		require.NoError(t, svc.CreateBranch("feature"))

		planFile := filepath.Join(dir, "docs", "plans", "feature.md")
		_, _, err = svc.CreateWorktreeForPlan(planFile, "develop", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires develop branch")
	})

	t.Run("succeeds from develop when develop is default", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// switch to develop branch
		require.NoError(t, svc.CreateBranch("develop"))

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "develop-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "develop", "")
		require.NoError(t, err)
		assert.Contains(t, wtPath, "develop-feature")
		assert.True(t, planNeedsCommit, "untracked plan file should need commit")

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("proceeds with unrelated uncommitted changes and warns", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		require.NoError(t, os.WriteFile(filepath.Join(dir, "other.txt"), []byte("other"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("changed"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "master", "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit, "untracked plan file should still need commit")

		warning := strings.Join(log.logs, "\n")
		assert.Contains(t, warning, "uncommitted files not copied into the worktree")
		assert.Contains(t, warning, "uncommitted selected plan is handled separately")
		assert.Contains(t, warning, "other.txt")
		assert.Contains(t, warning, "README.md")

		assert.NoFileExists(t, filepath.Join(wtPath, "other.txt"), "untracked file must not reach the worktree")
		wtReadme, err := os.ReadFile(filepath.Join(wtPath, "README.md")) //nolint:gosec // test fixture path
		require.NoError(t, err)
		assert.Equal(t, "# Test\n", string(wtReadme), "worktree must hold the committed README, not the edit")
		assert.FileExists(t, filepath.Join(dir, "other.txt"), "source untracked file must stay in place")
		sourceReadme, err := os.ReadFile(filepath.Join(dir, "README.md")) //nolint:gosec // test fixture path
		require.NoError(t, err)
		assert.Equal(t, "changed", string(sourceReadme), "source tracked edit must stay in place")

		assert.FileExists(t, filepath.Join(wtPath, "docs", "plans", "feature.md"))

		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("rejects resolved merge in source checkout", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		runGit(t, dir, "checkout", "-b", "side")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "side.txt"), []byte("side"), 0o600))
		runGit(t, dir, "add", "side.txt")
		runGit(t, dir, "commit", "-m", "side change")

		runGit(t, dir, "checkout", "master")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.txt"), []byte("main"), 0o600))
		runGit(t, dir, "add", "main.txt")
		runGit(t, dir, "commit", "-m", "main change")
		runGit(t, dir, "merge", "--no-commit", "side")

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "merge-guard.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		statusBefore := runGit(t, dir, "status", "--porcelain")

		_, _, err = svc.CreateWorktreeForPlan(planFile, "master", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "merge in progress")
		assert.Equal(t, statusBefore, runGit(t, dir, "status", "--porcelain"))
		assert.NoDirExists(t, filepath.Join(dir, ".ralphex", "worktrees", "merge-guard"))
	})

	t.Run("fails when worktree already exists", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "dup-worktree.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		// create first worktree
		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "master", "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit, "untracked plan file should need commit")

		// switch back to master for second attempt
		require.NoError(t, svc.repo.checkoutBranch("master"))

		// second attempt should fail
		_, _, err = svc.CreateWorktreeForPlan(planFile, "master", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "worktree already exists")

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("auto-commits plan file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create untracked plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "new-feature.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# New Feature"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "master", "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit, "untracked plan file should need commit")

		// verify plan file was copied into worktree
		wtPlanFile := filepath.Join(wtPath, "docs", "plans", "new-feature.md")
		_, statErr := os.Stat(wtPlanFile)
		assert.NoError(t, statErr, "plan file should exist in worktree")

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("does not commit plan on main", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// record HEAD before creating worktree
		headBefore, err := svc.repo.headHash()
		require.NoError(t, err)

		// create untracked plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "no-commit-on-main.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Regression Test"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "master", "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit)

		// main repo HEAD must not have advanced (plan is NOT committed on main)
		headAfter, err := svc.repo.headHash()
		require.NoError(t, err)
		assert.Equal(t, headBefore, headAfter, "HEAD on main must not change after CreateWorktreeForPlan")

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("fails when branch is checked out in another worktree", func(t *testing.T) {
		t.Setenv("LC_ALL", "C")
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create plan file and first worktree
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "branch-conflict.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "master", "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit, "untracked plan file should need commit")
		defer svc.RemoveWorktree(wtPath) //nolint:errcheck // cleanup

		// try to create second worktree at different path but same branch.
		// use AddWorktree directly to bypass dir-exists check.
		secondPath := filepath.Join(dir, ".ralphex", "worktrees", "branch-conflict-2")
		err = svc.repo.addWorktree(secondPath, "branch-conflict", false)
		require.Error(t, err)
		assert.Regexp(t, `'branch-conflict' is already (used by worktree|checked out) at`, err.Error())
	})

	t.Run("refuses an ignored plan that git does not track", func(t *testing.T) {
		tests := []struct{ name, ignore, archived string }{
			{name: "ignored directory", ignore: "docs/plans/\n"},
			{name: "ignored file pattern", ignore: "docs/plans/*.md\n"},
			{name: "older plan with the same name archived", ignore: "docs/plans/*.md\n", archived: "# Old plan\n"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				dir := setupExternalTestRepo(t)
				svc, err := NewService(dir, noopServiceLogger())
				require.NoError(t, err)

				completedDir := filepath.Join(dir, "docs", "plans", "completed")
				require.NoError(t, os.MkdirAll(completedDir, 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(tc.ignore), 0o600))
				if tc.archived != "" {
					require.NoError(t, os.WriteFile(filepath.Join(completedDir, "feature.md"), []byte(tc.archived), 0o600))
				}
				runGit(t, dir, "add", "-A")
				runGit(t, dir, "commit", "-m", "ignore plans")
				planFile := filepath.Join(dir, "docs", "plans", "feature.md")
				require.NoError(t, os.WriteFile(planFile, []byte("# New plan\n"), 0o600))

				_, _, err = svc.CreateWorktreeForPlan(planFile, "master", "")
				require.ErrorContains(t, err, "is ignored and not committed")
				assert.NoDirExists(t, filepath.Join(dir, ".ralphex", "worktrees", "feature"))
				assert.False(t, svc.repo.branchExists("feature"))
			})
		}
	})

	t.Run("accepts a committed plan in an ignored directory", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		planFile := filepath.Join(dir, "docs", "plans", "feature.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("docs/plans/\n"), 0o600))
		runGit(t, dir, "add", "-f", ".gitignore", "docs/plans/feature.md")
		runGit(t, dir, "commit", "-m", "add plan")

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "master", "")
		require.NoError(t, err)
		assert.False(t, planNeedsCommit)
		assert.FileExists(t, filepath.Join(wtPath, "docs", "plans", "feature.md"))
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("strips date prefix from branch name", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "2024-01-15-add-auth.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "master", "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit, "untracked plan file should need commit")
		assert.Contains(t, wtPath, "add-auth")

		// verify branch name
		wtSvc, err := NewService(wtPath, noopServiceLogger())
		require.NoError(t, err)
		branch, err := wtSvc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "add-auth", branch)

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})
}

func TestService_CreateWorktreeForPlan_existingBranch(t *testing.T) {
	const (
		unticked = "# Plan\n\n### Task 1: a\n- [ ] a\n\n### Task 2: b\n- [ ] b\n"
		ticked   = "# Plan\n\n### Task 1: a\n- [x] a\n\n### Task 2: b\n- [ ] b\n"
		edited   = "# Plan\n\n### Task 1: a\n- [ ] a\n\n### Task 2: c\n- [ ] c\n"
	)
	write := func(t *testing.T, path, content string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	tick := func(t *testing.T, wtPath, wtPlan string) {
		t.Helper()
		write(t, wtPlan, ticked)
		runGit(t, wtPath, "commit", "-am", "task 1")
	}
	start := func(t *testing.T, dir, planFile string) string {
		t.Helper()
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		wtPath, needsCommit, err := svc.CreateWorktreeForPlan(planFile, "master", "feature")
		require.NoError(t, err)
		if needsCommit {
			wtSvc, wtErr := NewService(wtPath, noopServiceLogger())
			require.NoError(t, wtErr)
			require.NoError(t, wtSvc.CommitPlanFile(planFile, svc.Root()))
		}
		return wtPath
	}

	tests := []struct {
		name, file, want string
		second           string
		wantFile         string
		firstRun         func(t *testing.T, wtPath, wtPlan string)
		between          func(t *testing.T, planFile string)
	}{
		{name: "finished tasks stay ticked", file: "docs/plans/f.md", want: ticked, firstRun: tick},
		{name: "plan name with brackets", file: "docs/plans/f[1].md", want: ticked,
			firstRun: func(t *testing.T, wtPath, wtPlan string) {
				tick(t, wtPath, wtPlan)
				write(t, filepath.Join(filepath.Dir(wtPlan), "f1.md"), edited)
				runGit(t, wtPath, "add", "-A")
				runGit(t, wtPath, "commit", "-m", "neighbor")
			}},
		{name: "no task committed", file: "docs/plans/f.md", want: unticked},
		{name: "plan renamed by the first run", file: "docs/plans/2026-05-12-f.md", want: ticked,
			wantFile: "docs/plans/20260512-f.md",
			firstRun: func(t *testing.T, wtPath, wtPlan string) {
				runGit(t, wtPath, "mv", wtPlan, filepath.Join(filepath.Dir(wtPlan), "20260512-f.md"))
				write(t, filepath.Join(filepath.Dir(wtPlan), "20260512-f.md"), ticked)
				runGit(t, wtPath, "commit", "-am", "task 1")
			}},
		{name: "newer add plan commit of a branch with a longer name", file: "docs/plans/f.md", want: ticked,
			firstRun: func(t *testing.T, wtPath, wtPlan string) {
				write(t, wtPlan, edited)
				runGit(t, wtPath, "commit", "-am", "add plan: feature-tokens")
				tick(t, wtPath, wtPlan)
			}},
		{name: "add plan only in the body of a newer commit", file: "docs/plans/f.md", want: ticked,
			firstRun: func(t *testing.T, wtPath, wtPlan string) {
				write(t, wtPlan, edited)
				runGit(t, wtPath, "commit", "-am", "reword task 2", "-m", "add plan: feature")
				tick(t, wtPath, wtPlan)
			}},
		{name: "commit hook adds text around the message", file: "docs/plans/f.md", want: ticked,
			firstRun: func(t *testing.T, wtPath, wtPlan string) {
				runGit(t, wtPath, "commit", "--amend", "-m", "ABC-1 add plan: feature [skip ci]")
				tick(t, wtPath, wtPlan)
			}},
		{name: "another plan ran on the same branch", file: "docs/plans/f[1].md", want: ticked,
			firstRun: func(t *testing.T, wtPath, wtPlan string) {
				tick(t, wtPath, wtPlan)
				write(t, filepath.Join(filepath.Dir(wtPlan), "f1.md"), edited)
				runGit(t, wtPath, "add", "-A")
				runGit(t, wtPath, "commit", "-m", "add plan: feature")
			}},
		{name: "merge of a branch with the same plan", file: "docs/plans/f.md", want: ticked,
			firstRun: func(t *testing.T, wtPath, wtPlan string) {
				tick(t, wtPath, wtPlan)
				runGit(t, wtPath, "checkout", "-b", "other", "HEAD~2")
				write(t, wtPlan, ticked)
				runGit(t, wtPath, "add", "-A")
				runGit(t, wtPath, "commit", "-m", "squashed")
				runGit(t, wtPath, "merge", "-m", "merge", "feature")
				runGit(t, wtPath, "checkout", "feature")
				runGit(t, wtPath, "merge", "other")
			}},
		{name: "edited plan is copied", file: "docs/plans/f.md", want: edited, firstRun: tick,
			between: func(t *testing.T, planFile string) { write(t, planFile, edited) }},
		{name: "ticked copy taken back from the branch", file: "docs/plans/f.md", want: ticked, firstRun: tick,
			between: func(t *testing.T, planFile string) { write(t, planFile, ticked) }},
		{name: "ticked copy taken back over a committed plan", file: "docs/plans/f.md", want: ticked, firstRun: tick,
			between: func(t *testing.T, planFile string) {
				runGit(t, filepath.Dir(planFile), "add", planFile)
				runGit(t, filepath.Dir(planFile), "commit", "-m", "plan")
				write(t, planFile, ticked)
			}},
		{name: "branch without an add plan commit gets the copy", file: "docs/plans/f.md", want: unticked,
			firstRun: func(t *testing.T, wtPath, wtPlan string) {
				write(t, wtPlan, ticked)
				runGit(t, wtPath, "commit", "-a", "--amend", "-m", "work")
			}},
		{name: "edit undone after another run is copied", file: "docs/plans/f.md", want: unticked,
			firstRun: func(t *testing.T, wtPath, wtPlan string) {
				write(t, wtPlan, edited)
				runGit(t, wtPath, "commit", "-am", "add plan: feature")
			}},
		{name: "untick after the branch was merged is copied", file: "docs/plans/f.md", want: unticked, firstRun: tick,
			between: func(t *testing.T, planFile string) {
				require.NoError(t, os.Remove(planFile))
				runGit(t, filepath.Dir(filepath.Dir(filepath.Dir(planFile))), "merge", "feature")
				write(t, planFile, unticked)
			}},
		{name: "plan merged and then removed is copied", file: "docs/plans/f.md", want: unticked, firstRun: tick,
			between: func(t *testing.T, planFile string) {
				require.NoError(t, os.Remove(planFile))
				root := filepath.Dir(filepath.Dir(filepath.Dir(planFile)))
				runGit(t, root, "merge", "feature")
				runGit(t, root, "rm", planFile)
				runGit(t, root, "commit", "-m", "remove plan")
				write(t, planFile, unticked)
			}},
		{name: "untick after a squash merge is copied", file: "docs/plans/f.md", want: unticked, firstRun: tick,
			between: func(t *testing.T, planFile string) {
				write(t, planFile, ticked)
				runGit(t, filepath.Dir(planFile), "add", planFile)
				runGit(t, filepath.Dir(planFile), "commit", "-m", "squashed")
				write(t, planFile, unticked)
			}},
		{name: "archived plan is copied", file: "docs/plans/f.md", want: unticked,
			firstRun: func(t *testing.T, wtPath, wtPlan string) {
				completed := filepath.Join(filepath.Dir(wtPlan), "completed")
				require.NoError(t, os.MkdirAll(completed, 0o750))
				runGit(t, wtPath, "mv", wtPlan, filepath.Join(completed, "f.md"))
				runGit(t, wtPath, "commit", "-m", "move completed plan: f.md")
			}},
		{name: "plan renamed by the user", file: "docs/plans/2026-05-12-f.md", want: ticked, firstRun: tick,
			second: "docs/plans/20260512-f.md", wantFile: "docs/plans/2026-05-12-f.md",
			between: func(t *testing.T, planFile string) {
				require.NoError(t, os.Rename(planFile, filepath.Join(filepath.Dir(planFile), "20260512-f.md")))
			}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupExternalTestRepo(t)
			planFile := filepath.Join(dir, filepath.FromSlash(tc.file))
			write(t, planFile, unticked)
			wtPath := start(t, dir, planFile)
			if tc.firstRun != nil {
				tc.firstRun(t, wtPath, filepath.Join(wtPath, filepath.FromSlash(tc.file)))
			}
			runGit(t, dir, "worktree", "remove", "--force", wtPath)
			if tc.between != nil {
				tc.between(t, planFile)
			}

			if tc.second != "" {
				planFile = filepath.Join(dir, filepath.FromSlash(tc.second))
			}
			wtPath = start(t, dir, planFile)
			if tc.wantFile == "" {
				tc.wantFile = tc.file
			}
			got, err := os.ReadFile(filepath.Join(wtPath, filepath.FromSlash(tc.wantFile))) //nolint:gosec // test path
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))
			entries, err := os.ReadDir(filepath.Join(wtPath, "docs", "plans"))
			require.NoError(t, err)
			for _, entry := range entries {
				if !entry.IsDir() && entry.Name() != "f1.md" {
					assert.Equal(t, filepath.Base(tc.wantFile), entry.Name(), "a second copy of the plan")
				}
			}
		})
	}

	t.Run("line endings are not an edit", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		planFile := filepath.Join(dir, "docs", "plans", "f.md")
		runGit(t, dir, "config", "core.autocrlf", "true")
		write(t, planFile, strings.ReplaceAll(unticked, "\n", "\r\n"))
		wtPath := start(t, dir, planFile)
		tick(t, wtPath, filepath.Join(wtPath, "docs", "plans", "f.md"))
		runGit(t, dir, "worktree", "remove", "--force", wtPath)

		got, err := os.ReadFile(filepath.Join(start(t, dir, planFile), "docs", "plans", "f.md"))
		require.NoError(t, err)
		assert.Contains(t, string(got), "- [x] a")
	})

	t.Run("failed check stops before the worktree", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("needs a shell script in place of git")
		}
		for _, call := range []string{"ls-tree refs/heads/*", "cat-file *", "rev-list *", "ls-tree [0-9a-f]*", "ls-tree HEAD *"} {
			t.Run(call, func(t *testing.T) {
				dir := setupExternalTestRepo(t)
				planFile := filepath.Join(dir, "docs", "plans", "f.md")
				write(t, planFile, unticked)
				wtPath := start(t, dir, planFile)
				tick(t, wtPath, filepath.Join(wtPath, "docs", "plans", "f.md"))
				runGit(t, dir, "worktree", "remove", "--force", wtPath)

				vcs := filepath.Join(t.TempDir(), "git.sh")
				pattern := strings.ReplaceAll(call, " ", "\\ ")
				script := "#!/bin/sh\ncase \"$*\" in\n" + pattern + ") echo broken >&2; exit 1;;\nesac\nexec git \"$@\"\n"
				require.NoError(t, os.WriteFile(vcs, []byte(script), 0o700)) //nolint:gosec // the test runs it
				svc, err := NewService(dir, noopServiceLogger(), vcs)
				require.NoError(t, err)
				_, _, err = svc.CreateWorktreeForPlan(planFile, "master", "feature")
				require.ErrorContains(t, err, "compare plan with branch")
				require.ErrorContains(t, err, "broken")
				assert.NoDirExists(t, wtPath)
			})
		}
	})
}

func TestService_archivedPlanOnBranch(t *testing.T) {
	const (
		file     = "docs/plans/f.md"
		archived = "docs/plans/completed/f.md"
		dashed   = "docs/plans/2026-05-12-f.md"
		compact  = "docs/plans/20260512-f.md"
		oldPlan  = "# Old\n\n### Task 1: a\n- [ ] a\n"
		newPlan  = "# New\n\n### Task 1: b\n- [ ] b\n"
		refused  = "branch \"feature\" has this plan only in completed/"
	)
	commit := func(t *testing.T, dir, name, content string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		runGit(t, dir, "add", "-A")
		runGit(t, dir, "commit", "-m", "write "+name)
	}
	finished := func(t *testing.T, dir, content string) {
		t.Helper()
		commit(t, dir, file, content)
		runGit(t, dir, "checkout", "-b", "feature")
		commit(t, dir, file, strings.ReplaceAll(content, "[ ]", "[x]"))
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans", "completed"), 0o750))
		runGit(t, dir, "mv", file, archived)
		runGit(t, dir, "commit", "-m", "archive")
		runGit(t, dir, "checkout", "master")
	}
	onFeature := func(t *testing.T, dir string, names ...string) {
		t.Helper()
		runGit(t, dir, "checkout", "-b", "feature")
		for _, name := range names {
			commit(t, dir, name, oldPlan)
		}
		runGit(t, dir, "checkout", "master")
	}

	tests := []struct {
		name, file string
		refused    bool
		setup      func(t *testing.T, dir string)
	}{
		{name: "older plan archived", file: file, refused: true, setup: func(t *testing.T, dir string) {
			onFeature(t, dir, archived)
			commit(t, dir, file, newPlan)
		}},
		{name: "same plan archived", file: file, refused: true, setup: func(t *testing.T, dir string) {
			finished(t, dir, newPlan)
		}},
		{name: "same plan committed again after a squash merge", file: file, refused: true, setup: func(t *testing.T, dir string) {
			finished(t, dir, newPlan)
			runGit(t, dir, "merge", "--squash", "feature")
			runGit(t, dir, "commit", "-m", "squashed")
			commit(t, dir, file, newPlan)
		}},
		{name: "archived under the other date form", file: dashed, refused: true, setup: func(t *testing.T, dir string) {
			onFeature(t, dir, "docs/plans/completed/20260512-f.md")
			commit(t, dir, dashed, newPlan)
		}},
		{name: "live", file: file, setup: func(t *testing.T, dir string) {
			commit(t, dir, file, newPlan)
			runGit(t, dir, "branch", "feature")
		}},
		{name: "live next to an archived one", file: file, setup: func(t *testing.T, dir string) {
			commit(t, dir, archived, oldPlan)
			commit(t, dir, file, newPlan)
			runGit(t, dir, "branch", "feature")
		}},
		{name: "live under the other date form next to an archived one", file: dashed, setup: func(t *testing.T, dir string) {
			onFeature(t, dir, "docs/plans/completed/2026-05-12-f.md", compact)
			commit(t, dir, dashed, newPlan)
		}},
		{name: "new branch next to an archived plan", file: file, setup: func(t *testing.T, dir string) {
			commit(t, dir, archived, oldPlan)
			commit(t, dir, file, newPlan)
		}},
		{name: "uncommitted plan next to an archived one", file: file, setup: func(t *testing.T, dir string) {
			onFeature(t, dir, archived)
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "docs", "plans"), 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(dir, filepath.FromSlash(file)), []byte(newPlan), 0o600))
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("worktree", func(t *testing.T) {
				dir := setupExternalTestRepo(t)
				tc.setup(t, dir)
				svc, err := NewService(dir, noopServiceLogger())
				require.NoError(t, err)
				wtPath, _, err := svc.CreateWorktreeForPlan(filepath.Join(dir, filepath.FromSlash(tc.file)), "master", "feature")
				if tc.refused {
					require.ErrorContains(t, err, refused)
					assert.NoDirExists(t, filepath.Join(dir, ".ralphex", "worktrees", "feature"))
					assert.NotContains(t, runGit(t, dir, "worktree", "list"), "[feature]")
					return
				}
				require.NoError(t, err)
				assert.DirExists(t, wtPath)
			})

			t.Run("in place", func(t *testing.T) {
				dir := setupExternalTestRepo(t)
				tc.setup(t, dir)
				svc, err := NewService(dir, noopServiceLogger())
				require.NoError(t, err)
				err = svc.CreateBranchForPlan(filepath.Join(dir, filepath.FromSlash(tc.file)), "master", "feature")
				if tc.refused {
					require.ErrorContains(t, err, refused)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, "feature\n", runGit(t, dir, "branch", "--show-current"))
			})
		})
	}

	t.Run("worktree, edited plan with its directory typed in another case", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		finished(t, dir, newPlan)
		typed := filepath.Join(dir, "Docs", "Plans", "f.md")
		if _, err := os.Stat(typed); err != nil {
			t.Skip("needs a case-insensitive filesystem")
		}
		require.NoError(t, os.WriteFile(typed, []byte(newPlan+"- [ ] added\n"), 0o600))
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		_, _, err = svc.CreateWorktreeForPlan(typed, "master", "feature")
		require.ErrorContains(t, err, refused)
	})

	t.Run("worktree, link to a plan that git does not have", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("needs a symlink")
		}
		dir := setupExternalTestRepo(t)
		commit(t, dir, "specs/completed/f.md", oldPlan)
		commit(t, dir, ".gitignore", "specs/\n")
		runGit(t, dir, "branch", "feature")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "specs", "f.md"), []byte(newPlan), 0o600))
		planFile := filepath.Join(dir, "docs", "plans", "f.md")
		require.NoError(t, os.MkdirAll(filepath.Dir(planFile), 0o750))
		require.NoError(t, os.Symlink("../../specs/f.md", planFile))
		runGit(t, dir, "add", "-A")
		runGit(t, dir, "commit", "-m", "link")
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		_, _, err = svc.CreateWorktreeForPlan(planFile, "master", "feature")
		require.ErrorContains(t, err, refused)
	})
}

func TestService_CommitPlanFile(t *testing.T) {
	t.Run("fails when there is nothing to commit", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		planFile := filepath.Join(dir, "plan.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		runGit(t, dir, "add", "plan.md")
		runGit(t, dir, "commit", "-m", "plan")
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		require.ErrorContains(t, svc.CommitPlanFile(planFile, svc.Root()), "commit plan file")
	})

	t.Run("commits plan file in worktree", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create plan file
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "commit-test.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Commit Test Plan"), 0o600))

		// create worktree (plan is copied in)
		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "master", "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit)

		// open worktree git service and commit plan (pass main repo root for path resolution)
		wtSvc, err := NewService(wtPath, log)
		require.NoError(t, err)
		err = wtSvc.CommitPlanFile(planFile, svc.Root())
		require.NoError(t, err)

		// verify plan was committed on the feature branch, not on main
		wtBranch, err := wtSvc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "commit-test", wtBranch)

		// main repo should still be clean (plan not committed there)
		mainHasChanges, err := svc.repo.fileHasChanges(planFile)
		require.NoError(t, err)
		assert.True(t, mainHasChanges, "plan file should still be uncommitted in main repo")

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("commits plan file with case-mismatched path", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create plan file with specific case on master
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "Case-Test.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Case Test Plan"), 0o600))

		// create worktree from master (plan is copied in with original case)
		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "master", "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit)

		// open worktree git service and commit plan with lowercase path (different case)
		wtSvc, err := NewService(wtPath, log)
		require.NoError(t, err)
		lowercasePlan := filepath.Join(plansDir, "case-test.md")
		err = wtSvc.CommitPlanFile(lowercasePlan, svc.Root())
		require.NoError(t, err, "commit should succeed despite case mismatch")

		// verify commit succeeded on the feature branch (branch name derived from original-case plan file)
		wtBranch, err := wtSvc.CurrentBranch()
		require.NoError(t, err)
		assert.Equal(t, "Case-Test", wtBranch)

		// cleanup
		require.NoError(t, svc.RemoveWorktree(wtPath))
	})

	t.Run("branch override used instead of plan filename", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, &mockLogger{})
		require.NoError(t, err)

		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "2026-04-30-some-long-generated-name.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		wtPath, _, err := svc.CreateWorktreeForPlan(planFile, "master", "my-custom-branch")
		require.NoError(t, err)
		defer svc.RemoveWorktree(wtPath) //nolint:errcheck // test cleanup, error irrelevant

		// worktree path should use the override, not the plan filename
		assert.Contains(t, wtPath, "my-custom-branch")
		assert.True(t, svc.repo.branchExists("my-custom-branch"))
		assert.False(t, svc.repo.branchExists("some-long-generated-name"))
	})
}

func TestService_RemoveWorktree(t *testing.T) {
	t.Run("removes existing worktree", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		// create plan and worktree
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "rm-test.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "master", "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit)

		log.logs = nil // reset logs
		err = svc.RemoveWorktree(wtPath)
		require.NoError(t, err)

		// verify worktree removed
		_, err = os.Stat(wtPath)
		assert.True(t, os.IsNotExist(err))
		assert.Contains(t, log.logs[0], "removed worktree")
	})

	t.Run("no-op when path does not exist", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		log := &mockLogger{}
		svc, err := NewService(dir, log)
		require.NoError(t, err)

		err = svc.RemoveWorktree("/nonexistent/path")
		require.NoError(t, err)
		assert.Empty(t, log.logs) // nothing should be logged
	})

	t.Run("preserves branch after removal", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)

		// create worktree
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "preserve-branch.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		wtPath, planNeedsCommit, err := svc.CreateWorktreeForPlan(planFile, "master", "")
		require.NoError(t, err)
		assert.True(t, planNeedsCommit)

		// remove worktree
		err = svc.RemoveWorktree(wtPath)
		require.NoError(t, err)

		// branch should still exist
		assert.True(t, svc.repo.branchExists("preserve-branch"))
	})
}

func TestService_FileHasChanges(t *testing.T) {
	t.Run("returns true for dirty file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, &mockLogger{})
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("data"), 0o600))
		changed, err := svc.FileHasChanges("dirty.txt")
		require.NoError(t, err)
		assert.True(t, changed)
	})

	t.Run("returns false for clean file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, &mockLogger{})
		require.NoError(t, err)

		// README.md was committed in setupExternalTestRepo
		changed, err := svc.FileHasChanges("README.md")
		require.NoError(t, err)
		assert.False(t, changed)
	})

	t.Run("returns false for nonexistent file", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, &mockLogger{})
		require.NoError(t, err)

		changed, err := svc.FileHasChanges("nonexistent.txt")
		require.NoError(t, err)
		assert.False(t, changed)
	})
}

func TestService_formatDirtyFiles(t *testing.T) {
	svc := &Service{}

	t.Run("single file", func(t *testing.T) {
		result := svc.formatDirtyFiles([]string{"file.txt"})
		assert.Equal(t, "  file.txt", result)
	})

	t.Run("few files", func(t *testing.T) {
		result := svc.formatDirtyFiles([]string{"a.txt", "b.txt", "c.txt"})
		assert.Equal(t, "  a.txt\n  b.txt\n  c.txt", result)
	})

	t.Run("exactly 10 files", func(t *testing.T) {
		files := make([]string, 10)
		for i := range files {
			files[i] = fmt.Sprintf("file%d.txt", i)
		}
		result := svc.formatDirtyFiles(files)
		assert.NotContains(t, result, "more")
		assert.Contains(t, result, "file9.txt")
	})

	t.Run("11 files truncates with and-more suffix", func(t *testing.T) {
		files := make([]string, 11)
		for i := range files {
			files[i] = fmt.Sprintf("file%d.txt", i)
		}
		result := svc.formatDirtyFiles(files)
		assert.Contains(t, result, "file9.txt")
		assert.NotContains(t, result, "file10.txt")
		assert.Contains(t, result, "... and 1 more")
	})

	t.Run("15 files shows 10 plus count", func(t *testing.T) {
		files := make([]string, 15)
		for i := range files {
			files[i] = fmt.Sprintf("file%d.txt", i)
		}
		result := svc.formatDirtyFiles(files)
		assert.Contains(t, result, "... and 5 more")
	})

	t.Run("empty input", func(t *testing.T) {
		assert.Empty(t, svc.formatDirtyFiles(nil))
		assert.Empty(t, svc.formatDirtyFiles([]string{}))
	})
}

func TestService_SetCommitTrailer(t *testing.T) {
	t.Run("stores trailer value", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		svc.SetCommitTrailer("Co-authored-by: test <test@example.com>")
		assert.Equal(t, "Co-authored-by: test <test@example.com>", svc.trailer)
	})

	t.Run("clears trailer with empty string", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		svc.SetCommitTrailer("something")
		svc.SetCommitTrailer("")
		assert.Empty(t, svc.trailer)
	})
}

func TestService_appendTrailer(t *testing.T) {
	svc := &Service{}

	t.Run("returns message unchanged when trailer is empty", func(t *testing.T) {
		assert.Equal(t, "some commit msg", svc.appendTrailer("some commit msg"))
	})

	t.Run("appends trailer with blank line", func(t *testing.T) {
		svc.trailer = "Co-authored-by: bot <bot@example.com>"
		result := svc.appendTrailer("feat: add feature")
		assert.Equal(t, "feat: add feature\n\nCo-authored-by: bot <bot@example.com>", result)
	})

	t.Run("appends trailer to multi-line message", func(t *testing.T) {
		svc.trailer = "Signed-off-by: user"
		result := svc.appendTrailer("fix: bug\n\ndetailed description")
		assert.Equal(t, "fix: bug\n\ndetailed description\n\nSigned-off-by: user", result)
	})
}

func TestService_CommitWithTrailer(t *testing.T) {
	t.Run("trailer appears in commit log", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		svc.SetCommitTrailer("Co-authored-by: ralphex <noreply@ralphex.com>")

		// create plan file and switch to feature branch (mirrors real worktree flow)
		plansDir := filepath.Join(svc.Root(), "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "trailer-test.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.CreateBranch("trailer-test"))

		err = svc.CommitPlanFile(planFile, svc.Root())
		require.NoError(t, err)

		// verify trailer in commit message; branch name comes from current branch
		out := runGit(t, svc.Root(), "log", "-1", "--format=%B")
		assert.Contains(t, out, "add plan: trailer-test")
		assert.Contains(t, out, "Co-authored-by: ralphex <noreply@ralphex.com>")
	})

	t.Run("no trailer when not configured", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		// no SetCommitTrailer call

		plansDir := filepath.Join(svc.Root(), "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "no-trailer.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.CreateBranch("no-trailer"))

		err = svc.CommitPlanFile(planFile, svc.Root())
		require.NoError(t, err)

		out := runGit(t, svc.Root(), "log", "-1", "--format=%B")
		assert.Contains(t, out, "add plan: no-trailer")
		assert.NotContains(t, out, "Co-authored-by")
	})

	t.Run("trailer in CreateBranchForPlan", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		svc.SetCommitTrailer("Co-authored-by: ralphex <noreply@ralphex.com>")

		// create an untracked plan file so CreateBranchForPlan auto-commits it
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "branch-trailer.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))

		err = svc.CreateBranchForPlan(planFile, "master", "")
		require.NoError(t, err)

		out := runGit(t, dir, "log", "-1", "--format=%B")
		assert.Contains(t, out, "add plan: branch-trailer")
		assert.Contains(t, out, "Co-authored-by: ralphex <noreply@ralphex.com>")
	})

	t.Run("trailer in MovePlanToCompleted", func(t *testing.T) {
		dir := setupExternalTestRepo(t)
		svc, err := NewService(dir, noopServiceLogger())
		require.NoError(t, err)
		svc.SetCommitTrailer("Signed-off-by: test")

		// create and commit a plan file first
		plansDir := filepath.Join(dir, "docs", "plans")
		require.NoError(t, os.MkdirAll(plansDir, 0o750))
		planFile := filepath.Join(plansDir, "move-trailer.md")
		require.NoError(t, os.WriteFile(planFile, []byte("# Plan"), 0o600))
		require.NoError(t, svc.repo.add(planFile))
		require.NoError(t, svc.repo.commit("add plan"))

		_, _, err = svc.MovePlanToCompleted(planFile)
		require.NoError(t, err)

		out := runGit(t, dir, "log", "-1", "--format=%B")
		assert.Contains(t, out, "move completed plan: move-trailer.md")
		assert.Contains(t, out, "Signed-off-by: test")
	})
}

func TestService_resolveFilesystemCase(t *testing.T) {
	dir := setupExternalTestRepo(t)
	svc, err := NewService(dir, noopServiceLogger())
	require.NoError(t, err)

	tests := []struct {
		name     string
		setup    func(t *testing.T, dir string) string // returns input path
		wantBase string                                // expected basename in result
	}{
		{name: "returns actual case when basename differs", setup: func(t *testing.T, dir string) string {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "Foo-Bar.md"), []byte("x"), 0o600))
			return filepath.Join(dir, "foo-bar.md") // different case
		}, wantBase: "Foo-Bar.md"},
		{name: "returns original path when no match", setup: func(_ *testing.T, dir string) string {
			return filepath.Join(dir, "nonexistent.md")
		}, wantBase: "nonexistent.md"},
		{name: "returns original path when file matches exactly", setup: func(t *testing.T, dir string) string {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "exact.md"), []byte("x"), 0o600))
			return filepath.Join(dir, "exact.md")
		}, wantBase: "exact.md"},
		{name: "returns original path when directory unreadable", setup: func(_ *testing.T, _ string) string {
			return "/nonexistent-dir-abc123/file.md"
		}, wantBase: "file.md"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			input := tt.setup(t, tmpDir)
			got := svc.resolveFilesystemCase(input)
			assert.Equal(t, tt.wantBase, filepath.Base(got))
		})
	}
}
