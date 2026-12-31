# Project profile

What the shared skills know about this repo. This file is a risk path, so a
change to it waits for Clark. Update it in the same change when a rule, check,
dependency, review focus item, trust boundary or known gap it records is
added, made more exact or changed, and only then: what a feature built goes in
the README.

## Rules source

`AGENTS.md`. `CLAUDE.md` only imports it (`@AGENTS.md`). The design specs in
`docs/superpowers/specs/` are the source of truth for intended behavior; the
current one is `2026-11-03-delivery-loop-design.md`.

## Repo

`showmethebots/chuck` (formerly `orionsbelt-dev/chuck`), public, MIT
licensed. Collaborators: `cwinters8` (Clark, maintainer) and `etho201` (a
human account). Being public, anyone can react, comment and open issues
and PRs, so review-sweep must require an `APPROVED` review from a
collaborator and must not infer approval from reactions or comments.

## Mechanical checks

test -z "$(gofmt -l .)"
make test
make validate
make lint
make e2e
make worker-image
make smoke
make skills-check

## Derived docs

| Canonical | Restated in |
| --- | --- |
| `deploy/fly.toml` (app name, region, volume name, single Machine, and its location under `deploy/`) | `deploy/README.md` intro note and bootstrap and exit-check commands (**followed against the Fly account**), `AGENTS.md` conventions (`-c deploy/fly.toml`), `Makefile` `deploy`, `.github/workflows/ci.yml` deploy step, the `fly.toml` header comment |
| `deploy/entrypoint.sh` / `deploy/litestream.yml` (replica URL, Tigris secrets) | `deploy/README.md` step 3 (**followed against the Fly account**) |
| `deploy/smoke-restore.sh` | `deploy/README.md` "Phase 0 exit check" |
| `deploy/worker.fly.toml` (workers app name, image tag `sha-<commit>`) | `config/chuck.yaml` `workers.fly_app`, `.github/workflows/ci.yml` deploy steps, `deploy/README.md` "The workers app", `docs/phase-0-human-steps.md` section 2 (**followed against the Fly account**) |
| `internal/config` (validation rules) | `config/README.md`, the `config/chuck.yaml` header comment, `config/loop.schema.json` (kept agreeing by `TestSchemaAgreesWithValidator`), `AGENTS.md` invariants on config secrets and risk paths |
| `cmd/chuck/main.go` `retiredConfig` | `config/README.md` |
| `internal/setupapp/manifest.json` (the `chuck-setup` App's permissions) | this profile's `## Identity model` paragraph on GitHub identity |
| `cmd/chuck/main.go` (env vars and defaults) | its package doc comment, `Dockerfile` `ENV`, `deploy/entrypoint.sh`, `deploy/litestream.yml`, `deploy/smoke-restore.sh`, `deploy/fly.toml` `[env]`, `Makefile` `run`, `docs/phase-0-human-steps.md` (secret and env names), `.env.example` (names checked against the doc comment by `cmd/chuck/dotenv_test.go`), `README.md` "Running locally" |
| `AGENTS.md` invariants, `internal/github/app.go` permissions, `internal/setupapp/manifest.json`, `cmd/chuck/main.go` env vars, `go.mod` modules, public routes, image and CI tools, `.github/workflows/` job permissions and the secrets they name | `.claude/charter.md` (what chuck may do; Clark signs any change to it, and its `Held by` test names are checked by `TestCharterRulesNameRealTests`) |
| `Makefile` targets | `README.md` "Development", this profile's `## Mechanical checks` |
| `AGENTS.md` invariants, `internal/github/webhook.go` (the order and scope of the webhook checks), `internal/github/app.go` `StagePermissions`, `.github/workflows/hook-ranges.yml` | `README.md` "Design choices worth a look" |
| Top-level and `internal/` directories, `cmd/chuck` subcommands | `README.md` "Layout" |
| `internal/engine` (executor order, retries, escalation, replay) | `README.md` "Design choices worth a look", `AGENTS.md` invariant on committing state before effects, `config/README.md` (loop on/off and the `loop.json` kill switch) |
| `internal/loop/types.go` states | `README.md` "The loop" diagram |
| Current and retired specs and plans in `docs/superpowers/` | `docs/superpowers/README.md` |
| `.github/workflows/ci.yml` checks | this profile's `## Mechanical checks` |
| `Makefile` `AGENT_SKILLS` (the agent-skills ref) | `AGENTS.md` conventions (pin a commit, not a tag), this profile's `## Dependencies` |
| Current phase | `README.md` status line, `deploy/worker.Dockerfile` header comment |

## Dependencies

- **Go modules:** `go.mod` and `go.sum` are authoritative. The toolchain is
  `go 1.27.5`, and it must match the `golang:1.27-*` images in `Dockerfile`
  and `deploy/worker.Dockerfile`.
- **govulncheck:** pinned to `v1.11.0` by `GOVULNCHECK` in `Makefile` and
  fetched by `go run` on use, so the module proxy and checksum database
  check it. `make lint` runs it (`make vuln`) before golangci-lint.
- **Container base images:** `golang:1.27-alpine`, `alpine:3.24`,
  `golang:1.27-trixie` and `node:24-trixie-slim`. These are mutable tags,
  recorded under `## Known gaps`.
- **Litestream:** a downloaded release archive pinned by
  `LITESTREAM_VERSION` in `Dockerfile`, with a sha256 per architecture. A
  bump must update both checksums.
- **Claude Code** (worker image): an npm global pinned by `CLAUDE_CODE_VERSION`
  in `deploy/worker.Dockerfile`.
- **Playwright** (worker image): an npm global pinned by `PLAYWRIGHT_VERSION`
  in `deploy/worker.Dockerfile`. `playwright install --with-deps chromium`
  downloads the Chromium build that version names into
  `PLAYWRIGHT_BROWSERS_PATH=/ms-playwright` and installs its apt
  dependencies. `/ms-playwright` is owned by `worker`, so a repo's
  `validate.setup` can install the Chromium its own Playwright version
  wants (without `--with-deps`, since setup has no root).
- **agent-skills:** the npm package `@cwinters8/agent-skills`, fetched by
  `npx` from GitHub and pinned to a full commit SHA in `Makefile`
  `AGENT_SKILLS`. It vendors `.claude/skills/` and writes the lock in
  `.claude/skills.json`. It has no dependencies of its own. Bump it with the
  `skills-adopt` skill's "Bumping the pinned ref" steps.
- **Alpine and apt packages:** `ca-certificates`, `git` and `openssh-client`,
  plus `curl`, `gh` and Chromium's dependencies in the worker image. These
  are unpinned.
- **CI:** GitHub Actions are SHA-pinned in `.github/workflows/ci.yml` and
  `.github/workflows/hook-ranges.yml`.
  golangci-lint is pinned to `v2.14.0` in the same file.
  `superfly/flyctl-actions/setup-flyctl` is held at tag `1.6` on purpose. The
  latest release, 1.5, runs on node20, which hosted runners no longer support.

## Review focus

- The invariants in `AGENTS.md`. Weight single-writer state most heavily:
  WAL, one connection, one Machine and immutable migrations. Breaking it
  loses or forks the only copy of chuck's state.
- A change against the delivery loop spec's security rules (who can set
  `chuck/loop`, what a worker token carries, whose text reaches a prompt)
  is the critical failure, even before `AGENTS.md`
  records the rule.
- A change to the config schema has to land with matching validation and
  tests, and `make validate` has to keep passing on the shipped `config/`.
- A change to the Go version has to touch `go.mod` and both Dockerfiles
  together.
- The powers check (`internal/powers`) is shadow. A change that lets its
  report reach `loop.Transition`, a status, a label or a prompt is a
  change to the merge gate, and is reviewed as one. The warden
  (`internal/warden`) is the same. In it, check too that a rule cannot be
  dodged by writing the same thing another way, that nothing unread or
  unanswered can become `pass`, and that no prose (an issue, a PR's title
  or text, a comment) can reach its prompt.

## Not findings

- `setup-flyctl` pinned at a tag with no matching GitHub release. The reason
  is under `## Exemptions`.

## Local skills

none

## Exemptions

- **action-versions:** `superfly/flyctl-actions/setup-flyctl` stays at `1.6`
  (SHA-pinned), not at the latest *release*. 1.6 is a stable tag with no
  GitHub release. Release 1.5 runs on node20, which hosted runners no longer
  support.

## Ship

Push a branch and open a draft PR with `gh`. CI runs on every PR, and a merge
to `main` deploys to production through the `production` environment.

## Code owners

```
* @cwinters8
```

Clark is the only owner. `main`'s ruleset requires a Code Owners review, so
this one line is what that rule waits for.

## Review loop

Lean review: `### Lean review of`
Lean author: `smtb-builder[bot]`
Lean fix cap: 5
Full fix cap: 3

Tinker builds here in chuck's own loop (`.claude/loop.json`): it hands each
PR to chuck's review and runs no review of its own, and chuck counts its own
rounds (`limits.review_rounds`). The caps below apply to a PR reviewed outside
the loop. A builder's lean review would be posted as the shared builder App,
`smtb-builder[bot]`, which is not a trusted author here, so it is named. The lean cap ends lean rounds only; the
full review keeps its own 3 fix commits, so lean rounds can never spend it. A
PR with no lean rounds (a Claude thread's, or Clark's own) has only the full
cap, so it now stops at 3 review-driven fix commits where it used to have 5.

## Threat model

The repo ships a container image to a single Fly Machine (`chuck`). Its
inbound surfaces are the unauthenticated `GET /healthz` behind Fly's HTTPS
proxy (version and boot count only) and `POST /webhooks/github`
(`internal/github`). The webhook first checks `Fly-Client-IP` against the
`hooks` ranges of `https://api.github.com/meta` (fetched at startup and
daily, keeping the last good list, built-in `internal/github/hooks.txt`
until the first fetch succeeds; every change is logged with the ranges
added and removed, and the weekly `hook-ranges` workflow opens an
issue holding the new `hooks.txt` for a person to PR) and answers 403 before reading the body or taking a read slot
when the sender is outside them or the header is missing or repeated.
`CHUCK_WEBHOOK_ALLOW_ANY_IP=1` skips that check for local runs behind a
tunnel and is logged at Warn on startup; it must never be set in
production. It then verifies GitHub's `X-Hub-Signature-256` with
HMAC-SHA256 against `GITHUB_APP_WEBHOOK_SECRET` (an empty secret rejects
every request rather than opening the endpoint), caps the body at 25 MB,
reads at most 2 bodies at once into exactly-sized buffers, and bounds both
the wait for a read slot (then 503) and the read itself (then 408) at 10 s.
The range check rests on Fly's proxy setting `Fly-Client-IP` itself. A
request that skips the proxy, such as one from another Machine in the same
Fly organization over the private network, can set the header, but that
only costs a read slot: it does not get past the signature check. For the
events the loop acts on, the signed payload must also match the unsigned
`X-GitHub-Event` header, so a captured body cannot be replayed as another
event. chuck's outbound calls are GitHub's meta endpoint
and, once the loop is on, the GitHub API with the App's installation
tokens: each scoped to one repository and `ChuckPermissions`, except the
discovery token that lists an installation's repositories, which carries
`metadata: read` and nothing else. What matters is the Fly app, its
volume, and the Tigris bucket holding the replicated state. The control
that guards them is credential custody. `FLY_API_TOKEN` is an app-scoped
deploy token that only the CI `deploy` job can reach, through the
`production` GitHub environment. The Tigris keys are Fly app secrets that
never enter the repo. The `ci` workflow runs on `pull_request` and its token
is `contents: read`, so a fork PR can't reach either credential. The
`hook-ranges` workflow runs only on a schedule or by dispatch, never on a
PR. Its token can write issues only (contents stay read), it pushes no
branch, it doesn't keep checkout credentials, and it can't open or approve PRs: "Allow GitHub Actions to
create and approve pull requests" stays off, so no workflow can satisfy a
human merge approval.

Once the loop is on, the dashboard (`internal/web`) is a third inbound
surface. A signed-out page request lands on `/signin`, fixed text with no
data and a link to `/login` (#177), and the mascot icons answer at the
root paths without a session. `/login` starts GitHub's web flow with no scopes, a random state
and a PKCE S256 challenge, keeping the state and the PKCE verifier in the
`__Host-chuck_oauth` cookie;
`/oauth/callback` is rate limited per client and overall, checks the
state, exchanges the code with the PKCE verifier, and admits only a user
whose numeric id is in `humans` (anyone else gets 403 and nothing is
stored; every failed login is logged). The session is the
`__Host-chuck_session` cookie (`Secure`, `HttpOnly`, `SameSite=Lax`,
7 days sliding), stored only as its hash, and `/logout` revokes it. Every
page sits behind that session, and every action is a POST that also
checks the session's CSRF token and goes through `engine.Engine` as that
user, but for I checked it and Skip on a Try it card (#179), which only
record the press in `tryouts`, for an item that has that card right now,
and touch nothing in the loop or on GitHub. Approve criteria, Send my answer, Send back with feedback and Approve
merge are the presses that write to GitHub as the person (#104, #134, #154,
#161): each sends the browser back through the
same OAuth client, bound to the pressing session by the
`__Host-chuck_stepup` cookie, and only when `GET /user` names the same id
adds `loop:ready` (Approve) or appends the answer to the issue body under
a heading naming them (Send my answer, or Send feedback on a plan's parent
(#169) while no part of the plan is past approval, after checking again
that the issue still takes one, and, from the answer form of #163, that intake's questions
are still the ones the form showed, the answer built by chuck from them and
the picks rather than from browser text, and recording it in `answers`, the only answers intake's
Context gives it to follow) or posts the feedback on a held PR as their
comment (Send back, after checking again that the PR is still held, in
the same hold, with a builder) or submits their approving review of exactly
the reviewed head (Approve merge, after checking again that the PR is still
in the same hold on that head), then revokes that token before applying the
approval, sending the issue back to intake, sending the PR back to its
builder or approving the merge. The token stays in that request; it is
never stored or logged. A setup apply
(#114) steps up the same way through the `chuck-setup` OAuth client,
bound by the `__Host-chuck_setup` cookie, and `internal/setupapp` runs it
only when `GET /user` names the pressing person. The Repos page's Refresh
(#140) is one that only reads; what it saves, private repo names included,
is shown only to the person whose sign-in read it. The Set up form's Show plan
(#141) is another that only reads; its plan is held in memory for that person
alone. Its Apply (#142) is one that writes: labels, Allow auto-merge,
`merge-gate`, the `chuck-setup` branch and a pull request, all as that person.
The POST only names the held plan, so no browser text reaches a write, and
`repoadd.Apply` reads the repo again and writes nothing unless it gives that
same plan. `chuck repo add --apply` (#149) makes the same writes through it,
from a terminal, as whoever finished its device sign-in. `chuck repo new
--apply` (#145) does too, through `repoadd.ApplyNew`: it creates a repo in an
org whose `merge-gate` property is set up, and pushes its one seed commit to
`main` over git's HTTP protocol, only while the repo has no ref. The Create
form (#143) is the same from the dashboard, with Set up's sign-ins, held plan
and POST. It plans no repo that is already there, except an empty one when the
person asks to finish it.
`cmd/chuck` mounts none of it unless the engine was built, so
every `${VAR}` outside `setup_app`, the OAuth client pair included, resolved.

The repo is public, so its contents, issues, PRs and Actions logs are
readable by anyone, and anyone can open an issue, comment or fork PR.
Nothing committed may be a secret or a deployment detail that only matters
when hidden: the Fly app names and `chuck.fly.dev` are public by design,
and the webhook is protected by its checks, not by its URL being unknown.
A fork PR runs `ci`'s `test` and `images` jobs with a read-only token and
no secrets. Two repo settings back this up and are part of the model: the
Actions setting "Require approval for all external contributors", so a
stranger's PR runs nothing until a maintainer approves it, and the
`production` environment's deployment branches limited to `main`, so
`FLY_API_TOKEN` is reachable only from a push to `main` even if a later
workflow change drops the deploy job's `if:`. Text from issues and comments
is untrusted input. The loop acts on a delivery only through the
transition table, which trusts a label, push or approval only from a user
in `humans` (by numeric id, from the signed payload or, for a delivery the
tick replays, from GitHub's own event and review records), and reads
`chuck/loop` only from statuses chuck's App set. It also trusts one
non-human sender by id: a builder handing off its PR (#73). A PR `opened`
(not as a draft) or `ready_for_review` moves its issue from `building` to
`in-pr` and puts the PR in `review`, whose review stage then starts (from
a dashboard button while `auto_advance` is off). A first handoff counts
only when the PR is not yet in the loop, its body closes exactly one loop
issue, that issue is still `building`, the sender and the PR's author are
the `bot_id` of the builder that chuck's own record (`items.builder`)
assigned to that issue, the PR is open and not a draft as GitHub returns
it then, its head is in this repository (not a fork) under that builder's
`branch_prefix`, and its base is `loop.json`'s `default_branch`. The PR's
`Closes #n` line only names which issue it claims; chuck's assignment
record is what makes it count. The one exception is a builder with `self_start` (#89): its PR may close one open issue with no loop item, and chuck then creates that issue in `in-pr` with no `building` assignment and no `awaiting-approval` gate. The flag is trusted only for an App whose key nobody else can reach (see the spec's "Self-started work"). A review of a builder's PR that reports
findings, or that reviewed a head that has since moved, sends the PR to
`changes-requested` with no `chuck/loop` status (findings whose comment
says "No issues found at" the head, or that came with no comment, are
held for a human instead, since the builder has nothing to fix), and
chuck converts the
PR to a draft (GraphQL `convertPullRequestToDraft`). The same builder
marking it ready again is the only way to start the next round: the PR
item must be in `changes-requested`, its `items.builder` must be the
sender, and the PR checks above must hold again: open and not a draft,
its author the builder's `bot_id`, its head in this repository under
`branch_prefix`, its base the `default_branch`, and its body still
closing its issue (whether the body also closes another loop issue is not
checked again). Once `review_rounds` reviews have run, marking it ready
again sends it to `needs-human` instead. Comments chuck posts
can quote a worker's words, so it defuses `@` mentions and escapes the
hidden-marker opener in them. No stage prompt carries comment text: with
build and sweep gone (#73) chuck passes no feedback to a worker, and no
worker token writes `contents`. A worker can still read any comment
itself with its token or the public API, so the controls behind it are the fresh review of the head, the
holds that send a clean review to a human (a risk path, a review comment that does not say "No issues
found" at the head, a finding counted that the comment does not list, a skill not run, a check already failed, `auto_merge` off) and, once its proxy enforces, the limit on where a worker can connect (report-only today; see
`## Known gaps`). With `auto_merge` on, a prompt-injected review that reports no findings can
merge a change outside the risk paths: that is the trade a repo makes when it turns it on.

Workers are the second inbound path. `/api/runs/{id}/spec`, `/token`,
`/verdict` and the Claude proxy under `/anthropic/` are public routes authenticated only by the run's own token (32
random bytes, stored as its sha256), checked against the run in the path,
and refused once the run has ended; a worker's Machine is given that token
and `CHUCK_URL`/`CHUCK_RUN_ID`, nothing else. A worker is untrusted: it
runs a model over a public repo's text, so what it posts is validated
against the stage schema again (a failure escalates), its evidence tar is
capped at 20 MB with paths cleaned, and its GitHub token is minted per call
from `github.StagePermissions` (never `statuses`, read-only for validate).
chuck's outbound calls gain `api.anthropic.com` through the Claude proxy
(only `POST /v1/messages` and `count_tokens`, with chuck's Claude credential
swapped in for the run token, which never leaves chuck), and Fly's Machines API, with an API token scoped to
the workers app (`FLY_WORKERS_API_TOKEN`), which never reaches a worker.
With `OPENAI_API_KEY` set, the warden (#200) also calls `api.openai.com`
(`internal/openai`: `POST /v1/responses`, no redirect followed, no tools,
nothing stored there) with the diff, the charter and kernel files of a PR
that changes the kernel, so a private repo's code goes to OpenAI. The diff
is untrusted text in that prompt; the model has no tools, so an injection
can bend only the warden's verdict, which decides nothing. Workers run
model-driven code, so `chuck-workers` lives on its own Fly network, not
the organization's default one: on the default network a worker could
reach chuck directly, skipping the proxy and `Fly-Client-IP`, and every
other app in the organization over its private address (created with
`--network chuck-workers`, `docs/phase-0-human-steps.md` section 2). A Fly
network policy on `chuck-workers` allows egress on tcp 443 and tcp/udp 53
only: a port floor under `chuck-worker`'s allowlist proxy, not a
destination limit, since Fly rules name no destination. The app holds no
secrets, since a worker Machine running as root can read its app's. Worker GitHub tokens are revoked when their run
ends; one minted before a chuck restart is not, and lives out GitHub's
one-hour TTL.

The loop is on only when every `${VAR}` in `config/chuck.yaml` outside
`setup_app` resolves;
until then deliveries are stored as handled and nothing acts on them. The loop's own model (GitHub App tokens scoped
per worker run, the `chuck/loop` status only chuck can set, the Claude
proxy, the `humans` allowlist for dashboard logins, labels and approvals) is
in the spec's "Identities", "Who can merge", "The Claude proxy" and
"Trusted text" sections.

## Trust boundary

| Path | Groups |
| --- | --- |
| `config/**` | authorization |
| `internal/config/**` | authorization |
| `internal/web/**` | client-data, auth-session, authorization |
| `internal/github/**` | secrets, authorization, client-data |
| `internal/setupapp/**` | auth-session, authorization, secrets, client-data |
| `internal/memory/**` | client-data |
| `internal/powers/**` | client-data, supply-chain |
| `internal/warden/**` | authorization, client-data, supply-chain |
| `internal/wardenproc/**` | secrets, client-data |
| `internal/openai/**` | secrets, client-data |
| `internal/loop/**` | authorization, client-data |
| `internal/engine/**` | authorization, client-data, secrets |
| `internal/doctor/**` | authorization, secrets |
| `internal/preset/**` | authorization, supply-chain |
| `agentskills.go` | supply-chain |
| `internal/worker/**` | auth-session, authorization, client-data, secrets |
| `cmd/**` | secrets, client-data |
| `deploy/**` | auth-session, secrets, supply-chain |
| `Dockerfile` | supply-chain, secrets |
| `go.mod` | supply-chain |
| `go.sum` | supply-chain |
| `.github/workflows/**` | supply-chain, secrets, release |
| `Makefile` | supply-chain, release |
| `docs/superpowers/specs/**` | authorization, auth-session, secrets, client-data, supply-chain, release |
| `docs/superpowers/plans/**` | authorization, auth-session, secrets, client-data, supply-chain, release |

## Stack

ci-workflows

## Identity model

The only end users are the dashboard's `humans` from `chuck.yaml`,
matched by numeric GitHub id on every request and signed in through the
OAuth side of the first App (see `## Threat model`). Outside the
dashboard the HTTP server has no authentication layer of its own:
`GET /healthz` is public through Fly's proxy (`deploy/fly.toml`
`[http_service]`, `force_https`), and any new route is public unless it
checks something itself, as `POST /webhooks/github` does with its
HMAC-SHA256 signature check and the dashboard does with its session.
GitHub identity is
two private GitHub Apps in production — `chuck-showme-bot`, owned by
`showmethebots` (formerly `orionsbelt-dev`), and `chuck-winters`, owned by
`cwinters8`, sharing one webhook secret — plus a dev App for local
testing (`docs/phase-0-human-steps.md` section 1). The loop acts as
`chuck-showme-bot` only (a dashboard approval adds its label, a
dashboard answer edits its issue body, dashboard feedback comments on
its PR and a dashboard Approve merge submits their approving review of the
reviewed head, as the person who pressed, through a user token of that App's
OAuth client that chuck revokes in the same request, #104, #134, #154, #161): its private key and OAuth client are Fly secrets,
and its permissions are `github.ChuckPermissions` (section 3 of that
document), from which chuck mints narrower per-repository tokens. The other
Apps keep read-only permissions and no key. `chuck-setup` (README, "The
setup App") is apart from these: it asks for write access to repository
administration, contents, workflows, issues, pull requests, repository
custom properties and organization administration, and admin on organization
custom properties, and for read access to Actions, environments and secret
names (doctor's secrets check, #140; chuck's own App has none of those, so the
doctor it runs before assigning work calls them "not checked", #168)
(`internal/setupapp/manifest.json`); chuck acts with it only through a person's user access token,
and chuck holds its client id and client secret but no private key.
Deploys authenticate to Fly with an app-scoped `FLY_API_TOKEN` deploy
token, which is stored on the `production` GitHub environment. Litestream
authenticates to Tigris with `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY`,
which `fly storage create` sets as Fly secrets. Operators reach the Machine
through `fly ssh console` with their own Fly account.

## Secrets policy

Real secrets live in two places only: Fly app secrets and the GitHub
`production` environment (`FLY_API_TOKEN`, `FLY_WORKERS_DEPLOY_TOKEN`). The Fly app secrets are
`BUCKET_NAME` and the `AWS_*` Tigris credentials, plus
`GITHUB_APP_WEBHOOK_SECRET` (`docs/phase-0-human-steps.md` section 1) and
`ANTHROPIC_API_KEY`, which the retired shadow phase set with `fly secrets
set` and which is kept for the loop's Claude proxy, and, only when the
warden's reviewer is wanted, `OPENAI_API_KEY`. With the loop off, chuck
reads only the webhook secret; turning it on means setting every
reference in `config/chuck.yaml` outside `setup_app`. The stale Slack secrets are unset by
`docs/phase-0-human-steps.md` section 5. The loop's secrets are listed in
the delivery loop spec's "Rollout / Phase 0", plus each repo's validate
credentials in `LOOP_ENV_<OWNER>_<REPO>` (served only in a validate run's
spec, never in a Machine's config); their setup steps are
`docs/phase-0-human-steps.md`. The setup App's `CHUCK_SETUP_CLIENT_ID` and
`CHUCK_SETUP_CLIENT_SECRET` (README, "The setup App") are apart: the loop
does not wait for them. The `production` environment also holds
`FLY_WORKERS_DEPLOY_TOKEN`, a deploy token for `chuck-workers` that CI uses
only to push the worker image; chuck's own `FLY_WORKERS_API_TOKEN` is a
separate token for the same app. `config/chuck.yaml` names secrets only as
`${VAR}` references, which `internal/config` enforces. `deploy/fly.toml` `[env]`, `Dockerfile` `ENV` and `config/`
are committed and baked into the image, so they hold non-secret settings
only. Local runs are the one exception to the two places: a developer's
credentials (the dev GitHub App's webhook secret) sit in a `.env` at the
repo root that `cmd/chuck` loads at startup. It is copied from the
committed `.env.example`, which holds empty placeholders only. Never commit
a secret, `.env`, a `.db` file or `data/`. `.gitignore` and `.dockerignore`
exclude the last three, so `.env` never enters a Docker build context,
which `make deploy` sends to Fly's remote builder.

## Known gaps

- **open:** worker egress is not enforced yet. `chuck-worker`'s allowlist
  proxy (#62) is report-only: it logs hosts off the run's allowlist and
  lets them through, so a prompt-injected run can still send what it
  holds to any public host over HTTPS: its GitHub token and, for
  validate, the repo's `LOOP_ENV_<OWNER>_<REPO>` test credentials. Only
  private addresses and the Machine's own are refused already (#68). The
  Fly policy on `chuck-workers` closes every port but tcp 443 and DNS,
  with no destination limit. Until the proxy enforces, give validate
  throwaway test credentials only.
- **accepted:** with `auto_merge` on in a repo's `loop.json`, a clean
  fresh review merges a pull request that changes no risk path with no
  person (Clark, 2026-12-14). A prompt-injected review that reports no
  findings can therefore merge such a change; risk paths, a comment that
  does not say "No issues found" at the head, a finding counted that the
  comment does not list, a skill not run and a check
  already failed still hold it for a human. A non-required check that
  fails after the review does not: consumer repos must require every
  check that should block a merge. `auto_merge` is off
  unless a repo sets it.
- **open:** Docker base images (`Dockerfile`, `deploy/worker.Dockerfile`) use
  mutable tags, not digests. This was recorded when the Phase 0 scaffold was
  committed.

## Release targets

- Fly.io app `chuck`, deployed by the CI `deploy` job on push to `main`.
- The worker image, pushed by the same job, just before it, to
  `registry.fly.io/chuck-workers:sha-<commit>` (`deploy/worker.fly.toml`);
  chuck's deploy sets `CHUCK_WORKER_IMAGE` to it.
