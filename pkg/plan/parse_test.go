package plan_test

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/umputun/ralphex/pkg/plan"
)

func TestParsePlan(t *testing.T) {
	t.Run("reads past a line longer than the default scanner buffer", func(t *testing.T) {
		image := "![mockup](data:image/png;base64," + strings.Repeat("A", 2*bufio.MaxScanTokenSize) + ")"
		content := "# Plan\n\n### Task 1: Build the page\n\n" + image + "\n\n- [x] Match the mockup\n\n" +
			"### Task 2: Ship it\n\n- [ ] Deploy\n"

		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 2)
		assert.Equal(t, []plan.Checkbox{{Text: "Match the mockup", Checked: true}}, p.Tasks[0].Checkboxes)
		assert.Equal(t, []plan.Checkbox{{Text: "Deploy"}}, p.Tasks[1].Checkboxes)
	})

	t.Run("parses plan with title and tasks", func(t *testing.T) {
		content := `# My Test Plan

Some description here.

### Task 1: First Task

- [ ] Do something
- [x] Already done
- [ ] Another item

### Task 2: Second Task

- [ ] Task 2 item 1
- [ ] Task 2 item 2
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		assert.Equal(t, "My Test Plan", p.Title)
		require.Len(t, p.Tasks, 2)

		// task 1
		assert.Equal(t, 1, p.Tasks[0].Number)
		assert.Equal(t, "First Task", p.Tasks[0].Title)
		assert.Equal(t, plan.TaskStatusActive, p.Tasks[0].Status) // has mix of checked/unchecked
		require.Len(t, p.Tasks[0].Checkboxes, 3)
		assert.False(t, p.Tasks[0].Checkboxes[0].Checked)
		assert.True(t, p.Tasks[0].Checkboxes[1].Checked)
		assert.False(t, p.Tasks[0].Checkboxes[2].Checked)

		// task 2
		assert.Equal(t, 2, p.Tasks[1].Number)
		assert.Equal(t, "Second Task", p.Tasks[1].Title)
		assert.Equal(t, plan.TaskStatusPending, p.Tasks[1].Status) // all unchecked
	})

	t.Run("parses iteration headers as tasks", func(t *testing.T) {
		content := `# Plan

### Iteration 1: First Iteration

- [ ] Item 1

### Iteration 2: Second Iteration

- [x] Item 2
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 2)
		assert.Equal(t, 1, p.Tasks[0].Number)
		assert.Equal(t, "First Iteration", p.Tasks[0].Title)
		assert.Equal(t, plan.TaskStatusPending, p.Tasks[0].Status)

		assert.Equal(t, 2, p.Tasks[1].Number)
		assert.Equal(t, "Second Iteration", p.Tasks[1].Title)
		assert.Equal(t, plan.TaskStatusDone, p.Tasks[1].Status)
	})

	t.Run("parses completed tasks", func(t *testing.T) {
		content := `# Plan

### Task 1: Complete Task

- [x] Item 1
- [x] Item 2
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		assert.Equal(t, plan.TaskStatusDone, p.Tasks[0].Status)
	})

	t.Run("parses task with no checkboxes", func(t *testing.T) {
		content := `# Plan

### Task 1: Empty Task

Just some text, no checkboxes.

### Task 2: Has Items

- [ ] One item
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 2)
		assert.Equal(t, plan.TaskStatusPending, p.Tasks[0].Status)
		assert.Empty(t, p.Tasks[0].Checkboxes)
	})

	t.Run("handles uppercase X in checkbox", func(t *testing.T) {
		content := `# Plan

### Task 1: Test

- [X] Uppercase checked
- [x] Lowercase checked
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks[0].Checkboxes, 2)
		assert.True(t, p.Tasks[0].Checkboxes[0].Checked)
		assert.True(t, p.Tasks[0].Checkboxes[1].Checked)
	})

	t.Run("handles plan without title", func(t *testing.T) {
		content := `### Task 1: No Title Plan

- [ ] Item
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		assert.Empty(t, p.Title)
		require.Len(t, p.Tasks, 1)
	})

	t.Run("handles empty content", func(t *testing.T) {
		p, err := plan.ParsePlan("")
		require.NoError(t, err)

		assert.Empty(t, p.Title)
		assert.Empty(t, p.Tasks)
	})

	t.Run("ignores checkboxes outside tasks", func(t *testing.T) {
		content := `# Plan

- [ ] This is outside any task

### Task 1: First

- [ ] Inside task
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		require.Len(t, p.Tasks[0].Checkboxes, 1)
		assert.Equal(t, "Inside task", p.Tasks[0].Checkboxes[0].Text)
	})

	t.Run("ignores checkboxes in Success criteria after Task sections", func(t *testing.T) {
		content := `# Plan

### Task 1: First

- [x] done

## Success criteria

- [ ] Manual: run e2e test
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		assert.Equal(t, plan.TaskStatusDone, p.Tasks[0].Status)
		require.Len(t, p.Tasks[0].Checkboxes, 1)
		assert.Equal(t, "done", p.Tasks[0].Checkboxes[0].Text)
	})

	t.Run("closes task on # Overview when title already set", func(t *testing.T) {
		content := `# Plan

### Task 1: First

- [x] done

# Overview

- [ ] Manual: verify
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		assert.Equal(t, plan.TaskStatusDone, p.Tasks[0].Status)
		require.Len(t, p.Tasks[0].Checkboxes, 1)
		assert.Equal(t, "done", p.Tasks[0].Checkboxes[0].Text)
	})

	t.Run("does not close task on hash-prefixed text", func(t *testing.T) {
		for _, line := range []string{"#123 tracks this change.", "##builds has the build logs."} {
			t.Run(line, func(t *testing.T) {
				content := "# Plan\n\n### Task 1: First\n\n- [x] done\n\n" + line + "\n\n- [ ] follow-up\n"
				p, err := plan.ParsePlan(content)
				require.NoError(t, err)
				require.Len(t, p.Tasks, 1)
				assert.Equal(t, plan.TaskStatusActive, p.Tasks[0].Status)
				assert.Contains(t, p.Tasks[0].Checkboxes, plan.Checkbox{Text: "follow-up"})
			})
		}
	})

	t.Run("does not close task on #### subsection under task", func(t *testing.T) {
		content := `# Plan

### Task 1: First

- [ ] main item

#### Subsection

- [ ] sub item
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		require.Len(t, p.Tasks[0].Checkboxes, 2)
		assert.Equal(t, "main item", p.Tasks[0].Checkboxes[0].Text)
		assert.Equal(t, "sub item", p.Tasks[0].Checkboxes[1].Text)
	})

	t.Run("parses non-integer task headers", func(t *testing.T) {
		content := `# Plan with inserted tasks

### Task 1: First Task

- [x] Done

### Task 2: Second Task

- [x] Done

### Task 2.5: Inserted Task

- [ ] New item

### Task 3: Third Task

- [ ] Item
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 4)

		assert.Equal(t, 1, p.Tasks[0].Number)
		assert.Equal(t, "First Task", p.Tasks[0].Title)

		assert.Equal(t, 2, p.Tasks[1].Number)
		assert.Equal(t, "Second Task", p.Tasks[1].Title)

		assert.Equal(t, 0, p.Tasks[2].Number) // non-integer gets Number=0
		assert.Equal(t, "Inserted Task", p.Tasks[2].Title)
		assert.Equal(t, plan.TaskStatusPending, p.Tasks[2].Status)

		assert.Equal(t, 3, p.Tasks[3].Number)
		assert.Equal(t, "Third Task", p.Tasks[3].Title)
	})

	t.Run("parses alphanumeric task headers", func(t *testing.T) {
		content := `# Plan

### Task 2a: Alpha Task

- [ ] Item
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		assert.Equal(t, 0, p.Tasks[0].Number) // non-integer gets Number=0
		assert.Equal(t, "Alpha Task", p.Tasks[0].Title)
	})

	t.Run("backward compat with integer task headers", func(t *testing.T) {
		content := `# Plan

### Task 1: First
- [ ] A

### Task 2: Second
- [x] B

### Task 3: Third
- [ ] C
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 3)
		assert.Equal(t, 1, p.Tasks[0].Number)
		assert.Equal(t, 2, p.Tasks[1].Number)
		assert.Equal(t, 3, p.Tasks[2].Number)
	})

	t.Run("parses indented checkboxes as sub-items", func(t *testing.T) {
		content := `# Plan

### Task 1: Add tests

- [ ] Add comprehensive tests
  - [ ] Unit tests for handler
  - [ ] Integration tests
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		require.Len(t, p.Tasks[0].Checkboxes, 3)
		assert.Equal(t, "Add comprehensive tests", p.Tasks[0].Checkboxes[0].Text)
		assert.Equal(t, "Unit tests for handler", p.Tasks[0].Checkboxes[1].Text)
		assert.Equal(t, "Integration tests", p.Tasks[0].Checkboxes[2].Text)
	})

	t.Run("HasUncompletedCheckbox counts checkboxes whose text holds brackets", func(t *testing.T) {
		tests := []struct{ name, text string }{
			{name: "format example", text: "use this format for [ ] unchecked items"},
			{name: "checked marker example", text: "use [x] in examples"},
			{name: "backticked marker", text: "update this plan file: mark all tasks `[x]`"},
			{name: "index expression", text: "bounds-check s[x] before the copy"},
			{name: "empty brackets", text: "convert []string to []T in the callers"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				p, err := plan.ParsePlan("# Plan\n\n### Task 1: Work\n\n- [x] done\n- [ ] " + tt.text + "\n")
				require.NoError(t, err)
				require.Len(t, p.Tasks, 1)
				require.Len(t, p.Tasks[0].Checkboxes, 2)
				assert.True(t, p.Tasks[0].HasUncompletedCheckbox())
			})
		}
	})

	t.Run("HasUncompletedCheckbox returns true when a box is unchecked", func(t *testing.T) {
		content := `# Plan

### Task 1: Mixed

- [ ] Create HashPassword
- [ ] use [ ] for format example
`
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		assert.True(t, p.Tasks[0].HasUncompletedCheckbox())
	})

	t.Run("ignores checkboxes inside backtick fenced code blocks", func(t *testing.T) {
		content := "# Plan\n\n" +
			"### Task 1: Generate PR body\n\n" +
			"3. Generate PR summary file:\n\n" +
			"   ```markdown\n" +
			"   ## Test plan\n" +
			"   - [ ] /team/X shows coaches if present\n" +
			"   - [ ] /control/od leading-zero same width\n" +
			"   ```\n\n" +
			"- [x] Validation green\n" +
			"- [x] PR body file generated\n"

		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		require.Len(t, p.Tasks[0].Checkboxes, 2, "checkboxes inside fenced code block must be ignored")
		assert.Equal(t, "Validation green", p.Tasks[0].Checkboxes[0].Text)
		assert.Equal(t, "PR body file generated", p.Tasks[0].Checkboxes[1].Text)
		assert.Equal(t, plan.TaskStatusDone, p.Tasks[0].Status)
		assert.False(t, p.Tasks[0].HasUncompletedCheckbox())
	})

	t.Run("ignores checkboxes inside tilde fenced code blocks", func(t *testing.T) {
		content := "# Plan\n\n" +
			"### Task 1: Example\n\n" +
			"~~~markdown\n" +
			"- [ ] example item inside tilde fence\n" +
			"~~~\n\n" +
			"- [x] real done item\n"

		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		require.Len(t, p.Tasks[0].Checkboxes, 1)
		assert.Equal(t, "real done item", p.Tasks[0].Checkboxes[0].Text)
	})

	t.Run("handles multiple fenced blocks within a task", func(t *testing.T) {
		content := "# Plan\n\n" +
			"### Task 1: Multi-fence\n\n" +
			"```\n" +
			"- [ ] first fenced item\n" +
			"```\n\n" +
			"- [x] real item one\n\n" +
			"```bash\n" +
			"- [ ] second fenced item\n" +
			"```\n\n" +
			"- [ ] real unchecked item\n"

		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		require.Len(t, p.Tasks[0].Checkboxes, 2)
		assert.Equal(t, "real item one", p.Tasks[0].Checkboxes[0].Text)
		assert.Equal(t, "real unchecked item", p.Tasks[0].Checkboxes[1].Text)
		assert.True(t, p.Tasks[0].HasUncompletedCheckbox())
	})

	t.Run("treats unclosed fence as code until end of file", func(t *testing.T) {
		content := "# Plan\n\n" +
			"### Task 1: Unclosed\n\n" +
			"- [x] real done\n\n" +
			"```\n" +
			"- [ ] should be ignored\n" +
			"- [ ] also ignored, no closing fence\n"

		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		require.Len(t, p.Tasks[0].Checkboxes, 1)
		assert.Equal(t, "real done", p.Tasks[0].Checkboxes[0].Text)
	})

	t.Run("does not toggle fence on inline backticks", func(t *testing.T) {
		content := "# Plan\n\n" +
			"### Task 1: Inline code\n\n" +
			"- [ ] use `foo` to call bar\n" +
			"- [x] handle ``escaped`` cases\n"

		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		require.Len(t, p.Tasks[0].Checkboxes, 2)
	})

	t.Run("handles indented fence markers", func(t *testing.T) {
		content := "# Plan\n\n" +
			"### Task 1: Indented fence\n\n" +
			"3. Example output:\n\n" +
			"   ```\n" +
			"   - [ ] inside indented fence\n" +
			"   ```\n\n" +
			"- [x] real done\n"

		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		require.Len(t, p.Tasks[0].Checkboxes, 1)
		assert.Equal(t, "real done", p.Tasks[0].Checkboxes[0].Text)
	})

	t.Run("handles fences nested four or more spaces deep in lists", func(t *testing.T) {
		tests := []struct{ name, content string }{
			{name: "two-digit ordered item", content: "10. Example output:\n\n" +
				"    ```markdown\n" +
				"    - [ ] Render [x] in the output\n" +
				"    ```\n"},
			{name: "nested bullet", content: "- outer\n" +
				"  - inner example:\n\n" +
				"      ~~~\n" +
				"      - [ ] example item\n" +
				"      ~~~\n"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				p, err := plan.ParsePlan("# Plan\n\n### Task 1: Nested fence\n\n" + tt.content + "\n- [x] real done\n")
				require.NoError(t, err)
				require.Len(t, p.Tasks, 1)
				require.Len(t, p.Tasks[0].Checkboxes, 1)
				assert.Equal(t, "real done", p.Tasks[0].Checkboxes[0].Text)
			})
		}
	})

	t.Run("deeper inner fence does not close the outer fence", func(t *testing.T) {
		content := "# Plan\n\n" +
			"### Task 1: Document lists\n\n" +
			"- [x] write the example\n\n" +
			"```markdown\n" +
			"10. Run it:\n\n" +
			"     ```bash\n" +
			"     make test\n" +
			"     ```\n" +
			"```\n\n" +
			"### Task 2: Ship\n\n" +
			"- [ ] real todo\n"
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 2)
		require.Len(t, p.Tasks[1].Checkboxes, 1)
		assert.Equal(t, "real todo", p.Tasks[1].Checkboxes[0].Text)
		assert.True(t, p.Tasks[1].HasUncompletedCheckbox())
	})

	t.Run("tab-indented opener closes on a space-indented closer", func(t *testing.T) {
		content := "# Plan\n\n" +
			"### Task 1: Example\n\n" +
			"- [x] write the example\n\n" +
			"\t```\n" +
			"\t- [ ] example item\n" +
			"     ```\n\n" +
			"### Task 2: Ship\n\n" +
			"- [ ] real todo\n"
		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 2)
		require.Len(t, p.Tasks[1].Checkboxes, 1)
		assert.Equal(t, "real todo", p.Tasks[1].Checkboxes[0].Text)
	})

	t.Run("handles fence info string with backticks count > 3", func(t *testing.T) {
		content := "# Plan\n\n" +
			"### Task 1: Quad fence\n\n" +
			"````markdown\n" +
			"```\n" +
			"- [ ] nested fence example\n" +
			"```\n" +
			"- [ ] still inside outer fence\n" +
			"````\n\n" +
			"- [x] real done\n"

		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		require.Len(t, p.Tasks[0].Checkboxes, 1)
		assert.Equal(t, "real done", p.Tasks[0].Checkboxes[0].Text)
	})

	t.Run("does not close fence on opener-with-info-string of equal length", func(t *testing.T) {
		// CommonMark: closing fence may not have an info string. A line like ```bash is an opener,
		// not a valid closer for an outer ``` fence. If treated as a close, the inner example
		// checkbox leaks back as an open task — the same failure mode as issue #328.
		content := "# Plan\n\n" +
			"### Task 1: Show PR body example\n\n" +
			"```markdown\n" +
			"example output:\n" +
			"```bash\n" +
			"- [ ] example checkbox inside outer markdown fence with nested bash block\n" +
			"```\n\n" +
			"- [x] real done\n"

		p, err := plan.ParsePlan(content)
		require.NoError(t, err)

		require.Len(t, p.Tasks, 1)
		require.Len(t, p.Tasks[0].Checkboxes, 1, "outer fence must not be closed by an inner opener-with-info-string")
		assert.Equal(t, "real done", p.Tasks[0].Checkboxes[0].Text)
		assert.False(t, p.Tasks[0].HasUncompletedCheckbox())
	})
}

func TestParsePlanFile(t *testing.T) {
	t.Run("reads and parses file", func(t *testing.T) {
		content := `# File Plan

### Task 1: File Task

- [ ] File item
`
		tmpDir := t.TempDir()
		path := filepath.Join(tmpDir, "test-plan.md")
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

		p, err := plan.ParsePlanFile(path)
		require.NoError(t, err)

		assert.Equal(t, "File Plan", p.Title)
		require.Len(t, p.Tasks, 1)
	})

	t.Run("returns error for missing file", func(t *testing.T) {
		_, err := plan.ParsePlanFile("/nonexistent/file.md")
		assert.Error(t, err)
	})
}

func TestFileHasUncompletedCheckbox(t *testing.T) {
	t.Run("returns true when file has uncompleted checkbox", func(t *testing.T) {
		tmpDir := t.TempDir()
		path := filepath.Join(tmpDir, "plan.md")
		require.NoError(t, os.WriteFile(path, []byte("# Plan\n- [ ] todo\n- [x] done"), 0o600))

		has, err := plan.FileHasUncompletedCheckbox(path)
		require.NoError(t, err)
		assert.True(t, has)
	})

	t.Run("returns false when all checkboxes completed", func(t *testing.T) {
		tmpDir := t.TempDir()
		path := filepath.Join(tmpDir, "plan.md")
		require.NoError(t, os.WriteFile(path, []byte("# Plan\n- [x] done"), 0o600))

		has, err := plan.FileHasUncompletedCheckbox(path)
		require.NoError(t, err)
		assert.False(t, has)
	})

	t.Run("returns error for missing file", func(t *testing.T) {
		_, err := plan.FileHasUncompletedCheckbox("/nonexistent/file.md")
		assert.Error(t, err)
	})

	t.Run("returns true when unchecked checkbox text holds a marker", func(t *testing.T) {
		tmpDir := t.TempDir()
		path := filepath.Join(tmpDir, "plan.md")
		content := "# Plan\n- [ ] use this format for [ ] unchecked items\n- [ ] example with [x] in text"
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

		has, err := plan.FileHasUncompletedCheckbox(path)
		require.NoError(t, err)
		assert.True(t, has)
	})

	t.Run("returns false when only fenced-block checkboxes unchecked", func(t *testing.T) {
		tmpDir := t.TempDir()
		path := filepath.Join(tmpDir, "plan.md")
		content := "# Plan\n\n" +
			"```markdown\n" +
			"- [ ] inside fence\n" +
			"- [ ] also inside fence\n" +
			"```\n\n" +
			"- [x] real done\n"
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

		has, err := plan.FileHasUncompletedCheckbox(path)
		require.NoError(t, err)
		assert.False(t, has, "fenced-block checkboxes must be ignored")
	})

	t.Run("returns true for unchecked outside fence even when fence has unchecked", func(t *testing.T) {
		tmpDir := t.TempDir()
		path := filepath.Join(tmpDir, "plan.md")
		content := "# Plan\n\n" +
			"```\n" +
			"- [ ] inside fence\n" +
			"```\n\n" +
			"- [ ] real unchecked\n"
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

		has, err := plan.FileHasUncompletedCheckbox(path)
		require.NoError(t, err)
		assert.True(t, has)
	})

	t.Run("returns false when only a deeply indented fence holds unchecked", func(t *testing.T) {
		tmpDir := t.TempDir()
		path := filepath.Join(tmpDir, "plan.md")
		content := "# Plan\n\n" +
			"10. Example output:\n\n" +
			"    ```\n" +
			"    - [ ] inside nested fence\n" +
			"    ```\n\n" +
			"- [x] real done\n"
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

		has, err := plan.FileHasUncompletedCheckbox(path)
		require.NoError(t, err)
		assert.False(t, has)
	})

	t.Run("returns true for unchecked after a fence holding a deeper inner fence", func(t *testing.T) {
		tmpDir := t.TempDir()
		path := filepath.Join(tmpDir, "plan.md")
		content := "# Plan\n\n" +
			"```markdown\n" +
			"- step:\n\n" +
			"      ```bash\n" +
			"      code\n" +
			"      ```\n" +
			"```\n\n" +
			"- [ ] real unchecked\n"
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

		has, err := plan.FileHasUncompletedCheckbox(path)
		require.NoError(t, err)
		assert.True(t, has)
	})

	t.Run("handles CRLF line endings around fence markers", func(t *testing.T) {
		// FileHasUncompletedCheckbox splits on \n, leaving trailing \r on each line. The closer
		// regex must tolerate the trailing \r or it will never see a closing fence on a CRLF file,
		// the fence stays open, and a real unchecked checkbox after the fence gets skipped.
		tmpDir := t.TempDir()
		path := filepath.Join(tmpDir, "plan.md")
		content := "# Plan\r\n\r\n" +
			"```\r\n" +
			"- [ ] inside fence\r\n" +
			"```\r\n\r\n" +
			"- [ ] real unchecked\r\n"
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

		has, err := plan.FileHasUncompletedCheckbox(path)
		require.NoError(t, err)
		assert.True(t, has, "real unchecked checkbox after a CRLF-terminated fence must be detected")
	})

	t.Run("reports open state on edge cases", func(t *testing.T) {
		tests := []struct {
			name string
			line string
			want bool
		}{
			{name: "unchecked", line: "- [ ] real work", want: true},
			{name: "unchecked with marker in text", line: "- [ ] use [ ] in examples", want: true},
			{name: "unchecked with checked marker in text", line: "- [ ] use [x] in examples", want: true},
			{name: "checked", line: "- [x] real work", want: false},
			{name: "checked with marker in text", line: "- [x] use [ ] in examples", want: false},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				tmpDir := t.TempDir()
				path := filepath.Join(tmpDir, "plan.md")
				require.NoError(t, os.WriteFile(path, []byte("# Plan\n"+tt.line), 0o600))

				has, err := plan.FileHasUncompletedCheckbox(path)
				require.NoError(t, err)
				assert.Equal(t, tt.want, has)
			})
		}
	})
}

func TestPlan_JSON(t *testing.T) {
	p := &plan.Plan{
		Title: "Test Plan",
		Tasks: []plan.Task{
			{
				Number: 1,
				Title:  "First Task",
				Status: plan.TaskStatusPending,
				Checkboxes: []plan.Checkbox{
					{Text: "Item 1", Checked: false},
					{Text: "Item 2", Checked: true},
				},
			},
		},
	}

	data, err := p.JSON()
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(data, &decoded))

	assert.Equal(t, "Test Plan", decoded["title"])
	tasks := decoded["tasks"].([]any)
	require.Len(t, tasks, 1)
}

func TestDetermineTaskStatus(t *testing.T) {
	tests := []struct {
		name       string
		checkboxes []plan.Checkbox
		want       plan.TaskStatus
	}{
		{"empty", nil, plan.TaskStatusPending},
		{"all unchecked", []plan.Checkbox{{Checked: false}, {Checked: false}}, plan.TaskStatusPending},
		{"all checked", []plan.Checkbox{{Checked: true}, {Checked: true}}, plan.TaskStatusDone},
		{"mixed", []plan.Checkbox{{Checked: true}, {Checked: false}}, plan.TaskStatusActive},
		{"single checked", []plan.Checkbox{{Checked: true}}, plan.TaskStatusDone},
		{"single unchecked", []plan.Checkbox{{Checked: false}}, plan.TaskStatusPending},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := plan.DetermineTaskStatus(tt.checkboxes)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestTaskStatus_Constants(t *testing.T) {
	// verify status values for API stability
	assert.Equal(t, plan.TaskStatusPending, plan.TaskStatus("pending"))
	assert.Equal(t, plan.TaskStatusActive, plan.TaskStatus("active"))
	assert.Equal(t, plan.TaskStatusDone, plan.TaskStatus("done"))
	assert.Equal(t, plan.TaskStatusFailed, plan.TaskStatus("failed"))
}
