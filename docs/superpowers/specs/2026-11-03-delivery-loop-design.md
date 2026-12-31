# chuck as the agent delivery loop: design

Status: agreed in conversation 2026-11-02 to 2026-11-03, pending Clark's
review of this document. Supersedes the Phase 1 shadow design
(`2026-10-13-phase-1-shadow-design.md`) and the triage dispatch design
(`2026-10-20-triage-dispatch-design.md`). Refines the Notion page "Agent
Delivery Loop: Plan and Architecture" (drafted 2026-11-02), which described
the loop on GitHub Actions; this document moves it into chuck.

Companions, built during the design conversation:

- [Delivery Loop States](https://claude.ai/artifact/9M2cci9cS6x3kQMDs6V5sm):
  clickable state diagram with every entry, exit and escalation.
- [Config, Failures, Tests](https://claude.ai/artifact/7wP26t1bvQGhdXgedvQMw6):
  the two config files, the failure matrix, and the test map.

## Why

The Notion spec's loop is right: a deterministic dispatcher moves issues
through intake, build, review, sweep, merge, validate and promote, with
Claude sessions doing one stage each and reporting a schema-validated
verdict. Since #73, build and sweep belong to builders outside chuck (see
"Builders"); chuck keeps intake, review, merge, validate and promote. It put the dispatcher in GitHub Actions because that was the only
always-on compute at hand. chuck is always-on compute that already receives
the same GitHub App events, so chuck becomes the dispatcher. That removes
the consumer trigger workflow, the reusable workflow, the marker-comment
counting that stood in for state, and the `github_job_workflow_sha`
question. It adds a dashboard, which the Notion spec deferred to phase 4
and which is needed from phase 1 for manual stepping.

chuck's project-manager framing (Haiku triage, routing tiers, permission
tiers, grades, Slack, Notion sync) is retired. The Notion "Design & Plan"
page for the project manager agent is no longer the source of truth; this
document and its successors in `docs/superpowers/specs/` are.

## Goals

- One Go binary on one Fly Machine runs the loop for every installed repo.
- Every stage chuck runs (intake, review, validate) is a fresh Claude Code
  session on its own Fly Machine that reports a verdict and dies. Code is
  written by builders (see "Builders"), never by a chuck worker.
- State lives in chuck's SQLite; `loop:*` labels on GitHub are a mirror.
- A dashboard in the Show Me The Bots style drives phase 1 by hand and
  becomes the approval surface from phase 2.
- Phases differ by config flags, not by code paths.

## Non-goals

- Anything the old framing did that is not the loop: digests, Notion,
  goal planning, Slack.
- Cross-repo scheduling beyond a per-repo WIP limit.
- Live log streaming or a front-end app. The pages are server-rendered
  and read from a view layer that a JSON API can serialise later.
- Editing acceptance criteria in the dashboard. They are edited on GitHub;
  every page links to the issue.

## Principles (carried from the Notion spec)

- Code manages the flow; agents do the work.
- Agents report; code transitions. Workers never change labels, merge or
  deploy. For merging that is enforced by the consumer's branch ruleset
  and a commit status only chuck can set (see "Who can merge"), not by
  the prompt.
- Decide on facts code can check, not on the model's confidence.
- The author is never the reviewer or the validator. The validator is
  read-only.
- The human role moves earlier: write issues, approve criteria, handle
  escalations.

## Architecture

### Packages

| Package | Does | Replaces |
|---|---|---|
| `internal/github` | App auth (JWT, installation tokens scoped per call), the REST calls the loop makes, the webhook receiver | `internal/events`, octokit in the sketch |
| `internal/loop` | `Transition(item, repo, cfg, input, now) Result`, WIP and stale rules, embedded prompts and verdict schemas | `loop/dispatch.cjs`, `prep.sh` |
| `internal/engine` | Webhook mapping, facts, the effect executor, the tick (reconciliation, retries, label drift), `loop.json` discovery | `loop/dispatch.cjs`, `prep.sh` |
| `internal/worker` | Launch a Machine with a run token; serve it the spec and short-lived GitHub tokens; watch; stop and destroy; accept the callback; filter trusted text; the run API and the Claude proxy | `claude-code-action` |
| `internal/web` | OAuth login, sessions, CSRF, dashboard pages, `/healthz`, webhook mount | `internal/notify`, `internal/daemon` |
| `internal/memory` | SQLite as today, migration `0004_loop.sql` | same package |
| `internal/config` | `config/chuck.yaml` and per-repo `loop.json`, strict as today | the three YAML files |
| `cmd/chuck` | `run`, `validate`; wires packages from the environment | same, minus `replay` |
| `cmd/chuck-worker` | Entrypoint of the worker image: fetch spec, clone, run `claude -p`, post verdict | new |

Deleted: `internal/triage`, `internal/notify`, `internal/daemon`,
`cmd/chuck/replay.go`, `config/routes.yaml`, `config/policy.yaml`,
`config/slack.yaml`, the Slack and Anthropic SDK dependencies (workers
call Claude; chuck never does).

Kept: `Dockerfile`, `deploy/` (fly.toml, Litestream, entrypoint, smoke
restore), CI, vendored skills, `Makefile` targets. `deploy/worker.Dockerfile`
gains Playwright, Chromium and `chuck-worker`.

### What each consumer repo carries

- `.claude/loop.json` (schema below). chuck reads it from the default
  branch on every transition and records the blob SHA; a merged change
  takes effect on the next event. It is a risk path and never auto-merges.
- `deploy-dev` (on push to main) and `deploy-prod` (`workflow_dispatch`
  with a `sha` input, behind a `production` environment). chuck does not
  deploy; it dispatches and watches `workflow_run`. A dispatched run's
  `head_sha` is the branch tip at dispatch, not the sha it deploys, so
  `deploy-prod` must name that sha in its run name
  (`run-name: Deploy ${{ inputs.sha }}`). chuck matches a dispatched run
  by the one full sha in its title, and only if it was created after the
  PR reached `promoting`.
- Vendored skills and `.claude/project-profile.md` as now.

The consumer `loop.yml` from the Notion spec does not exist.

### Identities

| Identity | Used for | Notes |
|---|---|---|
| chuck's GitHub App (`showmethebots`, formerly `orionsbelt-dev`) | Webhooks, labels, comments, the `chuck/loop` commit status, merge, workflow dispatch, minting worker tokens, dashboard OAuth | Permissions: contents, issues, pull requests, statuses, actions (write); checks (read). `contents` write is for chuck's own merge. Needs a private key as a Fly secret; today's Apps have none. chuck never approves a PR, and neither does a worker: no stage's prompt or verdict asks for one, and only an approval from a user in `humans` counts in the transition table. Every loop PR is a builder's, so GitHub does not refuse chuck's App an approval as the author; a consumer's ruleset therefore requires no approving reviews beyond code-owner review (see "Builders"). |
| Per-run installation token | One worker run | Scoped to the one repo and the stage's permission set, never `statuses`, and never `contents` write: no worker pushes code. Intake: issues write. Review: pull requests write, to post its findings, and issues read, to check the diff against the issue it closes (in a private repo a plain issue is not readable with pull requests alone). Validate: read only. GitHub caps the TTL at 1 h, which a stage's wall clock can pass, so the worker fetches tokens from `GET /api/runs/{id}/token` with its run token and chuck mints one only while the run is `running`. |
| `cwinters8` App, dev App | Webhooks only until a repo under them joins the loop | Same secret. chuck shows their repos as "read-only installation". Adding one is a `config/chuck.yaml` entry plus a key. |
| Humans | Dashboard login, labels that start or approve stages, feedback the review reads | GitHub user ids in `config/chuck.yaml`. One entry to start. Dashboard Approve criteria adds `loop:ready` as the person, with a user access token from chuck's App's OAuth client that lives only in that request and is revoked before the approval applies (#104), so the label's actor on GitHub is the person, never the App. Send my answer (#134) edits the issue body as the person with the same kind of token, revoked the same way, Send back with feedback (#154) posts a comment on a held PR as the person the same way, and Approve merge (#161) submits the person's approving review of the reviewed head the same way before it approves the merge in chuck, so a code-owner review GitHub requires is theirs. |
| Builder Apps (`tinker-minion` first) | Writing code and opening PRs on their own branch prefix, in repos whose `loop.json` names them | Not chuck's: chuck holds no key for them. Listed in `config/chuck.yaml` by name, App id, bot user id and branch prefix. The assigned builder can hand off a PR (a `self_start` builder can also start its own, see "Self-started work"), and its pushes can invalidate a review or resolve an unknown sender. It never counts as a human. |
| Claude | Workers | `ANTHROPIC_API_KEY` from the Console org first (credits included with Max); `CLAUDE_CODE_OAUTH_TOKEN` as fallback when the key is unset, out of credit or at a spend limit. Both are Fly secrets on `chuck` and never leave it: workers reach Claude through chuck's proxy (see "The Claude proxy"), authenticated by the run token. |

chuck's own comments carry a hidden marker (`<!-- loop-verdict ... -->`)
for the audit trail on GitHub. chuck never reads markers back; counts come
from `runs`.

### Request paths

- Unauthenticated: `GET /healthz`, `POST /webhooks/github`, `GET /signin`,
  `GET /login`, `GET /oauth/callback`, `GET /static/*`, and the mascot at
  `GET /apple-touch-icon.png`, `/apple-touch-icon-precomposed.png` and
  `/favicon.ico`.
- Run token: `GET /api/runs/{id}/spec`, `GET /api/runs/{id}/token`,
  `POST /api/runs/{id}/verdict`, and the Claude proxy under
  `/api/runs/{id}/anthropic/`. All refuse once the run leaves `running`.
- Everything else needs a session.

## Data model

Migration `0004_loop.sql` drops `events`, `decisions`, `grades`,
`approvals`, `messages`, `control` and creates these. `boots` stays.
Timestamps are the store's fixed-width UTC text.

```
repos        id, owner, name, installation_id, app_owner, default_branch,
             enabled, config_json, config_sha, config_read_at
items        id, repo_id, kind ('issue'|'pr'), number, title,
             issue_number,                   -- for a PR: the issue it serves
             ratchet_of,                     -- for a ratchet issue: the issue it covers
             state, state_since, escalated_from, pending_stage,
             builder, nudged_at,             -- the assigned builder and its nudge (#73)
             criteria,                       -- the issue body as approved (#73)
             criteria_count,                 -- AC-n lines in the body as last read; display only
             superseded,                     -- tests its Supersedes lines name; display only
             pr_body, pr_additions, pr_deletions,  -- a PR's description (cut at 8,000)
             pr_files, pr_commits,           -- and size as last read (#185); display only
             created_at, updated_at
             UNIQUE (repo_id, kind, number)
transitions  id, item_id, from_state, to_state, input_kind, input_ref,
             reason, actor, config_sha, effects_json, created_at
             -- input_kind: webhook|verdict|dashboard|tick
             -- actor: GitHub login for dashboard actions, 'chuck' otherwise
             -- effects_json: the effect list with each result
runs         id, item_id, stage, attempt, status, reason,
             -- launching|running|finished|failed|cancelled|timed_out
             -- reason: why it ended, e.g. credits, timeout
             machine_id, machine_region, image, model,
             credential ('api_key'|'oauth'), prompt, schema_name, ref,
             base_ref,                     -- review: the PR's base at launch (#73)
             token_hash, created_at, deadline_at, started_at, callback_at, destroyed_at, exit_code,
             cost_usd, input_tokens, output_tokens, duration_ms,
             verdict_json, log_tail
evidence     id, run_id, path, content_type, bytes, sha256, content BLOB,
             created_at
webhooks     id, delivery_id UNIQUE, event, action, repo, sender_id,
             sender_login, payload, received_at, handled_at, result
sessions     id, user_id, login, csrf, created_at, expires_at, revoked_at
             -- id: sha256 of the cookie value, like runs.token_hash
spend        month, repo_id, credential, usd, runs
settings     key, value            -- e.g. api_key_exhausted_until
answers      id, item_id, user_id, login, body, created_at
             -- dashboard answers chuck wrote to the issue as the person (#134);
             -- intake's Context lists them, the only answers it follows
tryouts      item_id, outcome, user_id, login, decided_at
             -- a person's press on a Try it card (#179): checked or
             -- skipped; the first press stands; nothing reaches GitHub
```

Decisions:

- `items.state` is the answer; `transitions` is the history. The executor
  writes both in one transaction before any GitHub call, so chuck is never
  behind its own database. Label drift is repaired on the tick, and an
  approval label (`loop:approve-merge`, `loop:approve-prod`) is removed
  once the item leaves the state it approves.
- Verdicts are rows. Attempt and round caps count `DISTINCT attempt` over
  `runs` per item and stage. A relaunch keeps its attempt number when the
  Machine never started or the credential was exhausted; a run that
  reached `running` and then finished, failed, timed out or was
  cancelled uses the attempt up.
- Evidence is a BLOB in SQLite, next to its run, replicated by Litestream.
  Moving it to Tigris later is a one-table change.
- Migrations for tables a worker callback touches are additive only, so a
  worker launched before a deploy can still post its verdict after.

## Loop engine

`internal/loop` is a pure transition function; `internal/engine` commits
its result and runs the effects.

```go
type Input struct {
    Kind    InputKind       // webhook, verdict, dashboard, tick
    Webhook *WebhookInput   // event, action, label, sender id, number, sha, review state, workflow, branch, conclusion
    Verdict *VerdictInput   // run id, stage, attempt, decoded verdict or error, same-attempt relaunch
    Action  *DashboardInput // start_intake, approve, run_stage, approve_merge, promote, requeue,
                            // close_out, cancel_run; actor and actor id
    Facts   Facts           // what the caller fetched: PR head, changed files, chuck/loop status,
                            // AC ids, sub-issues, counts, attempts, the open run
}
type Result struct {
    Changes []Change // item, new state, escalated_from, pending stage, reason; ID 0 creates the item
    Effects []Effect // state_label, mention, launch, set_status, enable_auto_merge,
                     // disable_auto_merge, convert_to_draft, dispatch_workflow,
                     // destroy_machine, open_ratchet_issue, builder_label, builder_unlabel,
                     // nudge, conflict_comment
    Reason  string   // why nothing changed, when nothing did
}
func Transition(item *Item, repo Repo, cfg *config.Loop, in Input, now time.Time) Result
```

It reads nothing and calls nothing. Facts it needs from GitHub arrive in
the input. One input can move several items (a PR and its issue, or a
freed WIP slot starting the oldest `ready`), so the result is a list of
changes. A merge is the effect `enable_auto_merge`, which falls back to a
direct merge. A verdict counts only for the run that is open on the item;
the caller ends that run in the same commit, so a duplicate or late
verdict finds no open run and does nothing. Tests feed fixtures and assert
changes and effects.

### States

The Notion spec's set, without `sweep`, plus `unstaffed` (approved, but
the repo names no builder), `changes-requested` (a review found something;
waiting for the builder's fix), `merged` (PR merged, waiting for
deploy-dev) and `closed` (abandoned). Terminal: `done`, `closed`. `in-pr`
means the issue follows its PR. `building` means a builder is assigned and
chuck waits for its handoff; chuck launches nothing for it.

Active states: `building`, `review`, `changes-requested`, `merging`,
`merged`, `validating`, `promoting`. Only the work before the merge,
`building`, `review`, `changes-requested` and `merging`, counts against
`wip_limit` (#193): a merged PR being deployed to dev, checked there or
promoted takes no slot, so the next item is built and reviewed meanwhile.
`unstaffed` is not active: it waits for a builder, not for a slot.

Merges take turns on dev instead (#193). A PR is on dev in `merged`,
`validating` or `promoting`, or in `merging` once chuck has approved its
head (GitHub can merge it at any time). While another PR is on dev, a PR
that would be approved moves to `merging` with `chuck/loop` pending,
"waiting for #N to finish on dev", and no auto-merge. Each tick with no PR
on dev approves the PR that has waited longest, on the head and bases its
review saw. So one merge at a time lands
on dev: each check tests its own merge, and no merge's deploy cancels
another's. A merge-only repo has no dev and never waits. A wait counts
toward `stale_hours` like any `merging`, and leaving `merging` while it
waits fails `chuck/loop` on the waited head as it would an approval. A
wait that came from a clean review, not a human's approval, has the holds
that can change since the review (risk paths against the current
`loop.json`, `auto_merge`, a failed check on the head) checked again
before it is approved; if one holds now, it goes to `awaiting-merge` with
`chuck/loop` pending naming it, as a fresh review would. A Re-queue back
to `merged`, `validating` or `promoting` (Check it again) takes a turn the
same way: while another PR is on dev it is refused, "waiting for #N to
finish on dev".

### Transition table

Build and sweep are gone (Clark, 2026-12-10, #73): their prompts, verdict
schemas, `build_attempts` and the branch chuck named for a build go with
them. Every row below applies to every repo.

| Input | Condition | Transition |
|---|---|---|
| `issues.labeled loop:intake` by a human, dashboard Start intake, or the `OpenRatchetIssue` effect | no item yet | → `intake`, launch intake |
| verdict intake `ready_for_approval` | issue has `AC-n` lines, or sub-issues were opened; every reported sub-issue is one GitHub lists under the issue, and every `Supersedes` target is a suite test | → `awaiting-approval`; sub-issues → `awaiting-approval` |
| verdict intake `needs_clarification`, no criteria, an unlisted sub-issue or a missing `Supersedes` target | | → `needs-human` |
| `issues.labeled loop:ready` by a human, or dashboard Approve | `awaiting-approval` | → `ready`, `items.criteria` set to the issue body at approval (from the webhook payload, or read by the dashboard action). Dashboard Approve first adds `loop:ready` as the person who pressed, with a user token from a fresh sign-in to chuck's App that is revoked before the approval is applied (#104), so a minion builder, which counts only a person's `loop:ready`, sees the approval; if GitHub refuses the sign-in or the label, nothing is approved. An issue with sub-issues and no AC-n criteria of its own is an approach (#113): approving it, by label or button, moves it to `closed`, so it is never built and no longer waits on a person; its sub-issues are each approved on their own. The dashboard's Approve all does that for every issue of an approach still waiting and not held, in one sign-in, the parent first when it has criteria, then its sub-issues in intake's order. A person's label on the parent approves no sub-issue: a minion builder counts only a person's `loop:ready` on the issue itself |
| `issues.unlabeled loop:ready` by a human, or dashboard Withdraw approval | `ready` or `unstaffed` | → `awaiting-approval`. Once a builder is assigned, Take it back (#184) or close its PR instead. chuck's own label sync removing `loop:ready` changes nothing. The tick does not replay a lost `unlabeled` delivery; Withdraw approval does the same from the dashboard |
| `issues.closed`, by anyone (#169) | `awaiting-approval` issue | → `closed`. Nothing in it is built, so it fails closed whoever closed it: a part a rewritten plan drops leaves the loop rather than ask for approval. In any other state it changes nothing |
| `issues.reopened` by a human (#169) | `closed` issue | → `intake`, launch intake: it waits for a yes again before anything is built. A reopen by anyone else changes nothing |
| dashboard Send my answer (#134), or Send feedback on a plan's card (#169) | `awaiting-approval` issue | → `intake`, launch intake. The press first appends the person's answer to the issue body as them, through the same fresh sign-in as Approve; intake then rewrites the criteria section from the answers and the issue comes back to `awaiting-approval` for a yes. It approves nothing and adds no label. From intake's `needs-human` the same press appends the answer and Re-queues |
| dashboard Send back with feedback (#154) | `awaiting-merge` PR with a builder | → `changes-requested` (or `needs-human` at the WIP limit), convert PR to draft, disable auto-merge; no `chuck/loop` status. The press first posts the person's feedback on the PR as their own comment, under `### Changes requested by <login> (chuck dashboard)`, through the same fresh sign-in as Approve; the builder fixes the PR from it and marks it ready for the next review. It approves and merges nothing; with no builder it is refused |
| tick, or any transition into `ready` | `ready`, the repo's `loop.json` names no builder | → `unstaffed`; the dashboard names the repo as needing a builder |
| tick | `unstaffed`, the repo's `loop.json` now names a builder | → `ready` |
| tick, or any transition that frees WIP | oldest `ready`, active count < `wip_limit`, `chuck repo doctor`'s checks run and none misses (#168, "Doctor before assignment"), at least one builder in `loop.json` whose App passes the permission check in "Builders" | → `building` with the least-busy of those builders, `items.builder` set, `builder:<name>` label; no launch |
| tick, or any transition that frees WIP | oldest `ready`, active count < `wip_limit`, a doctor check misses, or doctor did not finish | stays `ready`, with no builder and no label; the repo's page names each miss, and a later tick that finds none assigns it |
| tick, or any transition that frees WIP | oldest `ready`, active count < `wip_limit`, no doctor check misses, an issue its approved body depends on is open or could not be read (#176, "Issues that wait for others") | stays `ready`, with no builder and no label; the next `ready` issue is looked at instead, and a later tick that finds them all closed assigns it |
| tick, or any transition that frees WIP | oldest `ready`, active count < `wip_limit`, no doctor check misses, no builder in `loop.json` passes the permission check (each fails it, or chuck cannot read its permissions) | → `needs-human` with each builder's reason: the permissions it holds, or the failed read |
| `pull_request.ready_for_review`, or `opened` not as a draft | every handoff check in "Builders" holds, issue `building` | issue → `in-pr`; PR item created → `review`, launch review |
| `pull_request.ready_for_review`, or `opened` not as a draft | a `self_start` builder; every other handoff check holds; the PR closes exactly one open issue that has no loop item; active count < `wip_limit` | issue item created → `in-pr`, PR item created → `review`, launch review (see "Self-started work") |
| `pull_request.ready_for_review` | every handoff check holds, PR `changes-requested`, rounds < `review_rounds` | → `review`, launch review |
| `pull_request.ready_for_review` | every handoff check holds, PR `changes-requested`, rounds ≥ `review_rounds` | → `needs-human` |
| clean review verdict or human approval | PR is a draft | → `changes-requested` for a fresh ready handoff, or `needs-human` without a builder; only a non-draft can proceed to merge |
| verdict review `posted`, `findings_count` > 0, a comment that is not clean | `review`, `reviewed_sha` = head | → `changes-requested`, convert PR to draft |
| verdict review `posted`, `findings_count` > 0, no comment (empty `comment_url`, as `pr-review` at a stop condition with nothing High) | `review`, `reviewed_sha` = head | as `findings_count` = 0, held: the builder has nothing to fix ("the review posted no comment of its own") |
| verdict review `posted`, `findings_count` > 0, comment says "No issues found at" the head | `review`, `reviewed_sha` = head | as `findings_count` = 0, held: the builder has nothing to fix, so the count is a hold ("the review counted N findings its comment does not list"). The prompt counts only findings that cleared `pr-review`'s confidence bar (any withheld at a stop condition included), so a clean comment normally comes with 0 |
| verdict review `posted`, `findings_count` = 0 | `review`, `reviewed_sha` = head, base = default branch = `runs.base_ref`, nothing holds it (see "Who can merge") | → `merging`; `chuck/loop` success on the head, enable auto-merge (direct merge if GitHub refuses auto-merge on a clean PR); while another PR is on dev, `chuck/loop` pending instead (see "States") |
| verdict review `posted`, `findings_count` = 0 | `review`, `reviewed_sha` = head, base = default branch = `runs.base_ref`, something holds it | → `awaiting-merge`; `chuck/loop` pending ("waiting for human approval: " and each hold) |
| verdict review `posted`, `findings_count` = 0 | `review`, `reviewed_sha` = head, base is not the default branch or not `runs.base_ref` | → `changes-requested`, convert PR to draft (`needs-human` with no builder); no `chuck/loop` status |
| verdict review `posted` | `review`, head moved since launch | → `changes-requested`, convert PR to draft |
| verdict review `failed`, or a run that ended with no verdict | `review` | → `needs-human` unless the revision moved (even if the push webhook has not arrived); then require a fresh builder handoff. A `failed` verdict may leave `reviewed_sha` empty when no review began; `posted` always names one |
| `pull_request.synchronize` by the item's builder | `review`, `awaiting-merge`, `merging`; current head not already handed off on this base | → `changes-requested`, convert PR to draft, disable auto-merge; no `chuck/loop` status on the new head |
| `pull_request.synchronize` by a human | draft PR with a builder in `review`, `changes-requested`, `awaiting-merge`, `merging` | → `changes-requested`, ask for a ready handoff instead of launching |
| `pull_request.synchronize` by a human | non-draft in `review`, `changes-requested`, `awaiting-merge`, `merging`; rounds < `review_rounds` | → `review`, launch review, disable auto-merge; `chuck/loop` pending on the new head |
| `pull_request.synchronize` by a human | same states, rounds ≥ `review_rounds` | → `needs-human`, disable auto-merge |
| `pull_request.synchronize` by any other sender | `review`, `awaiting-merge`, `merging` | → `needs-human`, "pushed by someone other than the builder or a human", disable auto-merge; no `chuck/loop` status on the new head. From `merging` the pushed head is remembered, so a later signed push by the builder or a human resolves the hold through a handoff or a review, never by restoring the withdrawn approval |
| any push or base change above | `awaiting-merge` or `needs-human`, and the repo is at `wip_limit` | cleanup is immediate (disable auto-merge, convert to draft), but the item goes to `needs-human` instead of taking an active slot; a human re-queues it when one frees |
| `pull_request.edited` with a base change, any sender | `review`, `awaiting-merge`, `merging`; live base differs from the accepted base | → `changes-requested`, convert PR to draft, disable auto-merge; from `merging`, fail `chuck/loop` on the approved commit |
| `pull_request_review` `approved` by a human, `pull_request.labeled loop:approve-merge` by a human, or dashboard Approve merge | `awaiting-merge`, PR open, approval for the head sha, head = reviewed sha, base = default branch = `runs.base_ref` | → `merging`; `chuck/loop` success on the head, enable auto-merge (direct merge if GitHub refuses auto-merge on a clean PR); while another PR is on dev, `chuck/loop` pending instead |
| the same approval | `awaiting-merge`, approval for the head sha, head = reviewed sha, base is not the default branch or not `runs.base_ref` (a missed `edited` delivery) | → `changes-requested`, convert PR to draft; no `chuck/loop` status |
| `pull_request.closed` merged | `merging` | → `merged` |
| `pull_request.closed` merged | `merging`, merge-only repo (`loop.json` has no `deploy` or `validate`) | PR and issue → `done`, keeping the approval; no deploy, validation, promotion or ratchet |
| `pull_request.closed` merged | any other PR state | PR and issue → `needs-human`, "merged outside the loop" |
| `pull_request.closed` not merged | any PR state | PR → `closed`; issue → `needs-human` |
| `workflow_run deploy-dev` success for the merge sha | `merged` | → `validating`, launch validate |
| `workflow_run deploy-dev` failure | `merged` | → `needs-human` |
| verdict validate | every `AC-n` in `items.criteria` reported and `pass`, every regression `pass`, `tested_sha` = deployed sha, no risk paths, `auto_promote` | → `promoting`, dispatch deploy-prod |
| verdict validate | criteria clear but risk path or `auto_promote` off | → `awaiting-prod-approval` |
| verdict validate | anything else, including `undetermined` | → `needs-human` |
| `pull_request.labeled loop:approve-prod` by a human, or dashboard Promote | `awaiting-prod-approval` | → `promoting`, dispatch deploy-prod |
| `workflow_run deploy-prod` success | `promoting` | PR → `done`; issue → `done`; ratchet issue if `ratchet` is on and the issue is not itself a ratchet issue; start next ready |
| `workflow_run deploy-prod` failure | `promoting` | → `needs-human` |
| tick, or a merge into the default branch (#172), with GitHub reporting the PR conflicts with its base (`mergeable` false, `mergeable_state` `dirty`) | `review`, `awaiting-merge`, `merging` | → `changes-requested`, convert PR to draft, disable auto-merge, destroy an open review run, and a `conflict_comment` naming the builder, the base and the head; from `merging`, fail `chuck/loop` on the approved commit; from `awaiting-merge` at the WIP limit, or with no builder, → `needs-human`. `mergeable` null (GitHub has not worked it out) and every other `mergeable_state` (`blocked`, `behind`, `unstable`, `clean`) change nothing |
| tick | `building` or `changes-requested` older than `stale_hours`, `nudged_at` unset | stays; mention the builder, set `nudged_at` |
| tick | `building` or `changes-requested`, `nudged_at` older than `stale_hours` | → `needs-human` |
| tick | `merging` waiting for its turn on dev, no other PR on dev, PR open and not a draft, head = reviewed sha, base = default branch = `runs.base_ref`; for a wait from a clean review, nothing holds it now (risk paths, `auto_merge`, a failed check) | stays; `chuck/loop` success on the head, enable auto-merge (#193) |
| tick | the same, a wait from a clean review, and one of those holds it now | → `awaiting-merge`, withdraw (fails the waited head), `chuck/loop` pending naming the holds |
| tick | any other active state older than `stale_hours` | → `needs-human` |
| `issues.labeled` or `issues.unlabeled` `builder:*` | | no transition; the tick puts the label back |
| dashboard Take it back (#184) | `building` issue | → `needs-human`, `escalated_from` `ready`, `builder:<name>` label removed; it holds no slot, so the next ready issue is assigned at once. It keeps its approval: Re-queue puts it back in `ready`, Close out ends it. A PR its builder opens meanwhile is not a handoff, since the issue is not `building`, and a later assignment does not pick it up: the builder marks it ready again (draft, then ready) |
| dashboard Re-queue | `needs-human`, no run still open (a stale tick leaves the Machine running; Cancel run first), WIP room when it goes back to a state that holds a slot (so Check it again on a merged PR, back to `validating`, never waits for one, #189; it waits for its turn on dev instead, #193) | → `escalated_from`, `nudged_at` cleared. From `intake`, `review` or `validating`: launch that stage. From `merging`: → `awaiting-merge` instead, since leaving `merging` withdrew the approval and it needs a fresh one. From `building` with no slot free: → `ready` instead, `builder:<name>` label removed, and the next slot takes it (#184). From any other state: nothing launched |
| dashboard Close out | `needs-human` | → `closed` |
| dashboard Cancel run | a run is open | destroy Machine, `error` verdict, then the verdict rules apply |
| anything else | | no transition; reason on the webhook row |

A handoff names the head SHA and base branch in the signed delivery. Both
must still match GitHub, including at manual launch, retry and verdict.
Review workers check out the accepted commit SHA, not a moving branch.
A human push on a draft waits for the builder to mark it ready. Delayed
builder or human pushes and base edits already covered by that handoff do nothing.

Leaving `merging` without merging withdraws approval with `failure` on the
original SHA and disables auto-merge. Re-queue from that escalation can
restore `pending` only on the same reviewed head and base, not for legacy
sweep findings. A GitHub review approval or approval label must postdate
entry to the current `awaiting-merge` gate, even on the same commit.

Any row that moves an item out of `review` without a review verdict (a
push, a retarget, a close) also ends its open review run in the same
commit and destroys its Machine, so a late verdict finds no open run and
does nothing, and the next handoff starts the only review.

`awaiting-approval` stays a human gate in every phase, for every issue that goes through intake (the one exception is a `self_start` builder's own PR, see "Self-started work"). It is where you
decide what gets built, and on a public repo it is what stops a stranger's
issue from spending credits.

### Effects and the executor

Effects are data. The executor commits the new state and the transition
row, then runs effects in order with chuck's App token, recording each
result on the row. It stops at the first failure; the next tick retries the
idempotent ones (labels, marker-checked comments, workflow dispatch). Merge
is retried only if the PR is still open and unmerged at the reviewed sha.
After three ticks without success the item escalates, except for withdrawal
of merge approval. That effect tries both the failure status on the original
commit and disabling auto-merge, even if one fails. It logs persistent
failure at three ticks and keeps retrying only unfinished steps, carrying
them to newer transitions even after closure. An older withdrawal must not
replace a newer gate on another PR for the same commit once chuck has
successfully written that gate's pending or success status.

`auto_advance: false` turns every `Launch` into `items.pending_stage`; the
dashboard shows a Run button, which submits a `RunStage` input. That is
the whole difference between phase 1 and phase 2.

### Gate checks

WIP, caps, duplicate events and "is this still a loop PR" happen inside
`Transition`, with counts supplied in `Facts`. There is no separate gate
job.

### Who can merge

A builder App carries contents and pull requests write, and a review
token pull requests write; between them that is enough to call the merge
API or push to the default branch. These things outside any prompt stop
that:

- A ruleset on the consumer's default branch (a Phase 0 prerequisite)
  requires a pull request, requires the repo's CI checks and the
  `chuck/loop` status, and lists no bypass actor but, at most, the
  repository admin role for pull requests only (the `chuck gate` that
  `chuck repo org-setup` makes, #114), so chuck's App is bound by it too.
- `chuck/loop` is a commit status that needs `statuses: write`. Worker
  tokens never have it, and a builder App must not (see "Builders").
  chuck sets it `success` on a clean review of the head only when nothing
  holds it, and otherwise only on a human merge approval of that head.
  Each hold is a fact code checks, never a model's confidence:
  `auto_merge` is off, the PR changes a risk path (or more files than
  GitHub lists), the review's comment is not chuck's App's, unedited
  (sha256 = `comment_sha256`), saying "No issues found at" the reviewed
  head (so a review that withheld findings at a stop condition, or posted
  none, holds), the review counted findings that clean comment does not
  list, the review did not run one of its skills, or a check on
  the head had already failed when the verdict arrived. After that,
  GitHub's auto-merge waits only for the checks the ruleset requires, so
  the ruleset must require every check that should block a merge. The
  pending status names every hold so the approver
  sees them. Risk paths also still gate promotion (`auto_promote`).
  `auto_merge` and the risk paths live in `loop.json`, itself a risk path
  owned in `CODEOWNERS`, so no builder or worker can loosen them. With
  `auto_merge` on, a review that wrongly reports no findings can merge a
  change outside the risk paths; that is the trade a repo makes by
  turning it on (Clark, 2026-12-14: a person approves only what is risky
  or held).
- The approval is a review approval or a `loop:approve-merge` label from
  a user in `humans`, or dashboard Approve merge, of the reviewed head.
  The label names no sha, so the tick replays it only when it was added
  after the PR reached `awaiting-merge`; one left from an earlier head
  approves nothing. Approval of any other sha is ignored. A new human push
  on a ready PR resets the status to pending and relaunches review below
  the round limit; at the limit it goes to `needs-human`. A draft waits
  for the builder to mark it ready instead. A push by anyone
  else leaves the new head with no `chuck/loop` status, so it cannot
  merge.
- chuck sets `chuck/loop` `success`, and enables auto-merge, only when
  the PR's base branch, read from GitHub at that moment, is the repo's
  default branch and is the base the review saw (`runs.base_ref`,
  recorded at launch). A PR retargeted after review gets no `success`
  and goes back to `changes-requested`.
- A status lives on a commit, not on a PR, so an approval must not
  outlive the PR it was given on. When an item leaves `merging` for any
  state but `merged` (or, in a merge-only repo, `done` on the merge, #89) (a
  push, a retarget, a close, an escalation), chuck
  sets `chuck/loop` failure ("approval withdrawn") on the sha it approved
  and disables auto-merge, so neither that PR nor a new one from the same
  commit can merge on it. Each tick checks an open `merging` PR against
  the recorded approval. A missed retarget gets the same base check. If
  the head moved without a matching delivery, chuck escalates instead of
  guessing who pushed. A later signed delivery from the assigned builder
  or a human for the latest live head can resolve this escalation. If WIP
  is full, retain the verified sender and SHA and recheck them on the tick.
  Approval records missing the base also escalate;
  a missing SHA leaves withdrawal visibly incomplete.
- `.claude/**` and `.github/**` are owned in `CODEOWNERS` and the ruleset
  requires code-owner review. This makes a human review of a `loop.json`
  change a GitHub rule rather than a chuck rule, so neither a worker nor a
  builder can flip `auto_promote` or its own `builders` entry on its own.

A merge that still arrives in a state other than `merging` escalates with
"merged outside the loop".

### Builders

Clark decided on 2026-12-10 (#73): **builders build, chuck delivers.**
A builder is a GitHub App outside chuck (Tinker first, other engineer
minions later) that writes code and opens pull requests on its own branch
prefix. chuck reviews, labels, comments, nudges, merges once a human
approves, then validates and promotes. **chuck never pushes code to a
builder's branch**: the builder is the only writer there, so the reviewer
never grades its own fix.

Build and sweep are removed, not kept for repos with no builder (Clark,
2026-12-10). A repo has builders when its `loop.json` names any
(`builders`, each one listed in `config/chuck.yaml`). An approved issue
in a repo that names none waits in `unstaffed`, and the dashboard names
the repo: that is the signal it needs a builder, and Clark decides
whether to stand one up (tracked in showmethebots/minions#59). Builders
started on Docket (Usher). chuck's own repo joined after the handoff ran
cleanly there (#136): Tinker builds it in the loop, and every PR there
still needs Clark's approval through `CODEOWNERS` until its gate is
flipped to chuck's.

#### Handoff

1. A human approves the issue (`loop:ready` or dashboard Approve), as
   today. `awaiting-approval` stays a human gate.
2. When WIP allows and no doctor check misses (below), chuck assigns a builder: the issue → `building` with
   `items.builder` set, and chuck's App adds `builder:<name>`. With more
   than one builder, chuck picks, of those whose permissions it has read
   and passed (see "Builders"), the one with the fewest active items in
   that repo, ties going to the first in `loop.json`. Doctor makes the same
   permission check on every builder `loop.json` names, so one refused
   builder holds the whole repo, as a miss on its page. Only when none
   passes just after doctor did does the issue escalate, with each
   builder's reason.
3. The builder opens a PR from a branch under its `branch_prefix`, says
   `Closes #<issue>` in the body, and makes it ready for review: a
   `ready_for_review` event, or `opened` when it was never a draft. That
   is the handoff. chuck creates the PR item in `review` and launches
   review; the issue → `in-pr`.
4. A review verdict with findings → `changes-requested`. The review run
   has already posted its findings comment; chuck converts the PR to a
   draft, so the builder's next "ready for review" is a fresh signal.
   When that comment instead says "No issues found at" the head, or the
   review posted no comment, the builder has nothing to fix: the PR is
   held for a human as in step 6 ("the review counted N findings its
   comment does not list", or "the review posted no comment of its own").
5. The builder pushes fixes and marks the PR ready again → `review`,
   launch review on the new head.
6. A review with no findings, when nothing holds the PR (see "Who can
   merge"), → step 8. When something holds it (a risk path, `auto_merge`
   off, a review comment that does not say "No issues found", a finding
   counted that the clean comment does not list, a review skill not run,
   a check already failed) → `awaiting-merge`,
   `chuck/loop` pending ("waiting for human approval", naming each hold).
7. Only for a held PR: a human approves that exact head.
8. chuck sets `chuck/loop` success on that head and merges (`merging`,
   enable auto-merge or merge directly). Validate and promote run as
   before, with prod approval as configured.

Steps 4 and 5 repeat until `review_rounds` reviews have run; a handoff
past that → `needs-human`. A builder that leaves `building` or
`changes-requested` past `stale_hours` gets one nudge (a comment on the
PR, or on the issue before there is a PR, naming its `builder:<name>`
label) and `items.nudged_at` is set; still quiet another `stale_hours`
later → `needs-human`. The nudge changes no state: it records the
mention and `nudged_at` on a transition row whose from and to state are
the same. Any change of state clears `nudged_at`.

#### Self-started work (#89)

A builder entry with `self_start: true` may open a PR for an issue chuck
never assigned it. When its PR passes every other handoff check (sender
and author are the builder, branch under its prefix, same repo, base is
the default branch, `Closes #n` in the body), closes exactly one issue
and that issue is open, is a real issue and has no loop item, chuck
creates the issue item in `in-pr` and the PR item in `review` in one
change, both with `items.builder` set, and launches review. The WIP limit
applies as for any review (past it the handoff is skipped, and the builder
marks the PR ready again when a slot frees), and so do the spend caps. A
PR closing more than one issue, or an issue already in the loop, takes the
ordinary handoff. A builder without the flag keeps today's rule.

The repo's `loop.json` must name the builder (`builders`), and chuck must have read the builder's App permissions and passed them (the check "Builders" describes for assignment): with no assignment to stand on, these are what stop an App that is installed on a repo from skipping its approval gate.

Where the repo has `validate`, the issue must also have `AC-n` lines (validate checks every one after the merge, and an issue with none could never pass); otherwise the handoff is skipped with that reason. A merge-only repo (#89) needs none.

This skips the `awaiting-approval` gate for that builder's work, so the
flag is only for an App whose key nobody else can reach: for Claude the
approval is Clark asking in chat, and `smtb-claude`'s key never leaves his
own machine. An App that anyone else can use (a shared builder App) must
not have it. The review prompt applies the test-name rule (Provenance,
under The ratchet) only when the issue has `AC-n` lines; for a self-started
issue, Context says "Issue criteria: none" and the rule is off.

#### Trust, by author only

A builder's text never becomes an instruction to chuck. What counts is
who did something, by numeric GitHub id, never what a PR or comment says.

- **Assignment lives in `items.builder`, not in the label.** chuck reads
  its own record. A `builder:*` label added or removed by anyone, chuck's
  App included, is not an input; the tick repairs label drift as it does
  for `loop:*`.
- **A handoff counts only when all of these hold**, checked in
  `Transition` from the webhook and `Facts`: (a `self_start` builder is the one exception to the issue being `building` and assigned: see "Self-started work") the sender id is the bot id
  of a builder in `config/chuck.yaml` (when one App carries several
  builders, the one whose `branch_prefix` holds the PR's head branch);
  that builder is the one in
  `items.builder` for the issue; the issue is in `building` (first
  handoff) or its PR is in `changes-requested` (later rounds); the PR's
  head branch is under that builder's `branch_prefix` and in the same
  repo, not a fork; the PR's base branch is the repo's default branch;
  and the PR's author is that same builder. The
  `Closes #n` line only says which issue the PR claims; the assignment
  check is what makes it count. A second PR for an issue that is already
  `in-pr` is ignored with a reason.
- **A builder is never a human.** Its `bot_id` may not appear in `humans`
  (validation refuses it), so its review approvals, labels and comments
  approve nothing and never reach a prompt. Review prompts carry feedback
  from `humans` only (see "Trusted text").
- **A push by the builder is not a handoff.** `synchronize` from the
  builder for a new head in `review`, `awaiting-merge` or `merging` → `changes-requested`,
  PR to draft, "head moved; mark ready when done". No `chuck/loop` status
  is set on the new head, so it cannot merge. A review verdict whose
  `reviewed_sha` is no longer the head → `changes-requested` the same way.
  A new human push on a ready PR → `review` below the round limit,
  `needs-human` at it. On a draft, wait for the builder's ready event.
  A push by anyone else
  (another App, or a user not in `humans`) → `needs-human`, auto-merge
  off and no `chuck/loop` status on the new head, rather than waiting out
  `stale_hours`.
- **A conflict goes back to the builder.** GitHub fires no event when a
  PR starts to conflict with its base, and auto-merge then waits forever,
  so chuck reads `mergeable` for each PR in `review`, `awaiting-merge` or
  `merging` on every tick and after any merge into the default branch.
  `mergeable` false with `mergeable_state` `dirty` sends the PR back as a
  builder's push does (auto-merge off, draft, and from `merging` the
  approval withdrawn), with one comment telling `builder:<name>` to merge
  the base in, push and mark it ready; the comment says an approval was
  withdrawn only when the PR left `merging`. The comment is fixed words, the builder's name, the head's
  short sha and the base only when it is a plain branch name; it never
  quotes GitHub. Unknown (null) waits for the next read. What comes back
  is a new head, so it is reviewed again and a risk path needs a fresh
  approval.
- **A retarget is not a handoff either.** A review covers the diff
  against the base it saw, so a builder could open a PR from a branch
  that already holds unreviewed commits against another branch of its
  own, pass review on the small diff, then point the PR at the default
  branch with the same head. `pull_request.edited` with a base change,
  by any sender, when the live base still differs from the accepted base
  in `review`, `awaiting-merge` or `merging` →
  `changes-requested`, PR to draft, "base changed; mark ready when done".
  The next handoff must pass every check above, the base check included,
  and the merge rule in "Who can merge" re-checks the base as well.
- **`chuck/loop` stays chuck's alone.** A builder is a third-party App
  with contents and pull requests write on the repo, so "worker tokens
  never carry `statuses`" does not cover every writer. Two controls cover
  the builder, both prerequisites before a repo names one:
  - The ruleset's required `chuck/loop` check is pinned to chuck's App
    as its expected source, so a status or check run named `chuck/loop`
    from any other App or user does not satisfy it.
  - A builder App holds no `statuses` write, no `checks` write, no `actions`
    write, no `workflows`, no `administration`, no
    `organization_administration` write, no `repository_custom_properties`
    write and no `organization_custom_properties`, and is not a bypass
    actor on any ruleset. `actions` write would let it dispatch
    `deploy-prod` with its own unreviewed head as `sha`, `workflows` would
    let it push a workflow that runs with the repo's secrets,
    `organization_administration` write would let it edit the org rulesets
    that guard the repo, and the custom-property permissions would let it
    change the property an org ruleset targets the repo by. Before
    it assigns a builder, chuck reads that App's permissions from GitHub's
    App endpoint (by the login of its `bot_id`, with chuck's own installation
    token, which also reads a private App in the same org) and refuses one
    that asks for any of them. Doctor makes this check first, on every
    builder the repo names, and a refusal there holds the repo's ready
    issues (#168, below). Behind it, chuck checks again as it assigns: it
    passes over a refused builder for another listed one that passed, and
    when none passes it escalates the issue with each builder's reason. A read that fails, including a 404, is a refusal too: chuck assigns only a builder
    whose permissions it has seen. A read that fails with a 5xx, a rate
    limit or no answer is retried twice within the input (a timeout is
    not), and one that still fails is trusted for 2 minutes, not 15.
- **Doctor before assignment (#168).** Before chuck gives an issue to a
  builder it runs `chuck repo doctor`'s checks on the repo with its own
  App's token, and gives out nothing there while one misses: approved
  issues wait in `ready`, no person has to press anything, and the first
  tick that finds no miss assigns them. Work already given out keeps its
  state. A row doctor leaves to a person (`review`) holds nothing. What
  only Secrets, Environments or Administration access can read (the
  secrets, the default token scope a job without `permissions` gets, a
  ruleset's bypass list) is `not checked` and holds nothing either, since
  chuck's App never has that access. The first two are that only on GitHub's
  own words for a missing permission, and a bypass list only when GitHub
  leaves it out of a ruleset it did return. Any other read that fails is a
  miss until a later tick reads it. A tick runs the checks once for each repo whose
  `loop.json` names a builder; any other input reuses a result up to 2
  minutes old. `/r/{owner}/{repo}` shows the last run. Starting a
  `self_start` builder's own PR is not an assignment and does not wait on it.
- **Issues that wait for others (#176).** `Depends on` at the start of a
  line in an issue's body names the issues of the same repo that must be
  closed before chuck gives it to a builder; intake writes one where a part
  of a plan needs another first. The issues are on that line, on the lines
  its sentence wraps on to and in the list right below it, or in the section
  when it is a heading that names none, each as `#N`, `GH-N`, "issue N",
  this repo's `owner/name#N` or a link. On each line only the first sentence
  counts, up to the word "blocks", and a later one that opens with an issue.
  These hold the issue until a person fixes the text: a `Depends on:` whose
  words name no issue, another repo's issue, a bare number, a range, a line
  that may or may not go on, more than 20 issues or `Depends on` lines, one
  inside an HTML comment, which whoever approved did not see, and one that
  names only the issue's own plan. "None" holds nothing. chuck reads the
  body as approved, so a later edit neither holds nor frees an issue:
  Withdraw approval, fix the line and approve again. It asks GitHub on every
  input that could assign, so a merge that closes the last one frees the
  issue by the next tick. Closed for any reason counts. A plan whose
  approach was approved stays open on GitHub, so it counts once every one of
  its parts is closed. A part never waits for its own plan, which cannot end
  before it, unless that plan has criteria of its own, which come first:
  only the other issues it names hold it. chuck stops at the first open one
  and spends at most 20 seconds of an input on these reads. One that is
  open, missing or unreadable holds the issue, and the issues behind it go
  first. Two that name each other both wait; the dashboard's Moving tab and
  the issue's page say what an issue waits for. chuck has no roll-ups: work
  stacked in one is not given out by chuck, so it orders its own pieces.
- **No App approval counts.** chuck and its workers never post an
  `APPROVE` review, and a builder's approval is not a human's (its
  `bot_id` may not be in `humans`). A ruleset cannot say whose approval
  counts, so a consumer's ruleset requires no approving reviews beyond
  code-owner review of `.claude/**` and `.github/**`, whose owner is a
  person. The merge gate is the `chuck/loop` check, which turns `success`
  on a clean review that nothing holds, or on a human approval.

The new effects are `convert_to_draft` (GraphQL
`convertPullRequestToDraft`) and `disable_auto_merge` (GraphQL
`disablePullRequestAutoMerge`), both safe to run twice. `conflict_comment`
(#172) posts once per transition, by its marker, like a mention.

## The ratchet

Every criterion the validator passes becomes a permanent end-to-end test.

1. The validator's Playwright scripts under `evidence/` are stored with
   the run, not only the screenshots.
2. On `done`, if `ratchet` is on and the item has no `ratchet_of`, the
   `OpenRatchetIssue` effect opens "Add e2e coverage for #N" in the same
   repo, listing each passed `AC-n` with its script attached, labels it
   `loop:intake`, inserts its item in `intake` with `ratchet_of = N`, and
   launches intake exactly as Start intake would (under `auto_advance:
   false` that is a pending stage). The label is a mirror; the item does
   not depend on the label webhook, which only trusts humans. Its criteria
   are mechanical: the suite includes a test named `#N AC-n` and it passes
   against `BASE_URL`. A ratchet issue reaching `done` opens nothing.
3. The builder turns the scripts into tests in the repo's own e2e suite,
   and the item runs the whole loop. Validate on this item is the suite
   passing in dev.
4. Those tests run in every later validator's regression step
   (`validate.e2e_command`).

Keeping the suite coherent:

- **Provenance.** A test that proves a criterion is named `#N AC-n: ...`,
  and one that proves none is named `#N: ...`. A test with neither, or one
  that proves a criterion and does not name it, is a review finding. Only a
  `#N AC-n` test can be the target of a `Supersedes` line.
- **Intake checks for conflicts.** chuck passes the suite's test names
  into the intake prompt. A new criterion that contradicts an existing
  test gets a `Supersedes: #N AC-n` line under it in the issue, which you
  see at `awaiting-approval`. chuck checks every `Supersedes` target
  exists.
- **The builder retires what the issue supersedes** in the same PR. If it
  forgets, the suite fails in validation and the item escalates.
- **Removal goes through the loop.** A removal issue supersedes the
  feature's tests. Nothing in the suite changes outside the loop.
- Flaky tests surface as `undetermined` regressions, which escalate
  rather than fail. Flaky-test count is a metric.

Criteria that escalated never reach `done` through the validator, so
there is nothing to ratchet for them.

## Workers

### Launch

1. Insert the `runs` row with `deadline_at` = now + the stage's wall
   clock; generate a 32-byte run token; store its hash.
2. Create a Machine in the `chuck-workers` Fly app (separate from `chuck`
   so workers never share chuck's volume or secrets and survive chuck's
   deploys), `auto_destroy: true`, `restart: no`. Env: `CHUCK_URL`,
   `CHUCK_RUN_ID`, `CHUCK_RUN_TOKEN`. Nothing else: the Machine config is
   readable by anything holding the workers app token, so the only secret
   in it is the run token, which authorises one run and dies with it.
   Everything else comes from the spec endpoint.
3. Machine size per stage from `loop.json` `machines`.

Before any launch chuck checks spend against `config/chuck.yaml`; at the
cap the item goes to `needs-human` with reason "budget". A stage whose
model has no `spend.prices` entry escalates instead of launching, since
its usage could not be priced.

### In the Machine

`chuck-worker` is the image entrypoint.

1. `GET /api/runs/{id}/spec` with the run token: repo, ref, issue, PR,
   attempt, sha, stage, prompt, schema, model, max turns, deadline, and
   for validate `DEV_URL` plus the repo's test credentials from the Fly
   secret `LOOP_ENV_<owner>_<repo>`. The prompt never passes through the
   Machines API.

   Then, still as root, it confines egress (#62) to the spec's `egress`
   allowlist (base GitHub hosts, chuck's host, validate's dev URL host,
   and the repo's `loop.json` `egress`). It creates a network namespace
   with only a loopback, sets `no_new_privs` on the thread that starts
   commands in it, and serves the allowlist proxy on the namespace's
   `127.0.0.1` while the proxy dials out from the root namespace and
   resolves names itself. The proxy refuses to connect to a private
   address (10/8, 172.16/12, 192.168/16, fc00::/7), to 100.64/10 and to
   any address of the Machine's own interfaces, whatever name resolves
   there and report-only or not (#68). The one exception is the addresses
   `CHUCK_URL`'s host has at that moment, for a chuck in local
   development, each named in the log; so a repo whose `dev_url` is on a
   private address cannot be validated by a confined worker. It then
   closes Fly's API socket (`/.fly/api`, mode `0700`), which a network
   namespace does not block, drops the whole process to the image's
   `worker` user, and fails the run unless connecting to that socket is
   now refused. Every command after this (git, `validate.setup`,
   claude and anything they start) runs in the namespace with
   `HTTPS_PROXY` set, so it can reach only the proxy and has no resolver.
   The proxy is report-only at first (Clark's decision 3 on #62): a host
   off the list is let through and logged to the verdict's log tail and,
   for validate, `evidence/egress.log`, so it can be assessed and added
   to the repo's `egress` if it belongs there. If confinement fails the
   run posts an error verdict and starts nothing.
2. `GET /api/runs/{id}/token` for a GitHub token, written to a file that
   git's credential helper and `gh`'s hosts file read. `chuck-worker`
   refreshes it every 45 minutes, so a call in minute 80 of a long run
   uses a token minted in minute 45. Validate runs get a read-only token.
3. Clone the repo at the ref; exclude `evidence/` and both token files
   from git. For validate, run `validate.setup` (if any) under `bash -c`
   as the image's non-root user, with the repo's test credentials,
   `DEV_URL` and `BASE_URL`, for at most half the time left. The run
   token is left out of its environment. `chuck-worker` cannot be read
   through `/proc`, since it dropped from root to `worker`, but anything
   setup leaves running (a dev server, say) is the same user as claude
   and can read the token from claude's environment once it starts, so this is a tidiness measure, not a boundary. Its output goes to `evidence/setup.log`, and a line on how
   it ended is added to the prompt. A failed setup does not fail the run;
   claude reports what it cannot run as `undetermined`. Validate's tools
   below cannot run a setup command, and setup has no root, so it cannot
   use `--with-deps` (the image has Chromium's system libraries).
4. Run `claude -p` with `--json-schema`, `--model`, `--max-turns`,
   `--output-format json`, `ANTHROPIC_BASE_URL` pointing at chuck's proxy
   for this run and `ANTHROPIC_API_KEY` set to the run token; for
   validate, `--allowedTools` limited to read, write under `evidence/`,
   `Bash(npx playwright:*)`, `Bash(node:*)`, `Bash(curl:*)`, and
   `BASE_URL` set to the dev URL, so `validate.e2e_command` must start
   with `npx playwright` or `node`. Tee output to a log.
5. Five minutes before the deadline, if `claude` is still running:
   SIGTERM it. The verdict is then `error` with reason `timeout`. The worker enforces its own
   deadline because a Machine destroyed from outside gets no grace period
   and Fly's default stop signal is SIGINT.
6. `POST /api/runs/{id}/verdict`: structured output, Claude Code's usage
   block, exit code, last 64 KB of log, and for validate a tar of
   `evidence/` (20 MB cap). Retries for 10 minutes with backoff, which
   covers a chuck deploy.
7. Exit; `auto_destroy` removes the Machine.

### Back in chuck

- A run is `launching` until its worker first fetches its spec, which is
  the proof the Machine started; the token and verdict endpoints refuse a
  run that is not yet `running`. A Machine that has not fetched its spec
  ten minutes after launch failed to start.
- The verdict endpoint accepts one post per run, only while `running`,
  only with the matching token hash. The post is `multipart/form-data`: a
  `verdict` JSON part first (structured output or the worker's own error,
  exit code, duration, log tail), then for validate an optional
  `evidence` tar. A post after the run ended gets 409, which tells the
  worker's retry loop to stop. It validates against the stage
  schema again. Then it feeds a `Verdict` input to the loop.
- A watcher polls the Machines API every 30 s for `running` rows. Machine
  gone without a verdict → `failed`, `error` verdict. Ten minutes past
  `deadline_at` with no verdict (the worker's own deadline has failed) →
  stop the Machine with `signal: SIGTERM, timeout: 60s`, then destroy,
  `timed_out`, `error` verdict. On boot the watcher resumes every
  `running` row.
- Wall clock: `limits.wall_clock` per stage in `loop.json` (defaults:
  validate 60m, others 30m), under an absolute ceiling in
  `config/chuck.yaml` (4h). Run duration per stage and timeout count are
  dashboard metrics.
- Credit exhaustion: the proxy sees Claude's error directly. chuck marks
  the run `failed` with reason `credits`, sets `api_key_exhausted_until`,
  and relaunches the same stage on the OAuth token as the same attempt.
  Out of credit balance (402 `billing_error`, or the 400 "Your credit
  balance is too low") retries the key a day later: purchased credits
  return only with a purchase and plan credits on the plan's billing day,
  so chuck does not guess the day. A spend limit (the 429
  `enforced_spend_limit_reached`, which has no `retry-after`, or the 400
  "You have reached your specified ... usage limits") retries it at 00:00
  UTC on the 1st of next month, when the tier's cap resets.
- Running workers keep their image through a chuck deploy; `runs.image`
  records which ran.

### The Claude proxy

Workers never hold a Claude credential. `ANTHROPIC_BASE_URL` in the
worker points at `/api/runs/{id}/anthropic/` on chuck, and the
`ANTHROPIC_API_KEY` the worker sends is its run token. chuck checks the
token hash and that the run is `running`, replaces the auth header with
the credential chosen for the run (`x-api-key` for the Console key,
`Authorization: Bearer` for the OAuth token), forwards the request to
`api.anthropic.com`, streams the response back, and records usage from
the response for `spend`. Only `POST v1/messages` and
`v1/messages/count_tokens` are forwarded; anything else gets 404, since a
batch or file call is billed outside any response the proxy can read.
The request body is read whole first (413 over 32 MiB, the API's own
limit) to check its `max_tokens`, under a read deadline that is cleared
once the body is in, so a long stream is never cut off. The bodies held
at once are bounded (64 MiB overall, half of it per run); a request past
that gets 429 with `Retry-After`, so a worker cannot run chuck out of
memory. A `v1/messages` request must carry a positive
`max_tokens`; a response that ends without its final usage (a dropped
connection, or a worker hanging up) is charged that ceiling as output, or
the estimate from its streamed deltas if higher. A call written upstream
that fails before any response is charged `max_tokens` as output and
one input token per 4 bytes of its body, at the dearest listed price.
So cutting a call short never makes it free. A credential a prompt-injected worker exfiltrates is
therefore the run token, which stops working at the verdict. The proxy
is a `httputil.ReverseProxy` with streaming on; with `wip_limit: 1` the
traffic is at most one review session's and, since merges take turns on
dev (#193), one validate session's, besides any intake runs. The run page shows requests and tokens through
the proxy.

### Trusted text

Every prompt carries text chuck does not control: issue bodies, comments,
review threads, the repo's files. On a public repo anyone can add a
comment to a loop PR. So chuck decides whose feedback counts before it
builds a prompt, and the prompt never sees the rest:

- Review receives review comments, PR comments and issue comments only
  from users in `humans`. It gets no App text and no builder text: every
  worker posts as chuck's App, so an earlier review's comment would carry
  one worker's text into the next, and each review is a fresh look at the
  head. A human's comment counts only while every edit to it was made by
  its author, by numeric id from GitHub's edit history: a builder holds
  issues and pull requests write, which lets it edit anyone's comment,
  and an edited comment would carry its text into review under a human's
  name. Everything else is omitted from the prompt and listed on the item
  page as "ignored feedback" with the author.
- `issues.labeled` and `pull_request.labeled` transition only when the
  sender is in `humans`. For `pull_request.synchronize`, a human can start
  a review, the item's builder goes back to draft, and any other sender
  escalates an active review or merge to `needs-human`, as the table says.
- The issue body itself is read by intake whoever wrote it; that is what
  `awaiting-approval` is for.
- Intake's context lists the dashboard answers chuck recorded (#134):
  each one a person in `humans` sent with Send my answer and chuck wrote
  to the issue as them, fenced as data, oldest first. Intake follows them
  over the body. An `## Answer from` heading in the body that is not one
  of them is body text and overrides nothing. Answers on a plan's parent
  (#169) are feedback on the plan, offered only while none of its parts is
  past approval: intake edits its existing sub-issues in place, opens new
  ones only for new pieces, closes one the answers drop, and leaves one
  already approved (a `loop:` label past `awaiting-approval`) as it is. Until it reports again, the plan's parts waiting for approval ask
  nothing on the dashboard (no card, Approve criteria or Approve all, and
  Approve criteria is refused), known by the split chuck last accepted.
- After approval, the criteria are the snapshot in `items.criteria`, not
  the live issue. A builder holds issues write, so it could edit the
  approved issue's `AC-n` lines, and validate's verdict decides whether a
  change reaches prod. Review and validate prompts get the snapshot, and
  the validate row checks every `AC-n` in it. An edit to the issue after
  approval changes nothing in the loop; the item page flags that the
  issue differs from what was approved. Changing approved criteria is not
  built: a closed item cannot run intake again. A missed `loop:ready` label
  is replayed by the tick, from the body it reads then, only if the body
  has not been edited since the label. An item with no recorded approval (one
  approved before chuck recorded the body, or a self-started issue) is
  read from the live issue. The item page does not yet render the snapshot
  or flag a difference.
- The builder reads the review's findings comment on the PR. Which
  comments a builder trusts is the builder's own rule (minions#58), not
  chuck's.

This is filtering in code, not an instruction in the prompt.

### Prompts

The Notion spec's intake, review and validate prompts (build's and
sweep's are removed with their stages), embedded in chuck, with the
Context block appended as `prep.sh` did, plus: the `Supersedes`
convention for intake; the suite's test names in intake's context; the
recorded dashboard answers in intake's context (#134); and intake's
optional `try_it` (#179), one to three sentences on what a person can go
and try once the work ships, empty unless there is a page, screen or
command they can open and use (fixes, small tweaks, internal changes, an
API nothing calls yet get none) and, on a plan's parent, what the
whole plan lets them do. Optional in the schema, so a verdict from a
worker launched before it existed still parses.
Retiring every test a `Supersedes` line names is the builder's job, and
review checks it. Promoting intake and validate into skills waits until
they have been tuned on real runs.

### Local testing

`chuck-worker` runs on a laptop with `CHUCK_URL` pointing at a local
chuck. `internal/worker` has a `Launcher` interface: `Fly`, `Local`
(execs the binary) and a fake for tests.

## Dashboard and web layer

### Auth

- A signed-out page request goes to `/signin` (#177): fixed text with no
  data, the home screen icon and manifest tags, and a link to `/login`.
  iOS reads a page's title and icon without the session cookie, so a
  redirect straight to GitHub showed GitHub's icon on the home screen.
- `/login` redirects to GitHub with no scopes, a random `state` in a
  10-minute cookie, and PKCE.
- `/oauth/callback` checks `state`, exchanges the code, reads
  `GET /user`, compares the numeric id against `humans`. Unknown: 403,
  nothing stored. Known: a `sessions` row and a `Secure; HttpOnly;
  SameSite=Lax` cookie with the session id, 7-day sliding expiry.
- Approve criteria is a step-up (#104): its `POST` stores the pending
  approval in memory under a fresh `state` (bound to the session that
  pressed, in the `__Host-chuck_stepup` cookie) and redirects to GitHub's
  authorize page with PKCE and `login` set to the session's user, which
  comes straight back for a person already signed in. `/oauth/callback`
  with that cookie finishes it instead of logging in: same browser, same
  live session, and `GET /user` must name the same id. The user token
  adds `loop:ready` to the issue, is revoked, and only then is the
  approval applied as the session's user. It is never stored or logged.
  `PageCSP`'s `form-action` names `https://github.com`, since browsers
  apply it to the redirect a form's `POST` follows.
- The answer form (#163) is Send my answer for intake's questions: each
  question is a set of choices (its lettered options, intake's
  recommendation when it names none of them, Yes and No for a plain
  yes/no question, and Something else with a box; an open-ended question
  with none of those is only a box to type in), the recommended one
  picked already, and one Send my answers answers them all. The form
  sends the fingerprint of the questions it showed, each question's
  choice and the person's own words; chuck rebuilds the answer from its
  stored intake verdict (`Q<n>:` the question, `A:` the choice or the
  words, which win when both are sent; a question with neither is written
  as skipped), and refuses it with nothing sent if the fingerprint is not
  the questions' at the press or after the sign-in.
- Send my answer (#134) is the same step-up: the pending answer is held
  under the same cookie, and once `GET /user` names the same id chuck
  checks again that the issue still takes an answer (nothing is written
  if it moved on during the sign-in), reads the body with the user token,
  appends the answer under `## Answer from <login> (chuck dashboard)`,
  writes it back, revokes the token, records the answer in `answers`, and
  only then sends the issue back to intake as the person. Intake's Context
  lists the recorded answers, oldest first, as the ones it follows; an
  answer heading in the body that is not one of them is body text. If the table refuses that, the page says the
  answer is on the issue but intake did not run.
- Send back with feedback (#154) is the same step-up for a PR held in
  `awaiting-merge` with a builder: once `GET /user` names the same id,
  chuck checks again that the PR is still held, in the same hold, with a
  builder (nothing is posted if it moved on during the sign-in), posts
  the feedback on the PR as the person, revokes the token, and only then
  sends the PR back to its builder as them. The builder reads the comment
  by its author, a person in `humans`, never by its heading. If the table
  refuses that, the page says the feedback is on the PR but the PR did not
  go back.
- Approve merge (#161) is the same step-up for a PR held in
  `awaiting-merge`: the pending press names the reviewed head the card
  showed, and once `GET /user` names the same id chuck checks again that
  the PR is still in the same hold with that reviewed head, and reads
  the PR from GitHub with the user token to see it open on that head
  (nothing is submitted if it moved on during the sign-in), submits the person's
  approving review with `commit_id` set to that head, revokes the token,
  and only then applies `approve_merge` as them. A chuck-gated repo's
  `CODEOWNERS` gives every risk path to a person, and GitHub requires that
  person's own review there whatever `chuck/loop` says, so a press that
  only set `chuck/loop` left such a PR blocked. If GitHub refuses the
  review nothing is applied; if the table refuses the approval, the page
  says the review is on the PR but chuck did not approve the merge.
- A setup apply from the dashboard is a step-up of the same shape (#114),
  to the `chuck-setup` App instead of chuck's: the pending apply is held
  in memory under its own cookie, `__Host-chuck_setup`, `/oauth/callback`
  takes it only from the session that pressed, and it runs only if
  `GET /user` names that person. The token is revoked when the apply ends.
  The apply does not stop with the request; it stops after 5 minutes or
  when chuck shuts down. The Repos page's Refresh is one (#140). chuck has no
  passkey of its own: the step-up is GitHub's sign-in.
- Every mutating route is `POST`, checks the session's CSRF token from a
  hidden field, records `actor`. `/logout` revokes. Failed logins are
  logged with IP; the callback is rate-limited to 10 a minute per client (an IPv4
  address or an IPv6 /64) and 60 a minute overall, counted once the state
  matches its cookie.
- The transition table refuses an action that does not apply to the
  current state, so a stale page can never double-launch. The page the
  press returns to says why in words and what to do instead (#189): the
  notice is worked out from the refusal when it happens and held in
  memory for 15 minutes for the person who pressed, under a random token
  the redirect carries (`?refused=<token>`, at most 256 held). The URL
  carries no text, so no link can put words on chuck's page; an unknown,
  expired or someone else's token shows the plain notice. At a WIP limit
  it names the items holding the slots.
- Evidence is worker-supplied content from a browser that ran the PR's
  own code, so chuck never trusts `evidence.content_type`. It sniffs the
  bytes and serves inline only `image/png`, `image/jpeg`, `image/webp`
  and `text/plain`; anything else, including SVG and HTML, is served as
  `application/octet-stream` with `Content-Disposition: attachment`.
  Every response carries `X-Content-Type-Options: nosniff`, and every
  page a `Content-Security-Policy` of `default-src 'self'` with no inline
  script, which is why the one script lives under `/static/`.

### Pages

`html/template`, one layout, one stylesheet with the Show Me The Bots
tokens (ink, paper, hot, volt, Inter Display for titles, mono for state
names and SHAs, the pop shadow on the one card that needs attention), one
small script for confirm steps, refresh (held while the reader has
something open or typed) and the light or dark switch, that every page
works without. Light and dark from the same tokens: dark follows the
device unless the header's switch chose.

| Route | Shows | Actions |
|---|---|---|
| `/` | The inbox (#132), built for a phone first. Needs you: one card per decision in an enabled repo (a merge waiting on a person, a plan to approve, criteria to approve, an escalation, a production deploy, a held stage run), closest to shipping first, each with its kind, a link to chuck's page, how long it has waited, its title as the loudest thing on it, why it is the person's (the hold or escalation reason, or what approving does), chuck's numbers, chuck's intake summaries and reasons laid out to read on every page (#165: their paragraphs and `- ` or `1. ` list items kept, backticked text as code, cut at a word past 6,000 characters, and past about 600 the rest behind Show all), chuck's questions in full and laid out to read (#153: each question numbered and in bold, what it says around it in plain text, its lettered options as a list with the recommended one marked, the recommendation called out and backticked text as code, cut from intake's own words by their shape and shown whole when they have none; a held merge's holds one per line), details folded away, and under each button one line on what pressing it does. The parts of a plan that Approve all takes are shown only inside the plan; a part it leaves out has a card of its own that says why. A plan whose every part is past approval is not an ask: it is a Close plan row below the cards. Queued work is never an ask, so no card offers Withdraw approval. Try it (#179), after every decision: shipped work worth the person's own look, finished in the last 14 days and not yet pressed, as intake's `try_it` and the work's PR or parts. That is an issue at `done` whose intake wrote a `try_it`, or a plan whose intake wrote one and whose parent and every part finished with at least one shipped; with no `try_it` there is no card (a card with nothing to open is noise, #179), and a part of a plan has no card of its own. A criteria or plan card waiting for approval, and the item page, show the `try_it` too, so the person can correct it with Send my answer before anything is built. Moving: items in flight by group (being read, building, in review, shipping, queued, needs a builder), with their open run. Done: the newest finished items. On a wide window (#151) the cards, Moving's groups and Done's items flow into as many columns as fit, in the same order; a phone gets one column. Read-only repos ask nothing. A pull request's card, and its item page, say what the PR is (#185): one sentence on where it stands built from chuck's own facts (the raw reason folded under Details), each criterion and regression of the verdict of its newest validate run (none when that run ended without one: the card says it did not finish) with the criterion's text from `items.criteria`, its result in words and the checker's note, those that passed folded, and a link to that run; chuck's newest posted review (how many findings it counted, never called clean, at which head, linked to its comment only when the link points into that PR on GitHub); the issue it builds by title; its size (lines added and removed, files, commits); and its description, the builder's words labeled as theirs, without HTML comments or lines that only close an issue. Description and size are read with its title (`items.pr_*`, display only). The intake summary of the issue it builds is not on it. | The buttons the item and repo pages offer for that item, but Withdraw approval; Approve merge on the merge card; Send my answer (#134) on a criteria card that is not a plan's parent and on an issue intake escalated, a text box of up to 2,000 characters, which on an issue intake escalated with questions is the answer form (#163): a choice to tap per question, the recommended one picked already, Something else, a box to type in for an open-ended question, a note and one Send my answers; Send feedback (#169) on a plan's card while none of its parts is past approval, the same box, onto the parent; Send back with feedback (#154) on a merge card whose PR has a builder, a text box of the same size; I checked it and Skip on a Try it card (#179), which only record the press in `tryouts` and clear the card, refused unless the item has that card right now, and a link that opens a follow-up issue on GitHub |
| `/repos` | Repos: enabled or read-only, config status, active and queued counts, open escalations, month spend. Repos with `unstaffed` items, named as needing a builder. Running jobs with elapsed time. Each repo's `merge-gate` value, its builder from `loop.json` (or none), doctor's last overall result (`pass`, `miss` or `review`; a repo never checked or not readable says so) and how long ago it was read (#140), from what the signed-in person's last Refresh saved, repos chuck does not know included. | Cancel run; Refresh (a `chuck-setup` sign-in that reads every repo it can see and saves the results, then revokes the token; no button without setup configured) |
| `/repos/{owner}/{repo}/doctor` | Doctor's full table from the person's last Refresh: each check, its status, its detail and, for a miss or review, who can fix it. | none |
| `/repos/{owner}/{repo}/setup`, then `/setup/plan` and `/setup/result` | Set up (#141, #142): the form, prefilled from the person's last Refresh; then the plan, every file, label and setting that would change, read from GitHub in the person's own `chuck-setup` sign-in; then what each step did and doctor's table read after it. A repo with no commit gets no plan and a way to finish it with Create instead. | Show plan (writes nothing), Apply (a second sign-in; writes only the plan shown, refused if a new read plans anything else), Show a new plan |
| `/repos/new`, then `/repos/{owner}/{repo}/create/plan` and `/create/result` | Create a repo (#143): the same form with a name and a visibility, the plan of the repo, its first commit and its settings, and the result. A name that is taken is said and left alone, with a way to finish an empty repo or set up one with commits, keeping the settings chosen. | Show plan, Create (or Finish), as on Set up |
| `/r/{owner}/{repo}` | Items by state with title, issue and PR links, state age, attempts and rounds. Each item waiting on a person shows what chuck has stored to decide on it (intake summary, criteria count, superseded tests, split parent or sub-issues, open questions, why it is held), its intake summary and reasons laid out as on the inbox (#165); open questions are laid out as on the inbox, a held merge's holds are a list, and backticked text shows as code (#159). Titles are stored at create, follow `edited` deliveries, and are backfilled on the tick. Open issues not in the loop. "Approaches waiting for you" (#113): each parent intake split into sub-issues, with the issues Approve all would approve in order and, apart, the ones it leaves out and why (not listed under the parent, `Supersedes`, opened by someone outside `humans` and `chuck.yaml`'s `issue_authors` (chuck's own App and smtb-claude; never a builder's bot, whose issues the minions service files from a model's words), or not in the open issues just read), checked against GitHub's open issues as read for the page; a parent with no criteria of its own is not a row of its own while it waits, and neither is an issue Approve all would take. What doctor said when chuck last ran it before assigning (#168): while a check misses, that doctor is blocking assignment, how many issues wait, and each miss with its detail and who can fix it; below, the rows to look at and the ones not checked by the server. `loop.json` as last read, flagged when main has moved. | Start intake, Approve, Approve all (one sign-in, refused unless the list is the one the page showed; closes the parent when nothing of it is left waiting), Close approach (closes the parent only while GitHub shows sub-issues and no criteria, otherwise refused), Promote, Re-queue, Close out, Run next stage (Withdraw approval and Take it back are on the item page only) |
| `/r/{owner}/{repo}/i/{n}` | State, criteria rendered from `items.criteria` (from the issue before approval) with an edit link, flagged when the issue has changed since approval, `Supersedes` lines, linked PR with head and checks, every run with its verdict rendered, escalation reason, full transitions with actor and effects (a long reason shows its start and folds the rest behind Show all, #159). Links to issue, PR, Machines, deploy runs. | Same per item |
| `/r/{owner}/{repo}/runs/{id}` | Stage, attempt, model, credential, cost, timings, the verdict's summary, questions and criteria laid out to read (#165) above its JSON, log tail, evidence thumbnails. | Cancel |
| `/webhooks` | Last 200 deliveries and how each was handled. | none |
| `/spend` | Month to date by repo and credential, caps, the exhausted flag. | none |

Rule: anything chuck knows about an item is on its page or one click away.

### Webhook receiver

Kept from `internal/events`: HMAC-SHA256 over the raw body against
`GITHUB_APP_WEBHOOK_SECRET`, 25 MB cap, two read slots, 10 s bounds,
verbatim storage keyed by delivery id, 202 then async handling. Added,
closing issue #6 as written there: before a read slot is taken, the
request's `Fly-Client-IP` must fall inside the `hooks` ranges (IPv4 and
IPv6) of `https://api.github.com/meta`, fetched at startup and refreshed
daily, keeping the last good list on a failed refresh and a built-in
list if the first fetch fails. A refresh that changes the list logs every
range added and removed at Warn. The built-in list is
`internal/github/hooks.txt`; a weekly workflow (`hook-ranges.yml`) compares
it to `meta`; when they differ it opens an issue holding the new list
(it pushes nothing), and a person opens the PR, so the list chuck boots with
changes only by review. Outside the ranges, or no header: 403
without reading the body, logged with the IP. `CHUCK_WEBHOOK_ALLOW_ANY_IP=1`
skips the check for local development through a tunnel and is logged
loudly at startup. Header checks alone would not do: any sender can set
`User-Agent` and `X-Hub-Signature-256`.

## Config

### `config/chuck.yaml` (chuck-wide, by PR)

```yaml
humans:
  - id: 1234567            # cwinters8
issue_authors: [343315853] # bots whose issues Approve all may take (#113); never a builder's
code_owner: cwinters8      # required; what setup writes in CODEOWNERS, and doctor's default (#167)
apps:
  - owner: showmethebots
    app_id: ${GITHUB_APP_ID}
    private_key: ${GITHUB_APP_PRIVATE_KEY}
    oauth_client_id: ${GITHUB_OAUTH_CLIENT_ID}
    oauth_client_secret: ${GITHUB_OAUTH_CLIENT_SECRET}
workers:
  fly_app: chuck-workers
  image: ${CHUCK_WORKER_IMAGE}   # set by the deploy job to the image it pushed
  wall_clock_ceiling: 4h
spend:
  monthly_usd: 100
  per_repo_monthly_usd: 60
  prices:                      # USD per million tokens, by model
    claude-opus-5-5: { input: 4, output: 20, cache_write: 8, cache_read: 0.20 }
    claude-sonnet-5-5: { input: 2, output: 10, cache_write: 4, cache_read: 0.10 }
tick: 30m
webhook_retention: 720h
builders:                      # Apps that build where loop.json names them (#73)
  - name: tinker               # the builder:<name> label
    app_id: 1111111
    bot_id: 2222222            # the <slug>[bot] user id on events
    branch_prefix: tinker/
    # self_start: true         # may open a PR for an issue chuck never assigned it (#89)
```

`${VAR}` is the only substitution and resolves from the environment (Fly
secrets). Strict decoding, every error reported at once, as today.

### `.claude/loop.json` (per repo, a risk path)

```json
{
  "default_branch": "main",
  "wip_limit": 1,
  "merge_method": "SQUASH",
  "auto_advance": false,
  "auto_merge": false,
  "auto_promote": false,
  "ratchet": true,
  "builders": ["tinker"],
  "limits": {
    "review_rounds": 3, "stale_hours": 6,
    "wall_clock": { "default": "30m", "validate": "60m" }
  },
  "models": { "default": "claude-sonnet-5-5", "validate": "claude-opus-5-5" },
  "max_turns": { "default": 60, "validate": 100 },
  "machines": { "default": "shared-cpu-2x:2048", "validate": "shared-cpu-2x:4096" },
  "risk_paths": [".github/**", ".claude/**", "**/migrations/**", "**/auth/**", "package.json", "package-lock.json"],
  "deploy": { "dev_url": "https://dev.example.com", "dev_workflow": "deploy-dev", "prod_workflow": "deploy-prod.yml" },
  "validate": {
    "setup": "npm ci && npx playwright install chromium",
    "e2e_command": "npx playwright test",
    "smoke": ["Home page loads and lists the demo bots"]
  }
}
```

**Merge-only repos (#89).** `deploy` and `validate` are optional together: give both or neither. A file with neither is a merge-only repo, which ships from its default branch through its own CI. A merged PR goes straight from `merging` to `done` (the `merged` state, which waits for deploy-dev, is never entered): no deploy-dev, validate, promotion or ratchet, so `auto_promote` and `ratchet` must be off. Everything before the merge is unchanged.

A JSON Schema ships in chuck and is vendored to consumers. A repo whose
file fails to decode shows as "config invalid" and launches nothing.

### `.claude/charter.md` (per repo, a risk path; shadow, #196)

A repo's charter is a page of prose for people and exactly one fenced
block with the info string `charter`, strict YAML, for chuck:

```charter
version: 1
hosts: [api.resend.com, "*.notify.windows.com"]  # outbound hosts the code may call
frames: [prs.example.com]       # hosts the CSP may frame or load
env: [DB, RESEND_KEY]           # secrets and bindings it may read; plain config vars need no entry
scopes: ["read:user"]           # OAuth scopes and permissions it may ask for
dependencies: [hono, "@cloudflare/*"]  # packages it may add; a trailing * is a prefix
install_scripts: [esbuild]      # packages allowed to run install scripts
sends: [webpush, webhook]       # providers it may send or charge through
triggers: ["* * * * *"]         # crons and routes it may have
kernel: ["test/charter/**"]     # more files that count as the referee, beyond .claude/** and .github/**
min_age_days: 14                # parsed; not checked yet
```

Each tick, for every open PR whose current head has no report against the
charter on the default branch, chuck reads the PR's files and patches and
each manifest (`package.json`, `go.mod`, `requirements.txt`,
`wrangler.json(c)`) whole at the merge base (what the patches are against)
and the head, and `internal/powers` lists what the change can newly do: a
new outbound host or CSP host, a new secret or binding read, a scope, a
dependency or install script (an `npm:` alias names the package it
installs), a `package.json` script, `overrides`, `resolutions` or `browser`
entry added, changed or removed, a migration that loses or writes data, a
way to send or charge, a cron or route, an edit to kernel files, and any
file it could not read. Comment lines are skipped, by the comment styles
of the file's language, on both sides of the diff.

A migration's statements are judged in order. It loses or writes data
when it drops, renames, empties or deletes from a table, rewrites or
writes rows (`UPDATE`, `INSERT`, `REPLACE`, or a `WITH` that does one) of a
table it did not create fresh earlier in the file (`IF NOT EXISTS` is not
fresh), adds a trigger or a view, drops a trigger, a view or an index,
leaves a temporary table or foreign keys turned off behind, or adds to a
table anything but a plain new column whose default is zero, empty or null. A
statement, a name or a character chuck does not know makes the file one it
could not read, so silence never means "not recognized"; so does ending a
transaction it did not begin, or a last line with no line end, which is how
GitHub shows a link. A SQLite table rebuild loses nothing only when it
creates the new table, copies exactly `INSERT INTO new SELECT * FROM old`
with nothing after, drops the old and renames the new to the old name, with
no other write to the new table; one that copies a column list is how SQLite
drops a column, so it is named to check.

A lockfile's change is read as it was and as it is now: a package that
runs an install script is named when it did not before, whichever lines
changed. So is a key npm does not write in a package's entry (npm takes the
entry as the package's own `package.json`), a lockfile version npm or pnpm
reads without install script marks, and each new package of a pnpm lockfile
that has none.

Each finding is inside the charter or not. Never inside: a migration that
loses or writes data, a script or pin change, code from outside the
registry (a git, URL or file spec, a `go.mod` replace, new or pointed
elsewhere), the repo's own install script, a kernel edit and an unread
file. A read that fails saves no report, so the next tick tries again; a
manifest over what GitHub returns inline (1 MB), or that is not a plain
file, is not fetched and is named unread, as is a lockfile the scan reads
for install scripts when GitHub leaves out its diff. A finding's name and
file are shown only when every character is one its kind allows (a host,
a package name, a path of printable ASCII); anything else shows as "a name
chuck will not show". A report keeps at most 200 findings and counts the
rest. The verdict is `inside`, `outside`, `kernel` (only kernel files are
outside: a builder habit, shown apart), `no-charter` or `bad-charter`. The
report is stored per head and shown on the PR's card and page. Nothing
decides from it: the gate is still risk paths and reviews until a change
to the gate says otherwise.

### The warden (shadow, #200)

The kernel is the set of files that check every other change: `.claude/**`,
`.github/**`, `CODEOWNERS`, `AGENTS.md`, `CLAUDE.md` and whatever the
charter's `kernel` list adds. Today a change to it waits for a person. The
warden is the check meant to replace that wait. It runs in shadow: every
ten minutes, in a loop that never takes the engine's lock, it judges each
open PR in the loop that changes the kernel and has no report for its head,
base branch and charter, stores the report (`warden` table) and shows it on
the PR's card and page. A PR that moves while its files are read is not
saved, and one whose new head leaves the kernel alone shows no report.

1. **Rules in code** (`warden.Check`) compare each changed kernel file
   whole at the merge base and the head. A file that becomes kernel, or
   another kind of kernel file, by being moved or copied there is judged as
   a new one, never as unchanged. A finding is one of four levels.
   *Refuse*: a check is plainly weaker (a job or step may now fail, an
   environment or owner is dropped, a risk path is gone, `loop.json` or the
   charter no longer parses, an action is not pinned to a commit or a
   container to a digest, a workflow gains a trigger outsiders can fire with secrets, an outsider's
   text goes into a shell command, a kernel test is deleted, skipped or run
   alone, a file moves out of the kernel, a line holds hidden characters).
   *Person*: a power nobody granted (what the powers check finds in a
   kernel file that the charter does not grant, a wider workflow token, a
   new workflow secret, a builder, an egress host, `auto_merge`, or any
   change to the charter's block).
   *Unread*: chuck could not read or parse something (a workflow with a key
   that is not a string or is given twice, or over 20,000 keys and values, 256 KB of text or
   20 levels with its aliases written out, counts, and so does any file with
   rules of its own over 256 KB, files moved into the kernel past 256 KB
   together, a change's kernel files past 8 MB, or its diffs past 2 MB),
   GitHub shows no diff for a kernel file, a test or a runner's settings, or
   there are more than 40 questions or 60 kernel files.
   The rules run in a process of their own (`internal/wardenproc`), which
   gets the change on its standard input, no environment, a user of its own,
   the lowest priority, 256 MB and two minutes. A change it dies of is
   unread, the report says in fixed words what happened, chuck's log says
   the rest, and chuck goes on. The powers check runs the same way, with
   160 MB and twenty seconds, but at chuck's own priority, since the engine
   waits for it. Once a tick's scans have taken twenty seconds together, the
   rest wait for the next tick.
   *Ask*: everything code can see but not judge (any workflow or job key
   that changed, a new workflow, action, job, step or trigger, an outsider's
   text or a computed value handed on to where it may run, a loop setting, an
   added ownership rule, the charter's prose, agent settings, what a test
   runner looks at, a test that is renamed or can end its whole run, a setting that says who gets in).
   One more question always names every changed kernel file and asks whether
   any of them, read whole, drops or softens a check: a question about one
   line never stands in for the rest of its file.
   A new power in any other file is the powers check's to judge,
   on its own report, so ordinary code never waits for a person because it
   came with a kernel change.
2. **The reviewer** runs only when nothing was refused or unread. It is an
   OpenAI model (`warden` in `config/chuck.yaml`), because every builder and
   chuck's own reviewer run on Claude. It gets one call with no tools: a
   fixed brief, the diff, the charter, and the kernel files as they were,
   as JSON marked as data, with the questions. It never gets the issue, the
   PR's title or text, or a comment. The diff of a kernel file, and of any
   file a question is about, is never cut (over 200 KB in all, the change is
   undecided); what else does not fit is left out by name. It must answer every question once, in a
   strict schema.
3. **The verdict.** `refuse` when a rule refused or the reviewer says
   anything is weaker: the lane would send it back to the builder.
   `undecided` when anything was unread, unanswered, unsure, over the cap or
   failed: the lane would hold it. `person` when it needs a new power, the
   one question a person is for. `pass` otherwise: the lane would merge it.
   The reviewer can add to what the rules found, never clear it.
4. **After the merge**, chuck records whether a check run on the merge
   commit failed (red; green once all have passed half an hour later;
   unknown when one was cancelled or never finished): red is the change the lane would have reverted. It reverts nothing.

A call is recorded at the most it can cost (a token for every byte sent and
the whole output allowance) before it is sent, and corrected
from the usage OpenAI reports, under `warden.monthly_usd`. A failed one is
tried again after an hour, at most three paid calls for a head. Without
`OPENAI_API_KEY` the reviewer is off and every verdict that needs it is
`undecided`.

Deciding anything from it is a later change to the gate, which also needs a
GitHub App of its own (so no builder, worker or chuck itself can set its
status), a ruleset that requires that status, and code ownership of
`.claude/**` and `.github/**` moved off a person.

## Failure handling

One rule covers most of it: state is committed before effects run, a
failed effect leaves the item in its committed state with the error on
the transition row, idempotent effects are retried on the tick, and
`needs-human` is the only way the loop stops.

| Where | What | Outcome |
|---|---|---|
| GitHub | Client IP outside GitHub's hook ranges | 403 before the body is read; logged with IP |
| GitHub | Bad or missing signature | 401 after the read; logged with IP |
| GitHub | Duplicate delivery | No-op on the unique delivery id |
| GitHub | Unexpected event (non-human label, wrong state, fork PR) | No transition; reason on the webhook row |
| GitHub | PR merged from a state other than `merging` | `needs-human`, "merged outside the loop" |
| GitHub | API error during an effect | Retried on the tick; after three failing ticks approval withdrawal logs and keeps retrying, other effects escalate |
| GitHub | `loop.json` missing or invalid | Repo shown as config invalid; nothing launches |
| Worker | Machine never starts | Run failed; relaunch as the same attempt unless the review head or base changed, in which case require a fresh handoff |
| Worker | Worker hits its deadline | Posts `error`/`timeout`; the item escalates |
| Worker | Machine gone without a verdict, or ten minutes past the deadline | Stopped with SIGTERM then destroyed; `error` verdict; same retry rule |
| Worker | Verdict fails schema validation | 422; run becomes failed with the validation error quoted; escalates |
| Worker | Proxy call after the run left `running`, or with a wrong token | 401; nothing forwarded |
| Worker | Proxy call to any route but `POST v1/messages` or `v1/messages/count_tokens` | 404; nothing forwarded |
| Worker | Proxied request bodies past the memory budget (64 MiB, half per run) | 429 with `Retry-After`; nothing forwarded |
| Worker | API key out of credit or at a spend limit (seen at the proxy) | Relaunch on the OAuth token, same attempt; key retried after a day (credit) or on the 1st (spend limit); flag shown on `/spend` |
| Worker | Both credentials fail | Every launch → `needs-human`, "no working Claude credential" |
| Worker | Evidence over 20 MB | Verdict accepted, evidence dropped, run flagged |
| Policy | Spend cap reached | `needs-human`, "budget"; raise by PR, then Re-queue |
| Policy | Stage model has no `spend.prices` entry | Escalated before launch; add the price by PR, then Re-queue |
| Policy | Stale item | Escalated by the tick with state and age |
| Deploy | deploy-dev or deploy-prod fails | Escalated with the run link; prod rollback is manual |
| Deploy | deploy-dev never fires | Sits in `merged` until stale, then escalates |
| chuck | Restart mid-run | Watcher resumes `running` rows; workers retry the callback for 10 min |
| chuck | SQLite write fails | 500, nothing partial; Litestream is the recovery path |
| Dashboard | Login not in `humans` | 403, no session, logged |
| Dashboard | Bad CSRF, or action on a state that changed | Rejected; page reloads with current state |

## Testing

Every package tests through its interface with fakes for GitHub, Fly and
the clock. Most tests live in `internal/loop`, `internal/worker` and `internal/web`.

- `internal/loop`: every row of the transition table, WIP waiting and
  release, every cap including a same-attempt relaunch that does not
  consume one, every review and validate policy branch, every handoff check and its
  refusal, the nudge and its escalation, `unstaffed` in and out, approval
  withdrawn on leaving `merging`, a `Supersedes`
  target that does not exist, non-human labels and wrong-state labels, a
  merge outside the loop, a ratchet item reaching `done` opening nothing,
  `auto_advance` off, Re-queue to `escalated_from`.
- `internal/web`: OAuth (bad state, replayed code, user not in humans,
  PKCE mismatch), sessions (forged, expired, revoked, sliding), CSRF
  (missing, wrong session, GET on an action), webhook (IP outside the
  ranges, missing `Fly-Client-IP`, dev override, failed range refresh
  keeps the list, bad signature, empty secret, duplicate, oversized
  body), evidence served with sniffed types and never inline for HTML or
  SVG, CSP on every page, every page with an empty and a full store.
- `internal/worker`: spec and permissions per stage, `statuses` absent
  from every worker token, trusted-text filtering by author, watcher
  cases including stop-then-destroy, credit-exhausted relaunch, spend cap;
  the worker API (wrong token, second verdict, verdict after close, token
  call after close, oversized evidence, invalid schema); the proxy
  (header swap, streaming, usage recorded including a cut-off stream
  charged its `max_tokens`, billing and spend-limit errors flagged, a
  messages call without `max_tokens` refused, nothing forwarded after
  close or with a wrong token).
- `cmd/chuck-worker`: against an httptest chuck with a fake `claude`;
  token refresh; the deadline path pushes and posts `timeout`; evidence
  tar excludes `.git` and the token files; non-zero exit still posts.
- `internal/github`: token minting with scoped permissions, every REST
  call, the `chuck/loop` status, auto-merge refusal → direct merge,
  `loop.json` by blob SHA.
- `internal/memory`: migration 0004 on a Phase 1 database, state and
  transition in one tx, spend rollup, retention, session expiry.
- `internal/config`: strict decoding, every error together, schema.

Mechanical checks: `make test`, `make validate`, `make lint` (with
govulncheck, closing issue #8), `make worker-image` with a smoke run that
posts a verdict to a local chuck, `make smoke` (Litestream restore,
unchanged), and new `make e2e`: chuck with the Local launcher and a fake
GitHub drives one issue from intake to done.

## Rollout

### Phase 0: prerequisites

- chuck: migration 0004, the packages above, the dashboard, the worker
  image, the `chuck-workers` Fly app. Private key and OAuth client on the
  `showmethebots` App; permissions raised. New Fly secrets:
  `GITHUB_APP_ID`, `GITHUB_APP_PRIVATE_KEY`, `GITHUB_OAUTH_CLIENT_ID`,
  `GITHUB_OAUTH_CLIENT_SECRET`, `FLY_WORKERS_API_TOKEN`, `ANTHROPIC_API_KEY`,
  `CLAUDE_CODE_OAUTH_TOKEN`, and `CHUCK_WORKER_IMAGE`
  (not a secret; the deploy job sets it to the worker image built from the
  same commit).
- Each consumer repo: a ruleset on the default branch that requires a
  pull request, the CI checks and the `chuck/loop` status, with that
  check pinned to chuck's App as its expected source, no bypass actor
  but, at most, the repository admin role for pull requests only (#114),
  and no approving reviews required beyond code-owner review;
  `CODEOWNERS` covering `.claude/**` and `.github/**` with code-owner
  review required; a Playwright setup that targets `BASE_URL`;
  `deploy-dev` and `deploy-prod` workflows; a stable dev URL and
  `LOOP_ENV_<owner>_<repo>` if it needs credentials; `loop.json` naming
  its builders; skills vendored and profile current.
- Each builder: listed in `config/chuck.yaml`, and its App installed on
  the repo with no `statuses` write, `checks` write, `actions` write,
  `workflows`, `administration`, `organization_administration` write,
  `repository_custom_properties` write or `organization_custom_properties`
  and as no bypass actor (see "Builders").
- Manual steps in `docs/phase-0-human-steps.md` (replacing the Phase 1
  document) in the order they become possible.

### Phase 1: manual stepping

`auto_advance: false`. Every stage chuck launches (intake, review,
validate) starts from a dashboard button; assigning a builder needs none.
Run 3 to 5 issues on one Show Me The Bots demo with one builder. Tune
prompts, caps, risk paths, wall clocks.

### Phase 2: event driven, human promotion

`auto_advance: true`, then `auto_merge: true` once reviews have proved
out: a clean review that nothing holds merges with no person, and a
person approves only held PRs (risk paths and the rest; see "Who can
merge"). Every prod promotion goes through `awaiting-prod-approval`.

### Phase 3: auto-promote

`auto_promote: true` for changes outside the risk paths. Spot-check.

### Phase 4: more repos

Add the other demos, each with a builder. Cross-repo WIP and cost
budgets if they start to matter.

chuck's own repo joined once the handoff had run cleanly on Docket
(#136), with Tinker as its builder. Its `CODEOWNERS` still owns every path,
so Clark approves each PR until a Tinker PR has run clean through the loop
and the gate is flipped to chuck's, with chuck's `loop.json` risk paths
still held for him.

### Metrics on the dashboard

Escalation rate per stage with reasons, review rounds per PR, run
duration and timeouts per stage, validator false passes found by spot
checks, time from `ready` to `done`, cost per item, flaky-test count.

## Open questions

- Whether api.anthropic.com accepts a Claude Code subscription OAuth
  token as `Authorization: Bearer` with `anthropic-beta:
  oauth-2025-04-20` on `/v1/messages`. The worker never holds the OAuth
  token (it always runs as an API-key client against the proxy, which
  sends the bearer upstream), so the fallback is automatic; check it on
  the first OAuth run.
- The `cwinters8` App joining the loop: config and a key, no code, but
  untested until a personal repo needs it.
- Evidence size in practice. 20 MB is a guess; the cap is one constant.
- Whether review's token can go read only too. Today the review run
  posts its own findings comment, so it keeps pull requests write. If
  chuck posted the comment from the verdict instead, every worker token
  would be read only except intake's, which opens sub-issues.

## Changes to AGENTS.md and the profile

`AGENTS.md` invariants to replace: the ask_first, Slack allowlist, "Phase 1
executes nothing", routes and policy declarations, and per-tier budget
rules go. New invariants: state is committed before effects; workers
never hold chuck's App token or a Claude credential; no worker token
carries `statuses`; the `chuck/loop` status is set `success` only on a
reviewed head that nothing holds or a human approved; the validator token is read-only; prompts carry
feedback only from `humans`; `awaiting-approval` is
always a human gate for an issue that goes through intake (a `self_start` builder's PR is the one way around it); `loop.json` is a risk path; evidence is never served
inline except as sniffed image or plain-text types; additive migrations
only for tables a worker callback touches. The
single-writer, Litestream, single-Machine and immutable-migration
invariants stay. "Design decisions live in Notion" becomes "design
decisions live in `docs/superpowers/specs/`". The project profile's
threat model, identity model, secrets policy and trust boundary are
rewritten to match this document in the same change.

With builders (#73), the changes that make them true add: chuck never
pushes to a builder's branch; a builder's events can hand off a PR,
invalidate a review or identify a push by numeric id, but never count
as human approval; no worker token
carries `contents` write; after approval the criteria are
`items.criteria`, never the live issue. Removing build and sweep rewords three
invariants: `chuck/loop` turns `success` only on the reviewed head, on a
clean review that nothing holds or on a human approval, and is withdrawn
when the item leaves `merging` unmerged; and prompts carry feedback only
from `humans`, since the sweep's App findings comment is gone.
