---
worth: later
where: cmd/ralphex/main.go
added: 2026-12-13
---
# banner names ~/.codex/config.toml for inherited codex settings

When the review phase's codex model or effort is empty and differs from a set task value, the startup
banner labels it `(inherits ~/.codex/config.toml)` (`codexBannerValue`), and the field comment on
`CodexModel` says the same. With `CODEX_HOME` set, codex reads `$CODEX_HOME/config.toml`, so a user
debugging an inherited setting is pointed at the wrong file. Label only, no behavior change. Surfaced
reviewing PR #499.
