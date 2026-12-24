---
worth: later
where: pkg/input/input.go:selectWithFzf
added: 2026-12-24
---
# fzf can record an answer the user did not choose

`selectWithFzf` joins the options with newlines and takes the whole fzf output as the answer. In two cases
the recorded answer differs from the choice, with no error:

- an option that contains a newline shows as separate fzf entries, and picking one records only that part.
  The numbered prompt records the full option. Fix: join with NUL and pass `--read0`.
- with `--print-query` in the user's `FZF_DEFAULT_OPTS`, fzf prints the typed query before the selection.
  Choosing "Other" then does not match `otherOption`, so the custom answer is never asked for and both
  lines are recorded. Fix: pass `--no-print-query`, which overrides the default options.

Both were checked against fzf 0.76.0. No report of either happening: the first needs the model to put a
newline in an option, the second an uncommon fzf setting. Surfaced reviewing PR #525.
