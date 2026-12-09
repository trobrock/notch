# Workflow guidance

## Short handoffs

For a prompt someone will paste into a new session, give the task, constraints, and expected output. Link to the PR, work item, or source of truth. Keep optional context outside the copyable text.

```text
Review PR #123 for regressions in the export flow. Do not edit files. Return findings with file and line references, and say what you could not verify.
```

## Keep original check evidence

A tool excerpt, monitor tail, or filtered CI log is not the full output. For a decisive local check, save stdout and stderr to a private file before filtering. Preserve the command's exit status so a successful filter cannot mask a failed check. For example, from the repository root:

```sh
umask 077
log=$(mktemp "${TMPDIR:-/tmp}/notch-check.XXXXXX") || exit 1
make check >"$log" 2>&1
status=$?
printf 'make check: exit=%s log=%s\n' "$status" "$log"
tail -n 40 "$log"
exit "$status"
```

Use targeted reads of the saved file as needed. For hosted CI, use the original job log. In a check summary, cite the command or job URL, tested revision, outcome, and log source. Do not commit private logs or transcripts.

## Scope CI repairs in `/ship`

`/ship` is a user-defined prompt, not shipped by Notch. To adopt this guidance, copy the text below into the CI-failure section of your existing user prompt (usually `~/.config/notch/prompts/ship.md` or `$XDG_CONFIG_HOME/notch/prompts/ship.md`). Replace any instruction that says to fix every failure automatically.

```text
If a check fails, inspect the original job log and identify what failed at the tested PR revision. Fix it only if the PR caused the failure or the repair is already in scope.

If a failure appears unrelated, compare the same check against the PR base when practical. Call it pre-existing only if the failure also reproduces there; otherwise say the cause is unconfirmed. Report the red check, evidence, and proposed next step. Ask before expanding the PR or starting a separate fix.

A red, pending, or missing required check is not a pass. Do not bypass checks or merge while required checks are unresolved. If the user only asked to open a PR for review, leave it open.
```
