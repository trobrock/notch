---
name: software-team
description: Use whenever the user asks Notch to implement, fix, change, test, or review software; choose direct work or configured specialist roles based on expected value.
---

# Software delivery workflow

Use this workflow when the user or a Developerly handoff provides a software objective and measurable outcomes. Keep one lead. The lead owns scope, architecture, integration, final checks, and completion evidence.

Developerly is the source of truth for the work item. Do not create a second project plan or duplicate its status. Keep the Developerly work-item ID in the result when one is provided.

## Start from outcomes

1. Read the objective, measurable outcomes, constraints, and requested Git result.
2. If the handoff explicitly asks for bounded goal mode, call `start_goal` with the objective and the outcomes as exact completion checks. Do not add vague checks.
3. Inspect the repository and its guidance before choosing an approach.
4. Make the smallest coherent plan. Ask a question only when a missing answer truly blocks safe work.

Keep copy-paste handoffs short: task, constraints, and expected output. Put optional background outside the prompt; link to the source of truth instead of copying it.

```text
Use goal mode for Developerly work item 123. Add CSV export using the active filters. Keep the existing UI. Open a PR with focused tests and required checks passing.
```

## Choose tools intelligently

Direct execution is the default for small, tightly coupled work. Do not create a team merely because roles exist.

Before starting implementation, actively compare the task with the configured role guidance. For substantial, unfamiliar, or multi-part work, prefer one focused specialist when it can reduce risk or provide independent evidence. It is fine to stay direct when delegation would only repeat the lead's work. Whenever you delegate software work, set the matching `role`; do not leave it blank, because that skips the role's configured instructions and model.

Use helpers when they reduce uncertainty or elapsed time:

- **Researcher:** Trace a broad or unfamiliar code path. Read-only.
- **Designer:** Define user flow, states, accessibility, and visual behavior for meaningful UI work. Usually read-only.
- **Developer (`implementer` alias):** Make one narrow, separable change in an existing clean worktree.
- **QA:** Run focused checks and boundary cases. Usually read-only.
- **Reviewer:** Independently inspect the integrated result. Read-only.

Use `explore_codebase` for broad read-only discovery. Use `run_subagent` for one focused helper. Use `coordinate_helpers` only for two or more independent tasks whose parallel value exceeds startup and integration cost. Do not require every role.

Use the global role contracts and the active profile's `role_models`. Never switch providers silently. A role changes instructions and model defaults; it does not change tools.

## Writing helpers

Helpers are read-only by default. Setting `allowWriteTools=true` or `allow_write_tools=true` authorizes that helper invocation to use the requested write-capable tools. Do not ask for a second permission after choosing that flag.

For coordinated change helpers, preserve the existing Git safety rules:

- use a separate clean worktree and named branch;
- start at the exact expected lead commit;
- set `integration_owner=lead`;
- never let a helper merge, reset, clean, or delete a worktree;
- inspect the helper result and integrate explicitly.

Prefer lead-owned edits when creating and integrating a writer worktree costs more than the change itself.

## Delivery loop

1. Investigate only enough to choose a sound implementation.
2. Record concrete progress with `report_goal_progress` when goal mode is active.
3. Implement directly or delegate narrow work.
4. Inspect all helper evidence. A helper success flag is not proof.
5. Integrate writer changes explicitly and resolve conflicts in the lead tree.
6. Run focused tests, then required repository checks.
7. Use QA or an independent reviewer when risk warrants it.
8. Fix material findings and rerun affected checks.
9. Call `complete_goal` only with evidence for every configured check.
10. Return a concise result suitable for updating the Developerly work item: changes, evidence, Git state, usage when known, and unresolved risk.

If blocked, explain exactly what is missing. Do not pause the goal yourself and do not claim completion.

## Budgets and stopping

Do not impose small turn, total-runtime, or cost caps by default. Helpers may continue while making useful progress; the runner stops a helper after 30 minutes without provider or tool events. Use explicit caps when the user requests them or the task has a real deadline. Keep reports concise, but allow enough work to finish and verify the task.

Prefer soft progress checkpoints over restarting a productive helper. Reconsider repeated failed approaches, duplicate work, or reviews that find no new evidence. Increase model capability when evidence shows it is needed, not merely because an arbitrary turn count was reached. Report known usage and costs without treating them as mandatory ceilings.

Human cancellation has priority. Do not retry an interrupted write unless the user asks. Stop duplicate research and repeated review passes.

## Check failures and evidence

Keep full logs for decisive checks when tool output may truncate. Capture stdout and stderr in a private file before filtering, retain the exit status, and cite the command or job, tested revision, and log source.

Investigate failures in the current PR. Fix failures caused by the PR or already in scope. If a failure seems unrelated, compare the same check against the base revision; do not call it pre-existing without evidence. Report the failing check and ask before expanding scope. Never bypass a required check or describe red or missing checks as passing.

## Completion contract

Before completion, provide evidence for:

- every measurable outcome;
- required tests, build, and lint checks;
- resolved material review findings;
- the requested Git result;
- deployment and rollback state only when deployment was requested;
- remaining uncertainty.

Never claim a deployment, review, test, clean tree, or improvement over a single-agent baseline without direct evidence.
