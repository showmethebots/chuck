# Agent rules

Rules for agents working in this repo. Design decisions live in
`docs/superpowers/specs/`; the current design is
`2026-11-03-delivery-loop-design.md`, and it is the source of truth for what
chuck should do. The Notion "Design & Plan" page for the project manager
agent is retired. This file records the conventions the code already
depends on. A loop invariant is added here by the change that makes it
true, not before.

This file and `.claude/project-profile.md` are risk paths in chuck's own
loop (`.claude/loop.json`), so a pull request that changes either waits for
Clark. Update them in the same change when a rule, check, dependency, review
focus item, trust boundary or known gap they record is added, made more exact
or changed, and only then: what a feature built goes in the README. When a
change makes a sentence here false that records no rule (a status line),
delete it rather than rewrite it.

## Invariants

- **Config decoding is strict.** Config files decode with
  `KnownFields(true)` (or `DisallowUnknownFields` for JSON), and validation
  reports every problem at once through `errors.Join`. A new config field
  needs a validation rule and a test. Validation must keep collecting
  errors rather than stopping at the first.
- **`config/chuck.yaml` holds no secrets.** `private_key`,
  `oauth_client_secret` and `setup_app.client_secret` may only be `${VAR}`
  references, and validation
  errors never quote a resolved value.
- **`loop.json` is a risk path.** `.claude/**` and `.github/**` are risk
  paths in every repo whatever its `risk_paths` lists (`AlwaysRisk` in
  `internal/config`), so no repo can configure its way to auto-merging a
  change to its own loop config or workflows.
- **Shipped migrations are immutable.** To change the schema, add a new file
  under `internal/memory/migrations/`. Never edit one that has shipped.
- **`runs` and `evidence` are additive-only.** A worker launched before a
  deploy can post its verdict after it, so a migration may add a column
  with a default to those tables but never rename, retype or drop what a
  worker callback writes.
- **Tokens are stored hashed.** Run tokens and session cookies live in the
  database only as sha256 (`memory.HashToken`), so a copy of the database
  or its Litestream replica holds no usable credential.
- **SQLite runs in WAL mode with a single connection.** Litestream only
  replicates WAL databases, and `SetMaxOpenConns(1)` avoids `SQLITE_BUSY`
  between the daemon's own connections.
- **The app runs on exactly one Fly Machine.** The volume is pinned to it and
  Litestream assumes a single writer. Never scale above one.
- **Litestream is the backup.** `deploy/entrypoint.sh` refuses to start
  without a replica configured. `kill_timeout` in `deploy/fly.toml` gives
  Litestream time to flush on shutdown.
- **Workers are destroyed, not stopped.** Stopped Fly Machines still bill.
- **`chuck/loop` turns `success` only on the exact head a clean review
  saw, and only on a fact code checks.** A clean review of GitHub's head
  (no findings, `reviewed_sha` equal to the head), with the PR based on
  `default_branch` and on the base that review ran against
  (`runs.base_ref`), turns it green and moves to `merging` only when
  nothing holds it (`loop.holds`): `auto_merge` is on, no risk path
  changed and GitHub listed every file, the review's comment is chuck's
  App's, unedited (its sha256 is the verdict's `comment_sha256`), and says
  "No issues found at" the reviewed head, the review ran every skill, and
  no check on the head had failed when the verdict arrived. GitHub's
  auto-merge then waits only for the checks the repo's ruleset requires,
  so a consumer repo must require every check that should block a merge.
  Otherwise it sets it pending in
  `awaiting-merge`, naming each hold, and only an approval from `humans`
  of that exact head, on the same bases, turns it green. Merges take
  turns on dev (#193): while another PR is deployed to dev, checked or
  promoted there, or approved in `merging`, a PR that would turn green
  moves to `merging` with `chuck/loop` pending instead, and the tick turns
  it green, on the same head and bases the review saw, once dev is free,
  after checking again, for a wait no human approved, the holds that can
  change (risk paths, `auto_merge`, a failed check), which send it to
  `awaiting-merge` instead. Leaving `merging` while it waits fails the
  waited head as it would an approval. Leaving `merging`
  except for `merged` (or, in a merge-only repo, `done` on the merge, #89:
  the PR merged on that exact head, so the success stays) withdraws that
  success on the original SHA and disables auto-merge. Re-queue opens a fresh approval gate, not a merge.
  A builder's push or base change not already covered by the accepted
  revision sends the PR back to draft, and so does GitHub reporting the
  PR in `review`, `awaiting-merge` or `merging` as conflicting with its
  base (`mergeable` false, `mergeable_state` `dirty`; null is unknown,
  never a conflict), read on every tick and after a merge into the
  default branch (#172). Only a human push below the round
  limit can start another round without a ready handoff. A review with
  findings sets no status, so the builder fixes them and marks the PR
  ready for the next review; one whose comment is clean for the head, or
  that posted no comment, but that still counts findings gives the
  builder nothing to fix, so it is held for a human ("the review counted
  N findings its comment does not list", or "the review posted no
  comment of its own"). A failure status (findings a sweep left
  before #73) cannot be approved past. A hold is never a model's
  confidence. The risk-path hold matters because a consumer repo's
  `CODEOWNERS` may cover only `.claude/**` and `.github/**`: it is what keeps
  a worker's verdict from merging a migration or a dependency change.
- **chuck assigns only in a repo where no doctor check misses (#168).**
  `loop.startNext` gives a ready issue to a builder only with a
  `Facts.Doctor` that has no miss; none at all (doctor did not run or did
  not finish) assigns nothing. A miss holds the issue in `ready` and changes
  nothing else: work already given out keeps its state. A read that fails is
  a miss. The one exception is `doctor.NotChecked`, which is never shown as a
  pass and holds nothing: for the secrets and the default token scope, only
  when GitHub's own words say chuck's App lacks the permission
  (`engine.noPermission`), and for a bypass list, only when GitHub leaves it
  out of a ruleset it did return. A `self_start` builder's PR is
  not an assignment and does not wait on it.
- **An issue that depends on another waits for it (#176).** `loop.startNext`
  gives out a ready issue only when GitHub says every issue its approved
  body names under `Depends on` is closed, or is a plan whose every part is
  (`Facts.DependsClosed`). A plan the issue is itself part of
  (`Facts.OwnPlans`) holds it only when it names nothing else. One that is
  open or was not read, or words `loop.DependsOn` cannot read an issue from
  (`Depends.Unread`), hold that issue alone, and the next ready one is
  looked at. The body is `items.criteria`, never the live issue.
- **State is committed before effects.** `internal/engine` writes every
  change and its transition row in one transaction before any GitHub
  call, with the effects on the row as pending, then runs them in order
  and records each result there, stopping at the first failure. A failed
  effect never rolls the state back; the tick retries the item's newest
  row, abandons an effect after three failing ticks and escalates the
  item. The exception is withdrawing approval: it attempts both the failure
  status and disabling auto-merge even if one fails, logs a persistent
  failure and keeps retrying, including on closed PRs. When another PR holds
  its own gate on the same commit, it rewrites that gate's status instead of
  failing the commit. Unfinished cleanup
  travels to the newest row. Every effect must be safe to run twice: a merge re-reads the
  PR and is never retried once the head has moved from the reviewed sha.
- **A worker's commands run confined, never as root.** `chuck-worker`
  starts as root only to build the egress namespace and proxy
  (`confineRoot`), then drops every thread to `worker` before it starts
  anything. Every command it starts goes through `runner.startCmd`, so
  git, `validate.setup` and claude run in the namespace, where the proxy
  is the only reachable address (`TestConfineRootEndToEnd`, root-only).
  The proxy refuses private addresses, 100.64/10 and the Machine's own,
  report-only or not, except the ones `CHUCK_URL` has at start
  (`allowAddr`), and Fly's API socket (`/.fly/api`) must refuse the
  `worker` user before anything starts (#68).
  A run that cannot be confined posts an error and starts nothing. Only
  a `chuck-worker` started as anything but root (tests, a laptop) runs
  unconfined, and its log says so; the image has no `USER` line. The
  proxy is report-only until Clark switches it to enforcing (#62).
- **A worker holds its run token and nothing else of chuck's.** Its
  Machine's environment is exactly `CHUCK_URL`, `CHUCK_RUN_ID` and
  `CHUCK_RUN_TOKEN` (`TestMachineEnvIsOnlyTheRunVariables`): the Machine
  config is readable by anything holding the workers app's token. The
  prompt, GitHub tokens and validate credentials come from the run API,
  which refuses the token once the run leaves `running`. chuck's App key,
  its own installation tokens and the Claude credentials never leave chuck.
- **Workers reach Claude only through the proxy.** `worker.serveAnthropic`
  forwards only `POST` `v1/messages` and `v1/messages/count_tokens`
  under `/api/runs/{id}/anthropic/`, only for a `running` run whose token
  matches, strips the run token, `Authorization`, `Cookie` and
  `Accept-Encoding` (so usage is read from a plain body), and sets the
  run's credential; anything else is refused before a byte goes upstream. Every response's usage is priced from
  `spend.prices` in `config/chuck.yaml`, and a launch on an unpriced
  model escalates and a response on an unlisted model is priced at the
  dearest listed, and a response that ends without its final usage is
  charged its request's `max_tokens` (a `v1/messages` call without one is
  refused), as is one written upstream that gets no response at all, so
  the spend caps never count a run as free. The request bodies it holds
  at once are bounded overall and per run (`proxyBudget`; 429 past it).
  Which
  errors mean the API key cannot spend, and when it is next tried, is
  decided only in `worker.exhaustedUntil`: out of credit balance retries
  after a day (`CreditsResetAt`), a spend limit on the 1st of the next
  month (`SpendLimitResetAt`).
- **No worker token carries `statuses` or writes `contents`, and
  validate's is read-only.**
  `github.StagePermissions` is the only source of a worker's permission
  set, `WorkerToken` refuses a token GitHub widened, and the run API
  checks again before serving one. So no worker can set `chuck/loop` or
  push a commit.
- **chuck never pushes to a builder's branch.** Builders build, chuck
  delivers (#73): a builder App is the only writer on its branch, so the
  reviewer never grades its own fix. chuck reviews, labels, comments,
  nudges and merges. No stage writes code: there is no build or sweep,
  no worker token writes `contents`, and `chuck-worker` checks out
  detached and never pushes. A review with findings goes back to the
  builder (`changes-requested`); with no builder assigned it goes to a
  human. A review whose comment is clean for the head, or that posted no
  comment, but that counts findings the comment does not list is held
  for a human (`awaiting-merge`), never sent to the builder.
- **The ratchet opens its issue once, from facts chuck holds.**
  `OpenRatchetIssue` (`engine.openRatchet`) lists only criteria the stored
  validate verdict passed, with the criterion text from the original
  issue, never a worker's notes. Scripts come from the run's evidence,
  which is worker text: they are fenced, and one that holds a line that
  reads as a criterion or a `Supersedes` line, or is long, is named
  instead of inlined (so is one holding an HTML comment). The body's first
  line is a hidden `chuck:ratchet-of`
  marker, and only that line counts, so a retry after a crash reuses the
  issue it opened and no worker text can claim another issue. The
  item is made by the effect itself (`StartIntake` as chuck), not by the
  label webhook, which only trusts humans. A ratchet issue reaching done
  opens nothing.
- **Prompts carry no comment text.** No stage's prompt includes an
  issue's or PR's comments; chuck fences what it does pass (the suite's
  test names and dashboard answers for intake, the issue as approved for
  review and validate)
  as data. This governs chuck's prompt, not what a
  worker can read: its token and the public API reach every comment.
- **After approval, the criteria are the issue as approved.** Approval
  records the body in `items.criteria`; review, validate and the ratchet
  issue read that, never the live issue. The tick replays a missed
  `loop:ready` label only if the body has not been edited since. An item
  with no recorded approval (self-started, or approved before this was
  recorded) reads the live issue.
- **Evidence is served by its bytes, never by its claimed type.**
  `web.ServeEvidence` is the only way evidence reaches a browser.
  `web.EvidenceType` sniffs the content and allows inline only
  `image/png`, `image/jpeg`, `image/webp` and `text/plain` that does not
  start with markup; everything else, SVG and HTML included, goes out as
  `application/octet-stream` with `Content-Disposition: attachment`.
  `evidence.content_type` is what a worker claimed and is never read for
  serving. Every evidence response carries `nosniff` and a CSP of
  `default-src 'none'; sandbox`, and every dashboard page goes through
  `web.Page` (`PageCSP`, `default-src 'self'`, no inline script).
- **The setup App acts only as a person.** `internal/setupapp` calls GitHub
  for `chuck-setup` with a user access token and nothing else: it imports
  nothing that could sign with a key, and `setup_app` has no field for an
  app id or a private key (`TestCannotMintInstallationTokens`,
  `TestSetupAppHoldsNoKey`). The token is never stored, and
  `setupapp.App.Apply` revokes it however the apply ends. From the dashboard
  an apply takes a step-up (`web.Auth.BeginSetup`): a fresh sign-in to
  `chuck-setup`, finished only by the browser and session that pressed, and
  `setupapp.App.ApplyWeb` runs nothing unless GitHub names that person. The
  apply outlives a closed tab, not a stopping chuck, so the revoke still runs.
  A repo apply from the dashboard (#142) writes only the plan the page
  showed: the POST names that held plan and carries none of it, and
  `repoadd.Apply` plans again and writes nothing unless the two are equal
  (`TestSetupApplyOfAChangedRepo`). `chuck repo add --apply` (#149) makes the
  plan it printed through that same call, in the one device sign-in. The Create
  form (#143) holds and names its plan the same way, for `repoadd.ApplyNew`
  (`TestCreateOfARepoThatExists`). An apply
  commits only to `repoadd.HeadBranch`,
  never the default branch, and never forces a ref. The one exception is a
  new repo's seed commit (`chuck repo new --apply`, #145, and Create): `PushFirst` can
  only create a branch, in a repo that has no ref
  (`TestPushFirstOnlyIntoAnEmptyRepo`). It goes in under `merge-gate`
  `owner`, set before it and changed after it, so the repo always has a gate
  and no org ruleset is touched (`TestRepoNewApply`).
  A setup never replaces a repo's own CI, and refuses chuck's gate on a `ci`
  job that may never report or can pass by being skipped. It drops no code
  owner rule that names anybody but `code_owner`, and the plan says which go
  (#191, `TestARepoKeepsItsOwnCI`, `TestNoGateOnCIThatNeverReports`,
  `TestKeepCodeowners`).
  What an apply reads is saved for, and shown to, only the person whose
  sign-in read it, and a repo it could not read keeps no earlier result
  (`repo_checks`, #140).
- **Org setup never leaves a repo without a gate.** `orgsetup` saves what
  it replaces before its first write, then defines `merge-gate` (default
  `owner`), then makes the `chuck gate` ruleset, and only then retargets the
  owner-reviewed ruleset, sending its conditions alone
  (`TestPlanApplyAndRunAgain`, `TestStopsAtTheFirstFailure`).
- **A dashboard approval is the person's own label.** Approve criteria
  never approves on chuck's App's word: it adds `loop:ready` with the
  pressing person's user token from a fresh sign-in to chuck's App
  (`web.Auth.beginApproval`), finished only by the browser and session
  that pressed and only if GitHub names the same person, held in that one
  request's memory, never stored or logged, and revoked before the
  approval is applied (#104). A minion builder counts only a person's
  `loop:ready`, since chuck's workers act on GitHub as chuck's App too.
  An answer to chuck from the dashboard (#134) is the person's own edit
  the same way: Send my answer appends it to the issue body under a
  heading naming them, with that same kind of fresh, revoked token,
  records it in `answers`, and only then sends the issue back to intake
  (`loop.ActionReintake` from
  `awaiting-approval`, Re-queue from intake's `needs-human`) as them. It
  adds no label and approves nothing. Send feedback on a plan's card
  (#169) is that answer on the plan's parent, taken only while none of its
  parts is past approval; until intake reports on it
  again, a part of the plan waiting for approval, known by the split chuck
  last accepted, is offered no Approve and refused one from the dashboard. Where intake asked questions, the
  card is the answer form (#163): the browser sends only which choice it
  picked for each question and the person's own words, and chuck builds
  the answer from the questions it holds, refusing it unless they are the
  exact list the form showed (a fingerprint checked at the press and again
  after the sign-in), so no browser text becomes a question or an option
  in the person's name. Intake follows only the recorded
  answers, which its Context lists: an answer heading anyone else writes
  in the body counts for nothing. Send back with feedback (#154) on a PR
  held in `awaiting-merge` with a builder is the same kind of edit: it
  posts the feedback on the PR as the person, checking first that the PR
  is still in the same hold, and only then sends it back to its builder
  (`loop.ActionSendBack`, which the generic action route refuses), as
  them. It approves and merges nothing. Approve merge (#161) is the same
  kind of step-up: it submits the person's approving review of exactly
  the reviewed head the card showed (`commit_id`), checking first that the
  PR is still in the same hold with that reviewed head, and only then
  applies `loop.ActionApproveMerge` as them, so a code-owner review
  GitHub requires on a risk path is the person's own; chuck never
  applies `approve_merge` from the dashboard without that review.
  Only a person in `humans` removing `loop:ready`, or Withdraw approval,
  sends a `ready` or `unstaffed` issue back to `awaiting-approval`. A
  parent intake split into sub-issues, with no criteria of its own, is an
  approach and never built (#113): approving it, or Close approach
  (`loop.ActionCloseApproach`, which the transition applies only while
  GitHub as read then shows sub-issues and no criteria, and never moves
  anything to `ready`), closes it. Approve all labels, in the same one
  sign-in, each of its issues still waiting, the parent first when it
  has criteria, then the sub-issues in intake's order, but only the list
  the page showed and only issues GitHub, read for the page and again at
  the press, still lists under the parent, with no `Supersedes` line,
  opened by a person in `humans` or a bot in `issue_authors` (never a
  builder's bot).
- **The powers check decides nothing (#196).** `internal/powers` runs in
  shadow: each tick the engine scans an open PR's current head against
  `.claude/charter.md` on the default branch and stores one report per
  head (`powers` table), which only the dashboard reads. No loop input
  carries it, `internal/loop` does not import it
  (`TestLoopNeverImportsPowers`), and it sets no status, label or comment
  (`TestPowersScanIsShadow`). The package does no I/O
  (`TestPackageImportsNoIO`). A finding's name comes from the PR's files
  and is shown as text, never as a link. It runs in a process of its own,
  as the warden's rules do below. Letting it decide anything is a
  change to the gate, and needs its own issue.
- **The warden decides nothing and sees no prose (#200).**
  `internal/warden` judges, in shadow, an open loop PR that changes the kernel:
  rules in code first, then one call to a model of another family than the
  one that writes the changes. Its report (`warden` table) is read only by
  the dashboard and by the warden itself; `internal/loop` does not import
  it (`TestLoopNeverImportsWarden`), and it writes nothing to GitHub
  (`TestWardenIsShadow`). Its prompt is built from `warden.Input` alone,
  which has no field for an issue, a PR's title or text, or a comment
  (`TestInputHasNoRoomForProse`). A verdict is `pass` only when no rule
  refused, no kernel, test or runner file was unread and the model answered
  every question; anything missing is `undecided`. Every changed kernel
  file is in the one question about whole files, and one moved or copied
  into the kernel is judged as new (`TestArrivals`). It runs in its own
  loop and never takes the engine's lock (`TestWardenHoldsNoLock`). Its
  rules read files a builder wrote, so they run only in a process of their
  own, with none of chuck's environment, a user of its own when chuck is
  root, and a limit on memory and time that the kernel keeps
  (`internal/wardenproc`, `TestAProcessThatDies`, `TestProcessHoldsLittle`).
  Its key,
  `OPENAI_API_KEY`, is chuck's own, goes only to `openai.Base` and never
  reaches a worker, and every call is recorded at the most it can cost
  before it is sent, under `warden.monthly_usd`. Letting its verdict decide
  anything is a change to the gate, and needs its own issue.
- **`loop.Transition` does no I/O.** It decides from the item, the repo,
  the config, the input and the `Facts` the caller gathered, and returns
  changes and effects. The package imports no network, database or
  filesystem package (`TestPackageImportsNoIO`), so every rule is a table
  test.

## Conventions

- `cmd/chuck` receives `getenv`, stdout and stderr as arguments so tests
  can drive it without the process environment. Keep that seam.
- Every GitHub Action is pinned to a full commit SHA with the version in a
  trailing comment. To bump one, re-resolve the SHA for the new release.
  Don't edit the comment alone.
- A push to `main` deploys to production through the CI `deploy` job.
- `fly.toml` is at `deploy/fly.toml`, not the repo root. Every app-scoped
  `fly` command needs `-c deploy/fly.toml`.
- Manual steps a person must take for a phase live in
  `docs/phase-N-human-steps.md`, not in a README, in the order they become
  possible.
- Integrations turn on from the environment (see the `cmd/chuck` doc
  comment).
- The skills under `.claude/skills/` are vendored from
  `cwinters8/agent-skills`, pinned to a full commit SHA in the `Makefile`
  (`AGENT_SKILLS`). Pin a commit, not a tag: `v1` still points at package
  1.0.0, which predates `init` and several of the skills vendored here, and
  a tag can be repointed. Never hand-edit a vendored skill; `make
  skills-sync` overwrites it. Fix it upstream and re-sync.
