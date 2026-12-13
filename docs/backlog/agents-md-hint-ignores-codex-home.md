---
worth: yes
where: pkg/processor/executor_factory.go:maybeEmitClaudeMdSetupHint
added: 2026-12-13
---
# AGENTS.md setup hint ignores CODEX_HOME

Under `--codex --pass-claude-md`, `maybeEmitClaudeMdSetupHint` checks `~/.codex/AGENTS.md` and tells the
user to `ln -s ~/.claude/CLAUDE.md ~/.codex/AGENTS.md`. codex reads its user-level AGENTS.md from its
home, which is a non-empty `$CODEX_HOME` before `~/.codex`. With `CODEX_HOME` set, a user who follows the
hint creates a file codex never reads, one who already has `$CODEX_HOME/AGENTS.md` keeps getting the hint,
and an existing `~/.codex/AGENTS.md` suppresses the hint even when `$CODEX_HOME/AGENTS.md` is missing.
README.md, llms.txt, docs/custom-providers.md and CLAUDE.md repeat the `~/.codex/AGENTS.md` instruction.
The home resolution lives in `CodexExecutor.codexHomeDir` (pkg/executor), so the fix needs it reachable
from pkg/processor. Surfaced reviewing PR #499.
