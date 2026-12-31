# config

chuck-wide configuration, changed only by pull request.

- `chuck.yaml`: the humans chuck trusts, the GitHub Apps it acts as, where
  workers run, the monthly spend caps, and `spend.prices`: what the
  Claude proxy charges a run per million tokens, by model. A launch on a
  model with no price escalates, and a response on an unlisted model is
  priced at the dearest listed, so add a model here before a repo's
  `loop.json` names it. `${VAR}` is the only
  substitution and resolves from the environment; `private_key`,
  `oauth_client_secret` and `setup_app.client_secret` may only be
  references. `code_owner` (required) is the GitHub login or `org/team`,
  without the `@`, that every repo's CODEOWNERS must name: a repo's setup
  writes it (#115), `chuck repo doctor` checks it unless `--code-owner`
  says otherwise (#167), and chuck assigns no work in a repo that names
  another (#168).
  `warden` names the OpenAI model that reviews kernel changes in shadow
  (#200), its reasoning `effort`, its price per million tokens and
  `monthly_usd`, a cap of its own apart from `spend`. The key is not here:
  it is `OPENAI_API_KEY` in the environment, and without it, or without
  this section, the warden runs its rules alone and passes nothing. A
  `claude` model is refused, since Claude writes the changes it judges.
- `loop.schema.json`: the JSON Schema for a consumer repo's
  `.claude/loop.json`, for editors and consumer CI. chuck's own validator
  in `internal/config` decides, and a test keeps the two agreeing.

Risk-path globs in `loop.json` are matched from the repo root
(`package.json` is the root file only; `**/package.json` is any), and
`.claude/**` and `.github/**` are risk paths in every repo whatever the
file lists. A line break in a file name hides nothing: `*`, `?` and `**`
match it.

`auto_merge` in `loop.json` decides who merges a pull request whose
fresh review of the head is clean. On, chuck merges it with no person
unless something holds it: a risk path changed, more files than GitHub
lists, a review whose comment does not say "No issues found" at the head
(one that withheld its findings, or posted none), a review that counted
findings its clean comment does not list, a review skill not run,
or a check on the head that had already failed when the review ended.
After that GitHub's auto-merge waits only for the checks the repo's
ruleset requires, so require every check that should block a merge. Off (the
default), or when anything holds it, it waits in `awaiting-merge` for a
human's approval of the reviewed head. `auto_merge` lives in `loop.json`,
a risk path, so a builder cannot turn it on itself. GitHub must let it
through too: a repo whose ruleset requires a code-owner review of every
file still waits for that review.

chuck turns the loop on only when every `${VAR}` in `chuck.yaml` outside
`setup_app` resolves, the OAuth ones included; until then it serves `/healthz`, stores webhook
deliveries as handled, and acts on none of them. Each tick it reads every
installed repo's `loop.json` from the default branch: a repo is in the
loop exactly when that file exists, is valid, and names the repo's real
default branch. Deleting the file is how to take a repo out; there is no
off switch that a later tick would not undo.

`validate.setup` in `loop.json` is run by `chuck-worker`, not by the
validator, after the clone and before claude starts: `bash -c` as the
image's non-root user, with the repo's test credentials, `DEV_URL` and
`BASE_URL` (both the dev URL), for at most half the run's time. So it
cannot use `--with-deps` (the image has Chromium's system libraries;
validation refuses it), and its output is kept as evidence, so it must not
print credentials. If it fails the run goes on, and the validator reports
what it cannot run as `undetermined`. `validate.e2e_command` is run by the
validator, whose only test tools are `npx playwright` and `node`, so it
must start with one of them; `BASE_URL` is already set, so
`npx playwright test` reaches dev.

`egress` in `loop.json` lists the hosts a repo's workers may reach beyond
the ones chuck always allows: chuck itself, `github.com`,
`api.github.com`, `codeload.github.com`, `objects.githubusercontent.com`
(`worker.BaseEgress`), and for validate the `dev_url` host. Add package
registries, the CDNs and scripts the dev app loads, and browser download
hosts. An entry is a host name, `*.domain` (subdomains only, at least two
labels), or either with `:port`; without a port it allows 80 and 443. At
most 100 entries. A wildcard over a public suffix is refused, including
shared hosting such as `*.github.io`, `*.cloudfront.net` or
`*.vercel.app` (`golang.org/x/net/publicsuffix`): any tenant could get a
host there and receive a worker's tokens. A wildcard one level up, such as
`*.amazonaws.com`, is accepted but never matches past a suffix below it
(`anyone.s3.amazonaws.com` stays refused at the proxy). List those hosts exactly
(`d111111abcdef8.cloudfront.net`). Every entry, wildcards included, is a
place a prompt-injected worker can send what it holds, so approve each one
as such. A host whose addresses are all private, or the worker Machine's
own, is refused even when it is listed or is the `dev_url` host (#68).
chuck serves the run's whole list to the worker in its
spec (#62). Because `loop.json` is a risk path, a repo cannot widen its
own list without a human approving the change.

`labels` in `loop.json` is optional. It pins the labels a builder counts,
`builder:<name>` and `priority:p0` to `priority:p3`, to their numeric GitHub
ids, one id per name (#115). chuck only checks the shape; minions is to read
it.

`deploy` and `validate` go together: leave both out and the repo is
merge-only (#89). A merged PR goes straight from `merging` to `done`, with no dev
deploy, validation, promotion or ratchet, so `auto_promote` and `ratchet`
must be off there; a repo that deploys from its default branch through
its own CI needs nothing more.

Check everything with `make validate`, or a consumer's file with
`go run ./cmd/chuck validate path/to/loop.json`.

The project-manager framing's `routes.yaml`, `policy.yaml` and `slack.yaml`
are retired. `chuck validate` refuses a directory that still holds one.

`builders` in `chuck.yaml` lists the builder Apps (#73): Apps that write
code and open pull requests on their own branches, which chuck then
reviews and delivers. chuck never pushes to a builder's branch. Each entry
has a `name` (lowercase, at most 40 characters: it is the tail of the
`builder:<name>` label), the App's `app_id`, `bot_id` (the numeric id of
the App's `<slug>[bot]` user, the author GitHub puts on its pull requests
and events, from `gh api '/users/<slug>%5Bbot%5D' --jq .id`), and
`branch_prefix`, ending in `/`. No two prefixes may overlap, so every branch has at most one writer
(chuck itself never pushes); a bot is never also in `humans`. One App may
carry several builders, as the minions' shared `smtb-builder` does: each
entry repeats the App's `app_id` and `bot_id`, and chuck tells them apart by
the PR's head branch, so a handoff counts for the builder whose
`branch_prefix` holds it (and chuck's record must have assigned that
builder). An App listed twice must name the same bot each time. At most 20. `builders` in a
repo's `loop.json` names which of them build there; a name chuck.yaml does
not list makes the repo's config invalid (`chuck validate` reports it too).
`self_start: true` on an entry (default false) lets that builder open a PR for
an issue chuck never assigned it (#89): a PR that closes exactly one open
issue with no loop item starts it in `in-pr` and the PR in `review`, skipping
the approval gate. Set it only for an App whose key nobody else can reach;
never for a shared App (validation refuses it on an App with more than one
entry).
The repo's `loop.json` must also name the builder, and its App must pass the permission check, or the PR is not taken.
A self-started issue needs `AC-n` lines in a repo that validates; in a merge-only repo it needs none.
In a repo with no builders, approved issues wait in `unstaffed` until one
is named. Otherwise chuck first runs `chuck repo doctor`'s checks on the
repo itself (#168), with `code_owner` above as the owner CODEOWNERS must
name: while one misses, approved issues wait in `ready` and the repo's page
on the dashboard says what to fix. One of those checks is the App permission
check below, on every builder the repo names, so a single refused builder
holds the whole repo. Then chuck assigns each ready issue, of the builders
whose permissions it has checked and passed, the one with the fewest active
items; only when none passes just after doctor did does the issue escalate,
with each builder's reason.
chuck reads them from GitHub's App endpoint, using the login of
`bot_id`, with its own installation token (an App chuck cannot see is a
404 and is refused; a private App in the same org reads fine, #95). It
refuses a builder when that App is not `app_id`, when the read fails, or
when it holds `statuses: write` (`statuses: read` is fine: it cannot forge
`chuck/loop`), `checks: write`, `actions: write`, `workflows`, `administration`,
`organization_administration: write` (it manages org rulesets),
`repository_custom_properties: write` or `organization_custom_properties`
(org rulesets can target a repo by custom property). A read that fails
with a 5xx, a rate limit or no answer (a timeout, a refused connection)
is trusted for 2 minutes, after two more tries unless it timed out. Any
other read is trusted for 15 minutes. A builder App need not be public.
