# working-on-issues source map

Evidence layer for `SKILL.md`. Every contract the skill states is traced to a
current `file:line` here. Lines were re-derived against `feat/builtin-skills`
after the latest `main` merge; the prior skill cited pre-merge lines that have
since moved (see the "drifted" column). Re-confirm with the verification command
at the bottom before relying on an exact line.

## `agora issue pull-requests` — read PR links from Agora

| Behavior | File:line | Drifted from |
|---|---|---|
| CLI command `pull-requests <id>` (alias `prs`) | `server/cmd/agora/cmd_issue.go:105` | `:104` |
| `runIssuePullRequests` handler | `server/cmd/agora/cmd_issue.go:507` | new citation |
| Calls `GET /api/issues/<id>/pull-requests` | `server/cmd/agora/cmd_issue.go:522` | `:522` (unchanged) |
| API route registration | `server/cmd/server/router.go:480` | `:480` (unchanged) |
| Handler `ListPullRequestsForIssue` → `Queries.ListPullRequestsByIssue` | `server/internal/handler/github.go:466,471` | `:466` (unchanged) |
| Row → response mapper `issuePullRequestRowToResponse` | `server/internal/handler/github.go:149` | new citation |

The CLI resolves the issue ref, GETs the endpoint, and (for `--output json`)
prints the raw `{"pull_requests": [...]}` body. Only `--output` is accepted; the
default `table` shows `NUMBER STATE TITLE URL`.

## PR response shape

`GitHubPullRequestResponse` struct: `server/internal/handler/github.go:51`. JSON
fields the agent can read off each element of `pull_requests`:

- `number` (`json:"number"`, line 56)
- `html_url` (`json:"html_url"`, line 59)
- `title` (`json:"title"`, line 57)
- `state` (`json:"state"`, line 58) — the folded lifecycle enum (see below)
- `merged_at` (`json:"merged_at"`, line 63), `closed_at` (line 64)
- `mergeable_state` (`json:"mergeable_state"`, line 70) — mirrors GitHub; UI only
  surfaces `clean`/`dirty`, other values round-trip as unknown
- `checks_conclusion` (`json:"checks_conclusion"`, line 74) — aggregated
  `"passed"`/`"failed"`/`"pending"` or `null` (no observed suite)
- `checks_passed` / `checks_failed` / `checks_pending` (lines 78-80) — per-suite
  counts; `aggregateChecksConclusion` (line 183) folds them into
  `checks_conclusion`

There is **no** standalone `draft` or `merged` boolean in the response. The
PR lifecycle is encoded in the single `state` string by `derivePRState`
(`server/internal/handler/github.go:994`):

```
merged   → if PullRequest.Merged
closed   → else if PullRequest.State == "closed"
draft    → else if PullRequest.Draft
open     → otherwise
```

`derivePRState` is called when the webhook upserts the row
(`server/internal/handler/github.go:682`), so `state` is what the list endpoint
returns. "Is it merged?" = `state == "merged"` (or `merged_at != null`); "is it a
draft?" = `state == "draft"`. Combine with `checks_conclusion` for CI status.

## Two distinct webhook paths: link vs close-intent

Both run inside the `pull_request` webhook handler, gated by the workspace
auto-link flag (`workspaceAutoLinkPRsEnabled`, `github.go:1074`).

### Path 1 — link (title OR body OR branch)

- `extractIdentifiers` regex helper: `server/internal/handler/github.go:1028`
- driving regex `identifierRe` (`\b([a-z][a-z0-9]{1,9})-(\d+)\b`, case-insensitive):
  `server/internal/handler/github.go:490`
- call site: `server/internal/handler/github.go:727` —
  `extractIdentifiers(p.PullRequest.Title, p.PullRequest.Body, p.PullRequest.Head.Ref)`

Every `PREFIX-NUMBER` mention in **title, body, or branch** resolves to an issue
in the workspace and writes a link row (`LinkIssueToPullRequest`, ~`github.go:762`).
This is what `agora issue pull-requests` later reads back.

Drifted from the prior skill's `github.go:727` citation, which pointed at the old
call-site location for the link logic.

### Path 2 — close intent (title OR body only, keyword-adjacent)

- `extractClosingIdentifiers` regex helper: `server/internal/handler/github.go:1051`
- driving regex `closingIdentifierRe`
  (`\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)[:\s]+([a-z][a-z0-9]{1,9})-(\d+)\b`):
  `server/internal/handler/github.go:501`
- call site: `server/internal/handler/github.go:736` —
  `extractClosingIdentifiers(p.PullRequest.Title, p.PullRequest.Body)` (no branch arg)

Only a `PREFIX-NUMBER` immediately after a closing keyword
(`Closes`/`Fixes`/`Resolves`, optional `:` then whitespace) sets the link row's
`close_intent` flag — the gate that auto-advances the issue to `done` on merge.
`Fix MUL-1` closes; `Fix login MUL-1` does not (adjacency). Branch names are
deliberately excluded (function doc, `github.go:1044-1050`): a branch like
`mul-1/fix-login` links but must never declare close intent.

Drifted from the prior skill's `github.go:736` citation.

Net: a bare title prefix (`MUL-2759: ...`) or a branch ref links only;
`Closes MUL-2759` links **and** records close intent.

## Status side effects (enqueue contracts)

| Behavior | File:line | Drifted from |
|---|---|---|
| Create-time: agent-assigned, non-backlog issue enqueues immediately | `server/internal/handler/issue.go:2263-2264` | new citation |
| `shouldEnqueueAgentTask` returns false for `backlog` (parking lot) | `server/internal/handler/issue.go:2644-2648` | new citation |
| Backlog → non-backlog (not done/cancelled) enqueues on update | `server/internal/handler/issue.go:2537-2540` | `:2523` |
| Same contract in batch update | `server/internal/handler/issue.go:3021-3024` | new citation |
| Child → `done` posts a system comment on the parent | `server/internal/handler/issue_child_done.go:51` (`notifyParentOfChildDone`; doc comment at `:15`) | func def `:51` |

Creation with `--status todo` (or any non-backlog status) on an agent-assigned
issue fires the agent immediately; `--status backlog` parks it with the assignee
set but no trigger. Promoting `backlog → todo` later fires it then (update path,
line 2537).

## Additional assignees (`--add-assignee` / `--remove-assignee`)

| Behavior | File:line |
|---|---|
| Flags on `issue create` / `issue update` | `server/cmd/agora/cmd_issue.go:316,335-336` |
| Create sends `additional_assignee_ids` | `server/cmd/agora/cmd_issue.go:756-761` |
| Update reads the current set, applies add/remove, sends the full set | `server/cmd/agora/cmd_issue.go:947-954`, `nextAdditionalAssignees` at `:2079` |
| Names resolve to members only (`resolveMemberIDs`) | `server/cmd/agora/cmd_issue.go:2056` |
| Server: members only, deduped, primary excluded, max 20; update REPLACES the set | `server/internal/handler/issue_assignee.go` (`parseAdditionalAssignees`, `reconcileAdditionalAssignees`) |

## `agora issue escalate` — stop and ask a human

Design: `docs/orchestration-upgrade-plan.md` §B1 (state machine) and §B2
(the budgets that produce escalations).

| Behavior | File:line |
|---|---|
| CLI command `escalate <id>` (`--need`, `--tried`, `--option`, `--kind`) | `server/cmd/agora/cmd_issue.go:238` |
| `runIssueEscalate` — builds the body, prints the sentinel, exits 0 | `server/cmd/agora/cmd_issue.go:1477` |
| Calls `POST /api/issues/<id>/escalations` (no polling) | `server/cmd/agora/cmd_issue.go:1509` |
| Route registration (raise + per-issue read) | `server/cmd/server/router.go:1160-1161` |
| Handler `RaiseEscalation` — AGENT-ONLY (`resolveActor` must say "agent") | `server/internal/handler/escalation.go:61` |
| Handler `ListIssueEscalations` — open first, then answered history | `server/internal/handler/escalation.go:114` |
| Handler `ResolveEscalation` — human-only, route-gated `RequireHumanActor` | `server/internal/handler/escalation.go:167` |
| Human routes (`/api/escalations`, resolve + cancel) | `server/cmd/server/router.go:1617-1620` |
| `OpenEscalation` — insert/refresh, park, comment, inbox, WS | `server/internal/service/escalation.go:118` |
| `ResolveEscalation` — answer, answer-comment, resume | `server/internal/service/escalation.go:188` |
| `MarkTaskWaitingHuman` — `running → waiting_human`, frees the slot | `server/internal/service/task.go:1305` |
| `ResumeEscalatedTask` — re-enqueue with the session pointer | `server/internal/service/task.go:1343` |
| Brief section `## When You Are Stuck` | `server/internal/daemon/execenv/runtime_config.go:613` |
| Table + one-open-row-per-issue index | `server/migrations/209_task_escalation.up.sql` |

"One open escalation per issue" is enforced by the partial unique index
`idx_task_escalation_open_issue` and the `ON CONFLICT … DO UPDATE` in
`CreateTaskEscalation` (`server/pkg/db/queries/task_escalation.sql`) — a
second raise refines the existing row and returns the same `id`.

The resume carries `session_id` / `work_dir` forward
(`CreateEscalationResumeTask`, `server/pkg/db/queries/agent.sql`) and
`GetLastTaskSession` accepts `waiting_human`, which is what makes the claim
handler emit `--resume` instead of starting a cold session. `attempt` is NOT
incremented: an answered question is not a failed attempt.

## Budgets that end a run

| Behavior | File:line |
|---|---|
| `ExecOptions.MaxTurns` / `MaxBudgetUSD` | `server/pkg/agent/agent.go` (ExecOptions) |
| `--max-turns` / `--max-budget-usd` emission (claude backend only) | `server/pkg/agent/claude.go` (`buildClaudeArgs`) |
| Per-task budgets resolved from the issue tier at claim | `server/internal/handler/task_budget.go` |
| Registry keys `AGORA_TASK_BUDGET_USD_*`, `AGORA_TASK_MAX_TURNS`, `AGORA_TASK_TIMEOUT_MINUTES` | `server/internal/config/registry.go` |
| `ReasonBudgetExhausted` (excluded from `retryableReasons`) | `server/pkg/taskfailure/failure.go`, `server/internal/service/task.go` |
| Budget failure → `kind='budget'` escalation | `server/internal/service/escalation.go` (`RaiseBudgetEscalation`) |

## Metadata CLI

| Behavior | File:line |
|---|---|
| `agora issue metadata set <issue-id> --key --value [--type]` | `server/cmd/agora/cmd_issue_metadata.go:80,109-111` |
| `agora issue metadata delete <issue-id> --key` | `server/cmd/agora/cmd_issue_metadata.go:93,113` |
| API routes (PUT/DELETE `/metadata/{key}`) | `server/cmd/server/router.go:478-479` |

`--value` is JSON-parsed by default (bool/number sniff); `--type` forces
`string`/`number`/`bool`.

## Verification command

Re-derive any line above before depending on it:

```bash
cd server
grep -n 'pull-requests <id>'                 cmd/agora/cmd_issue.go
grep -n 'ListPullRequestsForIssue'           cmd/server/router.go internal/handler/github.go
grep -n 'func issuePullRequestRowToResponse\|type GitHubPullRequestResponse struct\|func derivePRState\|func extractIdentifiers\|func extractClosingIdentifiers\|closingIdentifierRe' internal/handler/github.go
grep -n 'extractIdentifiers(\|extractClosingIdentifiers(\|derivePRState(' internal/handler/github.go
grep -n 'prevIssue.Status == "backlog"\|func (h \*Handler) shouldEnqueueAgentTask' internal/handler/issue.go
grep -n 'func notifyParentOfChildDone'       internal/handler/issue_child_done.go
grep -n 'issueEscalateCmd\|func runIssueEscalate' cmd/agora/cmd_issue.go
grep -n 'add-assignee\|remove-assignee\|func resolveMemberIDs\|func nextAdditionalAssignees' cmd/agora/cmd_issue.go
grep -n 'RaiseEscalation\|ResolveEscalation\|ListIssueEscalations' cmd/server/router.go internal/handler/escalation.go
grep -n 'func (s \*TaskService) MarkTaskWaitingHuman\|func (s \*TaskService) ResumeEscalatedTask' internal/service/task.go
grep -n 'When You Are Stuck'                 internal/daemon/execenv/runtime_config.go
```
