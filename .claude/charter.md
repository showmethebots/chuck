# chuck charter

What chuck is, and every power it holds. The question this file answers is not
"which files did a change touch" but "what can chuck do now that it could not
do before".

**Status: draft, in shadow.** Nothing enforces this file. The powers check
(#196) shows what each pull request would need under it, and that is all.
Today's gate still decides: `risk_paths` in `.claude/loop.json`, and Clark's
code-owner review on every pull request here. Clark signs version 1 by
approving the pull request that brings this file to `main`. The file's git history is its
version history.

**What "ships" means here.** A merge to `main` deploys production at once, and
production runs the loop of every other repo chuck delivers. There is no dev
copy. So a change to chuck is a change to the gate those repos trust, and this
charter is stricter than theirs.

Clark decides this whole file: the powers, the rules, what is decided or still
open, and the known gaps. Builders read it and never edit it.

## Architecture

- One Go binary, `chuck`, on exactly one Fly Machine, with one SQLite database
  on its volume. Litestream copies the database to a Tigris bucket.
- Each stage of the loop (intake, review, validate) runs Claude Code on a
  short-lived Fly Machine in a second app, `chuck-workers`, on its own network.
  `chuck-worker` runs there, and the Machine is destroyed at the end.
- Plain Go code decides every step (`internal/loop`). A model only reports.
- Builders are separate GitHub Apps. They write code. chuck never does, though its own
  token could (Powers).
- People use a dashboard rendered by the server, signed in with GitHub, or the
  `chuck` command line.
- One public host, `chuck.fly.dev`.

## Powers

The `charter` block is what the powers check reads. The list says the same for
people, and covers what the check cannot see. A power is judged by its effect,
whatever file, flag or setting makes it: if a change lets chuck do something
this list does not name, it is a decision for Clark.

- **GitHub, as chuck's App.** It uses its token for labels, comments, issues,
  the `chuck/loop` status, draft and auto-merge settings, merges, and starting
  a repo's deploy workflow. It merges only a head its own gate passed. The
  token holds more than that (`github.ChuckPermissions`): write on contents,
  issues, pull requests, statuses and actions, and read on checks and metadata.
  GitHub asks for contents write to merge, and it could also push code. What
  stops that is chuck's code, not GitHub: nothing in chuck makes such a call
  with this token. One that writes a file, a branch, a tag or a release with it
  is a decision. It never holds administration, workflows or secrets.
- **GitHub, for a worker.** One repo, one stage, minted per run
  (`github.StagePermissions`): intake may write issues, review may write pull
  requests, validate only reads. None can set a status or write code. Review
  uses its token only to comment, but GitHub would also let it approve, close,
  edit or retarget a pull request. What limits that is the gate: `chuck/loop`
  never comes from a worker, and an App's approval never counts as a code
  owner's.
- **GitHub, as a person.** Only with a fresh sign-in, for the one thing they
  pressed, and the token is revoked in the same step.
  - Through chuck's App: add `loop:ready`, add an answer to an issue, comment
    on a held pull request, approve the exact commit that was reviewed.
  - Through `chuck-setup`: set an org's gates (`merge-gate` and its rulesets)
    and set up a repo (labels, Allow auto-merge, `merge-gate`, one pull
    request). It also reads every repo that person's sign-in can see, to say
    which are ready, and keeps the result for that person alone. The App may
    write a repo's administration, contents, issues, pull requests, workflows
    and properties, write the org's administration (which edits the rulesets
    every repo's gate rests on), administer the org's properties, and read
    Actions, environments, metadata and the names of secrets, never their
    values (`internal/setupapp/manifest.json`).
  - Also through `chuck-setup`, from the dashboard (Create, #143) or a terminal
    (`chuck repo new --apply`, #145): create a new repo as that person, private
    unless they ask for a public one, turn on Allow auto-merge, set its labels
    and gate, and push its one first commit. Never into a repo that already has
    commits, and never by loosening an org ruleset.
- **Claude.** Messages and token counting at `api.anthropic.com`, with chuck's
  own key or subscription token, inside the spend caps. A worker reaches Claude
  only through chuck.
- **OpenAI, in shadow.** With `OPENAI_API_KEY` set, the warden (#200) asks a
  model at `api.openai.com` about a pull request in the loop that changes the
  kernel. It sends the diff, the repo's charter and the kernel files as they
  were, so a private repo's code goes to OpenAI. The model gets no tools, the
  call asks OpenAI to store nothing, and `warden.monthly_usd` caps it. Its
  verdict shows on the dashboard and decides nothing. Without the key, only the
  warden's own rules run.
- **Fly.** Start, watch and destroy Machines in `chuck-workers`. Nothing in any
  other app.
- **Outbound calls.** From chuck: GitHub, Claude, Fly's Machines API and, for
  the warden, OpenAI. From
  Litestream: the Tigris bucket. From a worker: GitHub, chuck, and what the
  repo's `loop.json` lists (here, the Go module proxy and its checksum
  database), though that list only logs today (Known gaps).
- **Public routes.** `GET /healthz`, `POST /webhooks/github`, the run API under
  `/api/runs/`, and the sign-in pages with their static files and icons. Every
  other route needs a signed-in person from `humans`. A new route that answers
  without one is a decision.
- **Data.** One SQLite database. A migration may add a table, a column with a
  default of zero, empty or nothing, or an index, and nothing else. Any
  `DROP`, `DELETE`, `UPDATE`, `INSERT`, `REPLACE` or `RENAME`, a trigger or a
  view, a temporary table, foreign keys turned off, a table rebuild (a new
  loop state needs one, for the `CHECK` on `items`), and any edit to a
  migration that shipped, is a decision: a written row could be an approval
  nobody gave.
- **Secrets.** The names in `env`, plus the bucket credentials Litestream
  reads, and one set of throwaway test credentials per repo
  (`LOOP_ENV_<OWNER>_<REPO>`). GitHub Actions holds two more, in the
  `production` environment, and only `ci.yml`'s `deploy` job on `main` reads
  them: `FLY_API_TOKEN`, which can replace chuck itself, and
  `FLY_WORKERS_DEPLOY_TOKEN`, which can replace the worker image. A new secret
  is a decision, and so is giving an existing one to a new place.
- **Sending.** Nothing but GitHub comments and issues. No email, chat, push,
  webhook or payment.
- **Starting programs.** The daemon starts only itself, as `chuck
  warden-check`, to read a kernel change with none of chuck's environment and a
  limit on memory and time, and a local worker in development
  (`CHUCK_WORKER_LOCAL_BIN`). `chuck repo doctor`, run by a person
  on their own computer, reads through their `gh`; the daemon makes the same
  checks through its own GitHub client. A worker starts git, the
  repo's `validate.setup` and Claude Code, all confined.
- **Dependencies.** The modules listed, from the Go module proxy. Without a
  decision a change may only raise the version of a listed module in the root
  `go.mod` (with the `go.sum` lines that follow), to a release at least 14 days
  old. Anything else in `go.mod` (a new module, `replace`, `exclude`, `tool`,
  `godebug`, the Go version), another `go.mod`, a `go.work`, a `vendor/`
  folder, cgo and `go:linkname` are decisions.
- **Images and CI.** The two images hold Litestream, Claude Code, Playwright
  with Chromium, git, curl, gh, Go and Node. CI runs chuck's own code,
  `actions/checkout`, `actions/setup-go`, `golangci-lint`, `govulncheck`
  and `flyctl`, with read access to the repo. One weekly job
  (`hook-ranges.yml`) may also write issues: it opens or updates one when
  GitHub's webhook addresses change. `make skills-sync` and `make skills-check`
  fetch `agent-skills` through `npm@11`, on a person's or an agent's machine,
  never in CI. A pin may
  move without a decision only up, to a release of the same project at least 14
  days old. Any other change to an image, or to a job that names a secret or an
  environment, is a decision. So is anything new that runs in CI or an agent
  session, and any wider job permission.
- **What chuck gives other repos.** The files a setup writes
  (`internal/preset`) and the checks doctor makes (`internal/doctor`) set the
  gates of other people's repos. Weakening either is a decision.
- **License.** MIT. Changing it, or adding code under another license, is a
  decision.

```charter
version: 1
hosts:
  - api.github.com
  - github.com
  - codeload.github.com
  - objects.githubusercontent.com
  - api.anthropic.com
  - api.openai.com
  - api.machines.dev
  - chuck.fly.dev
  - proxy.golang.org
  - sum.golang.org
frames: []
env:
  - GITHUB_APP_ID
  - GITHUB_APP_PRIVATE_KEY
  - GITHUB_APP_WEBHOOK_SECRET
  - GITHUB_OAUTH_CLIENT_ID
  - GITHUB_OAUTH_CLIENT_SECRET
  - CHUCK_SETUP_CLIENT_ID
  - CHUCK_SETUP_CLIENT_SECRET
  - ANTHROPIC_API_KEY
  - CLAUDE_CODE_OAUTH_TOKEN
  - OPENAI_API_KEY
  - FLY_WORKERS_API_TOKEN
scopes: []
dependencies:
  - github.com/joho/godotenv
  - github.com/santhosh-tekuri/jsonschema/v6
  - go.yaml.in/yaml/v3
  - golang.org/x/net
  - modernc.org/sqlite
  - github.com/dustin/go-humanize
  - github.com/google/uuid
  - github.com/mattn/go-isatty
  - github.com/ncruces/go-strftime
  - github.com/remyoudompheng/bigfft
  - golang.org/x/sys
  - golang.org/x/text
  - modernc.org/libc
  - modernc.org/mathutil
  - modernc.org/memory
min_age_days: 14
install_scripts: []
sends: []
triggers: []
kernel:
  - ".claude/**"
  - ".github/**"
  - "**/.*"
  - "**/.*/**"
  - "**/AGENTS.md"
  - "**/CLAUDE.md"
  - "**/CLAUDE.local.md"
  - "LICENSE"
  - "**/Makefile"
  - "**/makefile"
  - "**/GNUmakefile"
  - "**/Dockerfile"
  - "**/*.Dockerfile"
  - "**/go.work"
  - "**/go.work.sum"
  - "**/vendor/**"
  - "*.go"
  - "config/**"
  - "deploy/**"
  - "cmd/**"
  - "internal/config/**"
  - "internal/doctor/**"
  - "internal/egress/**"
  - "internal/engine/**"
  - "internal/github/**"
  - "internal/loop/**"
  - "internal/memory/*.go"
  - "internal/openai/**"
  - "internal/powers/**"
  - "internal/preset/**"
  - "internal/setupapp/**"
  - "internal/warden/**"
  - "internal/wardenproc/**"
  - "internal/worker/**"
  - "internal/web/*.go"
  - "internal/web/static/*.js"
  - "internal/web/templates/**"
  - "docs/superpowers/specs/**"
  - "docs/superpowers/plans/**"
  - "docs/phase-*-human-steps.md"
```

**The kernel is most of chuck, on purpose.** In the repos chuck delivers, the
kernel is the few files that decide what merges. Here that is the product. The
list is the code that decides a merge, knows who a person is, holds a secret,
confines a worker or gates another repo; the page templates, since they hold
the approve forms and the words a person reads before pressing; and the docs
that say how chuck is designed or give a person commands to run on production.
What is left outside is the pages' CSS, images and web manifest, the other
docs, the end-to-end tests, test data in `internal/testdata`, migrations that
only add, and `go.mod` and `go.sum`, where only raising a listed module's
version is free (Powers). The way to free more is to move display code out of
the packages above, not to shorten the list.

## Rules

From `AGENTS.md`, which keeps the reasons and the detail; where the two differ,
the stricter one holds until Clark settles it. Each rule names the tests that
hold it today, and says which part of it nothing tests. Those tests sit beside the
code and a builder can edit them (Known gaps).

What merges

1. `chuck/loop` turns `success` only on the exact commit a clean review saw,
   with nothing holding it, or on a trusted person's approval of that commit.
   Held by: `TestCleanVerdictNeedsACleanComment`, `TestNoHumanMerge`,
   `TestVerdictCannotSubstituteNewHead`.
2. Every hold is a fact code checks, never a model's confidence. A risk path
   holds, and so does a file list GitHub cut short.
   Held by: `TestRiskPathHold`, `TestTooManyFilesIsARiskPath`,
   `TestAWaitedCleanReviewIsHeldAgain`.
3. `.claude/**` and `.github/**` are risk paths in every repo, whatever its
   config says.
   Held by: `TestLoopConfigIsAlwaysARiskPath`.
4. An approval does not outlive what it was given on: a push, a retarget or a
   close withdraws it.
   Held by: `TestReviewInvalidation`, `TestRetryChecksBaseBeforeSuccessAndMerge`,
   `TestMergeNotRetriedWhenHeadMoved`, `TestTransitionTable`,
   `TestWithdrawalSurvivesSupersedingClose`.
5. `internal/loop` does no I/O, and never reads the powers report.
   Held by: `TestPackageImportsNoIO`, `TestLoopNeverImportsPowers`.
6. The warden decides nothing, writes nothing to GitHub and sees no prose from
   an issue or a pull request. It never passes a change with a kernel, test or
   runner file it could not read, or with a question the model left
   unanswered, and its rules run in a process with none of chuck's secrets.
   Held by: `TestLoopNeverImportsWarden`, `TestWardenIsShadow`,
   `TestInputHasNoRoomForProse`, `TestWardenPromptHoldsNoProse`,
   `TestWardenNeverPassesWithoutAnAnswer`, `TestUnreadIsNeverCleared`,
   `TestProcessGetsNoneOfChucksEnvironment`.
7. State is saved before any effect, and every effect is safe to run twice.
   Held by: `TestCommitWritesStateAndTransitionTogether`,
   `TestEffectFailureKeepsStateAndTickRetries` (saving first, and one retry;
   nothing tests that every effect is safe twice).

Who may do what

8. A label or an approval counts only from a person in `humans`, by numeric
   GitHub id, and only their push can start another review by itself. A
   builder's handoff counts only for the issue chuck gave it or, for a builder
   Clark set to `self_start`, an open issue that is not in the loop yet.
   Held by: `TestLabelsNeedAHumanAndTheRightState`, `TestReviewInvalidation`,
   `TestHandoffRefusals`, `TestHandoffNotTakenFromOthers`,
   `TestSelfStartRefusals`.
9. chuck never pushes to a builder's branch, and no worker token can write code
   or set a status.
   Held by: `TestNoWorkerTokenCarriesStatusesAndValidateIsReadOnly`,
   `TestWorkerTokenCarriesExactlyTheStageSet` (the workers' half; nothing
   tests that chuck's own token is never used to push).
10. What a person does on the dashboard on GitHub is done with their own fresh
    sign-in, and refused when GitHub names someone else.
    Held by: `TestApproveLabelsAsThePersonThenApproves`,
    `TestAnAnswerFromAnotherPersonsSignInIsRefused`,
    `TestApproveMergeIsThePersonsReviewThenTheMerge`.
11. The setup App acts only as a person. chuck holds no key for it, and revokes
    the token however the work ends.
    Held by: `TestCannotMintInstallationTokens`, `TestSetupAppHoldsNoKey`,
    `TestApplyRevokesAfterPanic`.
12. A setup writes only the plan the person saw.
    Held by: `TestSetupApplyOfAChangedRepo`.
13. Setting up an org never leaves a repo without a gate.
    Held by: `TestPlanApplyAndRunAgain`, `TestStopsAtTheFirstFailure`.
14. Every page but sign-in needs a session, and every press needs its form
    token.
    Held by: `TestPagesNeedALogin`, `TestActionsNeedCSRF`,
    `TestSetupNeedsCSRF`, `TestRemovedHumanLosesTheSession` (the routes they
    list; nothing catches a new route added without the check).
15. A webhook is checked for its sender, then its signature, before anything
    acts on it. An empty secret refuses all of them.
    Held by: `TestWebhookChecksTheSenderBeforeReading`,
    `TestWebhookRejectsBadSignatures`,
    `TestWebhookRejectsEverythingWithEmptySecret`.

Workers

16. A worker's Machine gets three variables and none of chuck's secrets.
    Held by: `TestMachineEnvIsOnlyTheRunVariables`.
17. Everything a worker starts runs confined and never as root. A run that
    cannot be confined starts nothing. Only a `chuck-worker` not started as
    root (a test, a laptop) runs unconfined, and its log says so.
    Held by: `TestConfinedRunStartsEveryCommandThroughStart`,
    `TestConfineFailurePostsErrorWithoutRunning`, and `TestConfineRootEndToEnd`,
    the only one that proves the real thing. It needs root, so CI skips it: it
    holds only when a person runs it.
18. A run's token works only for that run, and only while it runs.
    Held by: `TestWrongTokenIsRefusedEverywhere`,
    `TestVerdictOnlyOnceAndOnlyWhileRunning`.
19. The Claude proxy forwards two calls and nothing else, swaps the credential
    in, and counts every call's cost. No run starts past a spend cap.
    Held by: `TestProxyRefusesWithoutForwarding`,
    `TestProxySwapsTheRunTokenForTheAPIKey`,
    `TestProxyMetersACallThatGotNoResponse`,
    `TestSpendCapEscalatesBeforeAnyLaunch`.
20. Workers are destroyed, never left stopped.
    Held by: `TestFlyStartAsksForAnEphemeralMachine`, `TestDestroyForCancel`.

Text nobody vouched for

21. No prompt carries a comment. Issue text goes in fenced as data, and after
    approval the criteria are the issue as it was approved.
    Held by: `TestUntrustedTextStaysFenced`, `TestPromptCarriesTheApprovedIssue`,
    `TestTickReplayRefusesAnEditedBody` (nothing tests that no comment gets
    in).
22. Only answers chuck recorded from a signed-in person count as answers.
    Held by: `TestIntakeIsGivenTheRecordedAnswers`.
23. Evidence is served by what its bytes are, never by what a worker said they
    are.
    Held by: `TestEvidenceIsServedBySniffedType`,
    `TestEvidenceRouteServesBySniffedType`.
24. Pages run no inline script and load nothing from another host.
    Held by: `TestPageSetsCSPAndNosniff`, `TestPageCSPAllowsOnlyChuckItself`.

State and secrets

25. The database runs in WAL mode on one connection, and a migration that
    shipped is never edited.
    Held by: `TestOpenUsesWAL` (the WAL half; nothing tests the rest).
26. Run tokens and sessions are stored only as hashes.
    Held by: `TestMachineEnvIsOnlyTheRunVariables`,
    `TestVerdictOnlyOnceAndOnlyWhileRunning`,
    `TestSessionsSlideRevokeAndExpire`, `TestLoopEnumsAreChecked`.
27. Config is strict, reports every mistake at once, and never holds or prints
    a secret.
    Held by: `TestParseChuckUnknownField`, `TestParseChuckReportsEveryProblem`,
    `TestResolveReportsEveryUnsetVar`, `TestResolveChecksValues`.
28. chuck runs on exactly one Machine and does not start without a backup.
    Held by: no test.

## Decided, not built

Clark settled these on 2026-12-28. **None of the powers below is granted yet,**
and an answer here approves no issue. Before one is used, Clark moves it up
into Powers, in a change to this file. A builder whose approved issue needs one
asks for that (last section) and does not edit this file. The rules above hold
for each of them once it is built, except where the warden clears a change.
Rule 6 describes it in shadow, and under rules 1 to 3 only a trusted person's
approval releases a risk path. So the change that lets it decide has to rewrite
rules 1 to 3 as well as rule 6, here and in `AGENTS.md`.

| Decision | Power it will add | From |
| --- | --- | --- |
| A risky press (approving work, changing settings or keys, setting up a repo) is proved with one Face ID box. chuck runs it, and only Clark's inbox app, Docket, may show it inside its own page | A store of passkeys, and one address allowed to frame that box | #129 |
| The warden clears changes to rules, CI and config instead of Clark, within the limits in Known gaps. chuck is the last repo to switch, after Docket and minions, and only after two weeks in shadow with nothing missed and one ruleset change by Clark. A new power still goes to Clark | An App and a required status of its own | no issue yet (#200 built the shadow) |
| The review worker looks up how old a package is. chuck's own server never talks to a package site | Calls to package registries, from a review worker | #197 |
| Workers lose open internet access repo by repo, Docket first. A site the repo does not list fails the run | None: it takes one away. Private addresses are refused already (#68); the rest is a switch per repo | #62, #68 |
| Private security findings stay in chuck's database and show on the dashboard until Clark closes them | Unfixed security findings, kept and shown to signed-in people | #131 |
| Builders never edit rule files. They propose the change, and it goes through the warden, within the same limits | A way to land a rule file change the warden cleared | #122 |
| A Claude scheduled task may be a builder, with a GitHub App of its own that Clark creates. chuck reviews it like any other. Its sessions may also hold a person's GitHub login, and only its instructions stop it using that | A new trusted id in `config/chuck.yaml` | no issue yet |
| People who host chuck themselves run workers in Docker on their own server first, and Fly stays an option. A worker there never sees chuck's GitHub key. Clark's chuck stays on Fly | Starting containers on its own server, in a self-hosted copy only | no issue yet |
| One running copy of chuck holds one owner's data | None. No customer accounts in chuck | no issue yet |
| The whole engine is open source under Apache 2.0, and no safety feature is held back. Code for hosting other people's copies does not go in this repo | None. It is MIT until the license change lands | no issue yet |

## Open questions

Not decided, and **not granted.** Building any of them waits for Clark's
answer, and then for Clark's change to this file.

| Question | Power it would add | From |
| --- | --- | --- |
| When does the powers check start to decide? | This file becomes a gate. What #199 lists for before it decides closes first | #196, #199 |
| May chuck ask its questions, and take answers, in another app? | A new host, and trust in an answer given outside chuck | no issue yet |
| Where does the warden run once it decides, and who holds its keys? | A key that can clear a gate, in chuck's process or in an app of its own | no issue yet |
| Does it ever clear the rest of the kernel, the code that decides merges? | A model could then pass a change to the gate itself | no issue yet |

Open work that needs no new power, so only its issue has to be approved: #176
(an issue waits until those it needs are merged, or are in the same roll-up),
#184 (release a stuck issue) and #191 (setting up a repo never overwrites its
own CI or code owner rules).

## Known gaps

- **The rules' tests are not locked.** They sit in packages a builder may edit,
  so a change could loosen a rule and its test together. Locked copies would go
  in `test/charter/`, owned by Clark. Until then today's risk paths hold.
- **The powers check sees chuck only in part.** It does not see a variable read
  through the `getenv` argument `cmd/chuck` uses, a `${VAR}` in
  `config/chuck.yaml`, a new HTTP route, a GitHub permission, a host built from
  parts, or a program started. `cmd/**`, `config/**` and the packages that do
  these are kernel for that reason. #199 lists what else is left of the check.
- **Package age is not checked** (#197, decided above).
- **Kernel changes wait for Clark.** The warden reads them in shadow and decides
  nothing. It will take over changes to rules, CI and config, with chuck the
  last repo to switch (decided above). Who clears the rest of the kernel, which
  here is most of chuck, is open. Until then a person's review holds all of it.
  Whatever clears the kernel later may not decide this file, a power by its
  effect, or the gates themselves: `risk_paths` and every setting in
  `loop.json` but `limits`, `max_turns` and `machines`, `CODEOWNERS`, the
  required checks and rulesets, and the review instructions in the project
  profile. Adding to a gate is not a decision. Removing from one or narrowing
  it is.
- **Worker egress is not enforced.** The allowed hosts are logged, not blocked,
  so a tricked worker can still send what it holds to any public host, until the
  wall decided above is switched on (#62).
- **Base images and system packages move.** Docker bases are tags, not digests,
  and apt and apk packages have no pins, so "14 days old" does not hold there.

## What a builder does with this

- Build anything inside the powers. Leave this file, the other `.claude/`
  files and `AGENTS.md` alone, even to note what you built: that goes in the
  README.
- If the work needs a power that is not here, or a rule here is wrong, say so
  in the pull request under "Charter change needed", in one or two plain
  sentences. That is a question for Clark, not something to work around.
