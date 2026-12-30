<!-- markdownlint-disable-next-line -->
<p align="center"><img src="docs/chuck.png" alt="chuck, a woodchuck project manager holding a checklist" width="200"></p>

# chuck

chuck is a delivery loop for AI coding agents. It takes a GitHub issue and
moves it through intake, a builder's pull request, review, merge, validate and
promote. Builders (separate agent Apps) write the code; chuck never pushes to
their branches. Each stage chuck runs as a fresh Claude Code session on its own short-lived Fly
Machine, which reports a schema-checked verdict and is destroyed. Every
transition between stages is decided by ordinary Go code, never by a model.

The idea in one line: **agents do the work, code decides what happens next,
and a person approves anything risky.**

> **Status: in use on its first repos.** The loop runs in production on
> `showmethebots/docket`, where the Usher builder minion builds, and on
> chuck's own repo, where the Tinker builder minion builds
> (`.claude/loop.json`). Both are merge-only: chuck reviews each pull request
> and merges what its gate allows. On chuck itself every pull request still
> needs Clark's approval for now (its `CODEOWNERS` owns every path).

## Why

Letting an agent open, review and merge its own pull requests is useful
and dangerous in the same breath. The usual failure is not a bad diff. It
is an agent, or a prompt injected into one through an issue comment,
deciding on its own that a change is ready. chuck keeps that decision out
of the model's hands:

- A worker can only *report*. It never changes labels, merges or deploys.
- The merge gate is a commit status (`chuck/loop`) that only chuck can
  set, required by a branch ruleset that no App can bypass. The one bypass
  allowed is a repository admin's, to merge a pull request.
- A pull request merges with no person only when a fresh review of its
  exact head is clean and facts code can check agree: it touches no risk
  path (migrations, dependencies, CI, the loop's own config), the review's
  own comment says "No issues found" at that head, it ran every skill, no
  check had failed when it ended, and the repo turned `auto_merge` on.
  Anything else waits for a human approval of the exact commit that was
  reviewed, and the pending status says what holds it. After that, GitHub
  waits only for the checks the repo's ruleset requires.

## The loop

```mermaid
flowchart LR
  intake --> approval{{awaiting approval}}
  approval --> ready --> building --> review
  ready -->|no builder| unstaffed
  review -->|findings| changes[changes requested]
  changes -->|builder marks ready| review
  review -->|clean, nothing holds it| merging
  review -->|clean, held: risk path, auto_merge off, ...| merge{{awaiting merge}}
  merge -->|a human approves the reviewed head| merging
  merging --> validating --> prod{{awaiting prod approval}} --> promoting --> done
  building -.->|builder quiet| human([needs human])
  review -.-> human
  validating -.->|fail| human
```

Hexagons are where a person can be asked to approve. Any stage can escalate
to `needs-human`. The full state machine, including every entry, exit and
escalation, is in the
[design spec](docs/superpowers/specs/2026-11-03-delivery-loop-design.md).

## Design choices worth a look

| Where | What it does | Why |
| --- | --- | --- |
| `internal/loop` | `Transition` is a pure function: item, config, input and gathered facts in; state changes and effects out. | Every rule is a table test. `TestPackageImportsNoIO` fails the build if the package imports a network, database or filesystem package. |
| `internal/loop` | Merge gate. A clean review of the head turns `chuck/loop` `success` only when nothing holds it (a risk path, a review comment that does not say "No issues found" at the head, a finding counted that the clean comment does not list, a review skill not run, a check already failed, `auto_merge` off); otherwise it goes pending, naming each hold, until a human approves the reviewed head. | A model's clean verdict can merge only what code has checked touches no risk path, so a prompt-injected stage cannot merge a migration once checks go green. Approval of any other commit is ignored. |
| `internal/engine` | The new state and its transition row are committed before any GitHub call. A failed effect leaves the item where it was committed, with the error on the row, and the tick retries it; after three failing ticks the item goes to a human. Approval withdrawal instead logs the failure and keeps retrying unfinished steps, even after closure. | chuck is never behind its own database, and every effect is safe to run twice: labels converge, a mention looks for its own marker, a merge re-reads the PR and never merges a head that moved. |
| `internal/engine` | GitHub does not retry a failed webhook delivery, so every tick also replays what a lost one would have done: a human's label or approval, a merge, a deploy run. | The tick can recover these events, except a lost `loop:ready` label on an issue edited after it was labeled: that one waits for a new approval (dashboard Approve, or remove the label and add it again). If the head moved while merging and no signed push identifies its sender, chuck withdraws approval and waits for that delivery or a human. |
| `internal/engine` | Before an issue goes to a builder, chuck runs `chuck repo doctor`'s checks on the repo with its own App's token (#168). While one misses, approved issues wait in `ready` and the repo's page names each miss and who can fix it; the next tick after the fix assigns them. | A repo's gates can be loosened after it was set up. A read that fails counts as a miss; only what chuck's App has no permission to read is "not checked", and the page says so rather than call it a pass. |
| `internal/loop` | An issue whose approved body says `Depends on: #12, #14`, on one line or as a heading or list, waits in `ready` until GitHub says those issues are closed, and the ones behind it go first (#176). If chuck cannot read an issue there, it holds this one and the dashboard says why. | A builder given the second half of a plan before the first is merged has to stop, or build part of another issue. |
| `internal/github` | Webhooks are checked against GitHub's published `hooks` IP ranges before the body is read, then by HMAC signature. For the events the loop acts on, the signed payload must also match the unsigned event header. | Layers fail closed: an empty secret rejects everything, and a captured body cannot be replayed as one of the events the loop acts on. |
| `.github/workflows/hook-ranges.yml` | A weekly job compares the built-in IP list with GitHub's and opens an *issue* holding the new list. It pushes no branch and opens no PR. | Actions never gets permission to create or approve PRs, so no workflow can satisfy a human merge approval. |
| `internal/github` | Worker tokens are minted per stage from a fixed permission set, and a token returned with any extra permission is refused. Symlinks are never followed when reading `loop.json`. | Least privilege per run, checked rather than assumed. |
| `internal/memory` | Run tokens and session cookies are stored only as sha256. SQLite runs in WAL mode on one connection, replicated by Litestream. | A copy of the database or its backup holds no usable credential. |
| `internal/config` | Config decodes strictly (unknown fields are errors) and reports every problem at once. Secrets may appear only as `${VAR}` references. | A typo can't silently turn a safety setting off, and config never holds a secret. |
| `internal/powers` | The powers check, in shadow (#196): for each open PR's head, a deterministic scan of what the change can newly do (a new outbound host, secret or binding, scope, dependency or install script, a package script or pin, a migration that loses or writes data, a way to send or charge, a cron or route, an edit to kernel files) against the repo's charter, `.claude/charter.md` on its default branch. The PR card shows it; nothing decides from it. | The charter asks "what can it do now that it could not before", not "which paths did it touch", so a change inside the powers a person signed could one day ship without them. Shadow first, to measure that on real PRs. |
| `internal/warden` | The warden, in shadow (#200): it judges a PR that changes the kernel (rules, CI, gates, the charter). Rules in code compare those files before and after: a workflow, job or step that is gone, may fail or runs less often, wider permissions, an unpinned action, a dropped risk path or owner, a changed charter, a skipped kernel test. What they cannot settle, a model of another family answers from the diff, the charter and the old kernel alone, never the issue or the PR's words. The PR card shows the verdict; nothing decides from it. | The files that check every other change need a stronger check than an ordinary one, and a person who will not read them is not one. A second model family does not share the first one's blind spots, and it cannot be talked round by prose it never sees. Shadow first, to learn how often it is right. |
| `.github/workflows` | Every Action is pinned to a full commit SHA. | The deploy job holds a Fly token, so a moved tag must not be able to reach it. |

The rules the code depends on are written down as invariants in
[AGENTS.md](AGENTS.md).

## How it was built

chuck is built with Claude Code, under the same discipline it is meant to
enforce. Each change starts as an issue, lands as a pull request with the
issue number in its title, and gets a code review and security review in a
fresh session before a person merges it. Commit messages record which
review findings each commit closes, so the history shows the review
rigor as well as the result. The shared review skills live in
`.claude/skills/`, vendored from
[cwinters8/agent-skills](https://github.com/cwinters8/agent-skills).

Earlier designs are kept rather than deleted. chuck started as a
project-manager agent (Haiku triage, Slack, routing tiers) and was
redesigned as the delivery loop in November 2026;
[docs/superpowers/README.md](docs/superpowers/README.md) explains which
documents are current and which are history.

## The setup App

`chuck-setup` is a second GitHub App, for setting repos up (#114). It is
separate from chuck's own App, which keeps its narrow permissions. chuck
uses it only as the person who asks, with their user access token, which is
held in memory for one apply and revoked when the apply ends. chuck never
holds a private key for it. The Set up page's **Apply**, the Create page's
**Create**, `chuck repo add --apply`, `chuck repo new --apply` and `chuck repo
org-setup --apply` (below) are what write with it. The Repos page's Refresh,
the two forms' Show plan and those commands without `--apply` only read.

**Refresh** on `/repos` signs you in to it (a step-up like an approval's),
reads every repo it can see for you, and revokes the sign-in. Each repo shows
its `merge-gate` value, the builders its `loop.json` names and
`chuck repo doctor`'s overall result, with doctor's full table one click away;
CODEOWNERS is held to `code_owner` in `config/chuck.yaml`, which is what a
setup writes, whoever presses. The page shows what the last Refresh saved,
to you alone, and reads nothing from GitHub until you press it again. A repo
that could not be read shows no result. Doctor's secrets check needs the
App's `actions`, `environments` and `secrets` read permissions; an App created
before the manifest asked for them needs them added in its settings, and
accepted on its installation, or that check misses on every repo.

Create and install it once, as an owner of the organization:

1. Open [internal/setupapp/create-app.html](internal/setupapp/create-app.html)
   from a clone, in your browser, and press **Create the App on GitHub**. It
   posts [manifest.json](internal/setupapp/manifest.json). For an
   organization other than showmethebots, change the two addresses that name
   it first. GitHub then sends you to the organization's App list with a
   `code` in the address; ignore it. Exchanging that code would hand you a
   private key, which chuck does not want. If the App is not in the list,
   create it there by hand with the manifest's permissions and no webhook.
2. In the App's settings, turn on **Enable Device Flow**, leave user token
   expiration on, and generate a client secret. Check that **Callback URL**
   is chuck's `/oauth/callback` (`https://chuck.fly.dev/oauth/callback`), which
   the dashboard's sign-in comes back to; an App created before the manifest
   named it needs it added.
3. Do not generate a private key unless GitHub will not install the App
   without one. If one exists, never give it to chuck, and keep it offline:
   GitHub's docs say an App's only key can be deleted only after another is
   made.
4. Install the App on the organization, for all repositories.
5. Set `CHUCK_SETUP_CLIENT_ID` and `CHUCK_SETUP_CLIENT_SECRET`, the values
   `setup_app` in `config/chuck.yaml` names. The loop does not wait for
   them.

**Set up**, beside a repo on `/repos` that is not set up yet, opens a form
with the settings of a repo's setup: stack, CI test command, builder, who
merges, extra risk paths, deploy and e2e (refused for now), the two models,
WIP limit and stale hours. **Show plan** takes the same kind of sign-in as
Refresh, reads the repo, revokes the sign-in, and shows each file as a diff
(the skill files by path only), the labels to make, the `merge-gate` value before and after, whether Allow
auto-merge will be turned on and the title of the setup pull request. It
writes nothing to GitHub. CODEOWNERS names `code_owner` from
`config/chuck.yaml`. The plan is held in memory, so a restart forgets it.

**Apply**, on the plan page, takes one more sign-in and makes those changes
as you: the labels, Allow auto-merge, `merge-gate`, then one pull request
from the `chuck-setup` branch, which you merge. When the plan makes a
builder's labels, their new ids are added to `loop.json` under `labels`.
If the repo changed since the plan was shown, nothing is applied and you
review a new plan. If a step fails, the result page says which were done,
and planning and applying again does the rest, using the same branch and
open pull request. That branch is chuck's: an apply replaces what else it
holds, keeping its history, except that it stops rather than undo a commit
someone else added to the open pull request. The result page links the pull request and shows
doctor's table, read after the apply. Setting `merge-gate` takes an
organization permission to edit custom property values, which an owner has.

**Create a repo**, a link on `/repos`, opens a form with a new repo's owner,
name and visibility (private unless you choose public) and the same settings,
except that a stack must be chosen. It is `chuck repo new` (below) with
buttons, and needs the same one-time org setup. **Show plan** signs you in,
checks the name, revokes the sign-in and shows the repo, every file of its
first commit, its labels and its `merge-gate`; it creates nothing. **Create**
takes one more sign-in and makes them as you, with no pull request. The result
page links the repo and shows each step and doctor's table, and the repo is on
`/repos` from then on. A name that is taken is said so and that repo is left
alone. If a step fails after the repo is made, the page says which, with a
button that plans the rest. An empty repo that a stopped creation left can also
be finished from the form, which asks first.

### Set up an existing repo from the CLI

```sh
chuck repo add --apply --builder tinker owner/repo
```

Then merge the pull request it links: that is the one step left. The org needs
its one-time setup and its two locks first (below).

With `CHUCK_SETUP_CLIENT_ID` and `CHUCK_SETUP_CLIENT_SECRET` set, it signs a
repo admin in to `chuck-setup` by device code, prints `chuck repo doctor`'s
table for the repo as it is and every change it would make, then makes them as
that person: the labels, Allow auto-merge, `merge-gate`, and one pull request
with the files. It revokes the sign-in however it ends. Without `--apply` it
stops after the plan and changes nothing.

If GitHub refuses a step, it names it and stops there, and running it again
does what is left. While the setup pull request is open, running it again links
the same one. It updates that pull request only if the default branch or the
settings changed since, and if someone else has added a commit to it, it changes
nothing there and says so. After the merge there is nothing left to change, and
it prints doctor's table of the repo as set up.

It is the engine behind the Set up page, with the same settings as flags:
`--stack`, `--test`, `--builder`, `--gate`, `--risk` (repeatable),
`--model-intake`, `--model`, `--wip` and `--stale`. `--deploy` is refused.
Without `--stack` it guesses from the files at the repo's root: `go.mod` is
`go`, `package.json` beside a `wrangler` file is `worker` (a Cloudflare Worker:
CI installs a browser when there is a Playwright config), `package.json` alone
is `node`, and anything else is `static`.

Besides npm's files, SQL and migrations, `worker` makes these risk paths: dot
files, `*.config.*`, `wrangler.*`, `tsconfig*.json`, `jsconfig*.json`,
`Dockerfile`, and any file or folder with `auth`, `access`, `identity` or `jwt`
in its name. A repo whose sign-in code has other names (`login.ts`,
`session.ts`) adds them with `--risk`.

The setup pull request holds `ci.yml`, `loop.json`, CODEOWNERS and the
skills chuck vendors for itself (`.claude/skills/` and `.claude/skills.json`,
embedded in the binary, so at chuck's own pin). The CLI names the skill files
and prints every other file in full. It also adds `AGENTS.md`, `CLAUDE.md`
and `.claude/project-profile.md`, written from the settings alone; one the
repo already has is listed as kept and left alone.

A repo keeps its own CI and code owner rules (#191). Its own `ci.yml`, or any
workflow with a `ci` job on pull requests, stays as it is, and chuck's is not
added. chuck's gate waits for that `ci` job and no other. So there is no plan
for `--gate chuck` while the repo has a `ci.yml` of its own and no workflow
with that job, while two workflows have one, chuck's own `ci.yml` included, or
while the gate cannot wait for it: a filter keeps it from some pull requests,
or GitHub can skip it and take it as passed. Its CODEOWNERS rules stay below
chuck's, each with `code_owner` added, as doctor asks. Three kinds go: rules
that name nobody, `code_owner`'s own `*` under `--gate chuck`, and, under that
gate and only when no rule names anybody else, `code_owner`'s own rules for
risk paths the new `loop.json` leaves out. The plan notes each of these, who
else can approve by a rule that stays, and any setting, builder or risk path of
the repo's `loop.json` that the new one leaves out.

### Create a new repo from the CLI

```sh
chuck repo new --stack go --builder tinker org/name           # the plan; creates nothing
chuck repo new --apply --stack go --builder tinker org/name   # creates the repo
```

It needs `CHUCK_SETUP_CLIENT_ID`, `CHUCK_SETUP_CLIENT_SECRET` and
`GITHUB_APP_ID` (chuck's App id, or pass `--chuck-app-id`) in the environment,
and the org's one-time setup (below) done: the org's
`merge-gate` is what gates the new repo, so it refuses an org without it. It
signs you in the same way, as someone who may create repos in the org and set
`merge-gate`, which an owner may.

It prints the repo (private, or public with `--public`), its settings, its
labels, and every file of the one seed commit its `main` starts with, the skill
files by name. With `--apply` it then makes them as you, a line for each step,
and ends with the repo's address and `chuck repo doctor`'s table for it. It
exits non-zero if any check misses. There is no pull request and no ruleset on
the repo itself. The seed's own `ci` run may fail until the project's files,
such as `go.mod`, are in.

The seed goes in while `merge-gate` is `owner`, and only then does the repo
move to `chuck`: chuck's gate requires checks, and GitHub refuses a push that
creates a branch without them.

If GitHub refuses a step, it names it, what was made and why. Until the seed
commit is in, the same command does what is left. After that, `chuck repo add
--apply` with the same settings does. It never touches a repo that already has
commits.

The flags are those of `chuck repo add`, but `--stack` is required, since there
are no files to guess from.

### Set up the org

Once per organization, as an owner, with `CHUCK_SETUP_CLIENT_ID`,
`CHUCK_SETUP_CLIENT_SECRET` and `GITHUB_APP_ID` (chuck's App id, or pass
`--chuck-app-id`) in the environment:

```sh
chuck repo org-setup showmethebots                              # the plan; changes nothing
chuck repo org-setup --apply --code-owner <login> showmethebots  # makes the changes
```

It signs you in with a device code and revokes that sign-in when it ends.
In this order, it defines the org property `merge-gate` (`owner` or `chuck`,
default `owner`, set by org owners only), creates the org ruleset
`chuck gate` for repos set to `chuck`, and retargets the owner-reviewed
ruleset from its list of repo names to `merge-gate=owner`. The plan names
the repos that ruleset does not bind today and will, and apart from them any
its branch condition may not match. Nothing else in that
ruleset changes. Before the first write, what the writes replace is saved to
a JSON file in `--state-dir`, so a ruleset can be put back. Then `doctor`
reads, through `gh`, each repo whose effective rules changed. A second run
changes nothing.

`chuck gate` requires code-owner review with 0 approvals, the CI job `ci`
(`--ci-job`) from GitHub Actions and `chuck/loop` from chuck's App, and
blocks deletion and force push. Rules and required checks you add to it
stay on a later run. So give the same `--ci-job` each time: a run with
another name requires both until you remove the old one. Repository admins, and nobody else, may
merge a pull request past it; `doctor` accepts that one bypass.

`org-setup` does not make two rulesets that chuck also needs: `doctor`
misses without them, and chuck gives out no work in a repo with a miss
(#168). Make them once for the org, as an owner:

- **A branch lock** that restricts creations and updates on every branch
  but the default one and the lanes of the builders your repos name
  (`refs/heads/builders/<name>/**` and `refs/heads/builders/<name>/**/*`).
  Two rulesets do too: a lock that leaves out all of `builders/**`, and a
  second on `builders/**` that leaves out only those lanes. `doctor` then
  marks one row `review`, which holds nothing.
  Let org owners bypass it: setting up a repo makes a `chuck-setup` branch as
  the person who pressed Apply. Never let a builder's App bypass it.
- **A tag lock** that restricts creations, updates and deletions of every tag.

`chuck repo doctor` names what is still open.

## Layout

```text
cmd/chuck/          entrypoint: `run` (server), `validate` (config and loop.json check), `repo doctor` (is a repo ready for chuck, read-only; #96), `repo add` (plan a repo's setup or, with `--apply`, make it; #115), `repo new` (plan a new repo or, with `--apply`, create it; #144, #145), `repo org-setup` (one-time org gates; #114)
cmd/chuck-worker/   the worker image's entrypoint: spec, token, clone, claude, verdict
agentskills.go      embeds `.claude/skills`, which `repo add` copies into a repo
internal/config/    config/chuck.yaml and per-repo .claude/loop.json: strict decoding, validation
internal/doctor/    `chuck repo doctor`: the read-only readiness checks, one row each, through a Reader (gh; a chuck-setup sign-in: the Repos page's Refresh, `repo add`; or chuck's own App, before it assigns work, #168)
internal/loop/      the pure Transition function, stage prompts and verdict schemas
internal/engine/    the I/O around Transition: webhook mapping, facts, the effect executor, the tick
internal/github/    GitHub App client, worker tokens, webhook receiver and IP allowlist
internal/memory/    SQLite state (WAL, embedded migrations)
internal/powers/    the powers check, in shadow: what a PR can newly do, and whether the repo's `.claude/charter.md` grants it (#196)
internal/warden/    the warden, in shadow: whether a change to the kernel weakens a check; rules, the reviewer's prompt, the verdict (#200)
internal/wardenproc/ runs the warden's rules and the powers check each in a process of its own, with no secrets, a user of its own and a memory and time limit
internal/openai/    the one OpenAI call chuck makes: the warden's review
internal/setupapp/  the chuck-setup App: user-token client, device flow, manifest, `orgsetup` (#114), and `repoadd`, which plans and applies a repo's setup (#115) and creates a new one (#143, #144, #145)
internal/web/       HTTP server: /healthz, the webhook mount, the worker run API, the dashboard login (GitHub OAuth, sessions, CSRF), pages and action buttons, heartbeat
internal/worker/    stage workers: launchers, run API, watcher, Claude proxy
internal/egress/    the worker's allowlist proxy and network namespace (#62; report-only)
internal/e2e/       the end-to-end loop test, behind the `e2e` build tag (`make e2e`)
internal/preset/    stack presets (worker, node, go, static): the CI workflow, loop.json, CODEOWNERS and agent files for a repo (#115)
config/             chuck.yaml (chuck-wide, changed by PR) and loop.schema.json (for consumers)
deploy/             fly.toml, Litestream config, entrypoint, worker image, restore check
docs/               human steps, specs and plans
```

## Development

Requires Go (the version in `go.mod`). Docker is needed only for the image
targets, and golangci-lint for `make lint`.

```sh
make test       # vet + race tests
make lint       # govulncheck (pinned, fetched on use), then golangci-lint
make vuln       # govulncheck alone
make e2e        # one issue from intake to done: real engine and worker binary, fake GitHub and claude
make validate   # check the shipped config
make run        # chuck locally, state in ./data, no Litestream
make smoke      # build image, run the Litestream restore check
make skills-check  # vendored agent skills match the pinned ref
make skills-sync   # re-vendor them after bumping the ref
```

### Running locally

`make run` with no `.env` starts chuck without the webhook, which is enough
to see `/healthz`. To receive real GitHub traffic you need your own GitHub
App and a tunnel; the one-time setup is in
[docs/phase-0-human-steps.md](docs/phase-0-human-steps.md), "Dev App".
Each session after that:

1. `cp .env.example .env` the first time, then fill in what you need. An empty
   file runs chuck without the webhook. Variables set in your shell override `.env`, and so does the
   `CHUCK_HEARTBEAT=5s` that `make run` sets.
2. For real GitHub traffic, start the tunnel:
   `ngrok http --url=<your-domain> 8080`.
3. `make run` from the repo root.

Webhook deliveries made while the tunnel is down fail and are not retried;
redeliver them from the dev App's **Advanced** → **Recent Deliveries**.

Deploying: see [deploy/README.md](deploy/README.md).

## License

[MIT](LICENSE).
