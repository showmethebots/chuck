<!-- Fixture: the draft charter from showmethebots/docket PR 83 at 1d6998a. -->
# Docket charter

What Docket is, and every power it holds. A change that stays inside this
charter ships without Clark. A change that needs a power this file does not
grant is an architecture decision: Clark edits this file, and his approval of
that edit is his signature. The file's git history is the charter's version
history.

Only Clark changes this file. It sits under `.claude/`, which is a risk path
owned by `@cwinters8`. Builders read it and never edit it.

**Status: draft, in shadow.** Nothing enforces this file yet. chuck shows on
each pull request what it would need under this charter, next to today's
risk-path gate, which still decides. Clark signs v1 by approving the pull
request that adds it.

## Architecture

- One Cloudflare Worker (`src/auth/entry.ts`) serves the swipe app (static
  files in `public/`) and a REST API over one D1 database. An MCP endpoint is
  planned (#8): nothing serves one today.
- Two hosts and nothing else: `docket.showmethebots.com` (production) and
  `docket-dev.showmethebots.com` (dev). `workers_dev` and `preview_urls` stay
  off.
- Cloudflare Access signs in every request on every path. The Worker checks
  the identity again itself. The owner is Clark's login with the swipe app's
  audience. Everyone else is a poster, or is refused.
- TypeScript, Hono, Vitest, Playwright. GitHub Actions deploys dev on every
  push to `main` and production with `deploy-prod.yml`.

## Powers

The `charter` block below is what chuck's powers check reads. The list says
the same thing for people. Some powers are **planned**: nothing does them
today, and signing this charter approves building them without another
decision. Clark should strike any he does not want to pre-approve.

- **Data.** One D1 database (`DB`) per environment. A migration may add
  tables, columns and indexes. It may rebuild a table only exactly this way:
  create the new table with every column of the old one, copy with
  `INSERT INTO new SELECT <every old column> FROM old` and no `WHERE`, drop
  the old table, rename the new one to the old name. Any other `DROP`,
  `DELETE`, `TRUNCATE` or `RENAME` in a migration, and any edit to a
  migration that already shipped, is a decision.
- **Outbound calls.** Signed webhooks to hosts registered for a poster in
  `RECEIVERS`. Web push to the four browser push services is **planned**
  (#33): devices are stored today, but nothing sends a push yet. The Worker
  also fetches Cloudflare Access's signing keys from
  `showmethebots.cloudflareaccess.com` to check tokens. No other host.
- **Framing.** Framing `prs.showmethebots.com`, the PR feed's confirm box, is
  **planned** (#38). Today the Content Security Policy frames nothing.
- **Secrets and bindings.** `DB`, `ASSETS`, `VAPID_PUBLIC_KEY`,
  `VAPID_PRIVATE_KEY`, and one webhook secret per receiver, named in
  `RECEIVERS` (today `WEBHOOK_SECRET_E2E` on dev).
- **Identity and egress settings are kernel.** `wrangler.jsonc` holds who the
  owner is (`OWNER_EMAIL`, `ACCESS_AUD`), whose keys sign tokens
  (`ACCESS_TEAM_DOMAIN`), which service tokens may post (`POSTERS`), the dev
  test token (`TEST_OWNER_CLIENT_ID`), the receivers and their hosts
  (`RECEIVERS`), `run_worker_first`, `workers_dev`, `preview_urls` and the
  routes. So every Wrangler config is kernel (`wrangler.json`, which Wrangler
  reads before `wrangler.jsonc`, any other `wrangler.*`, and a
  `.wrangler/` redirect): any change to one goes to Clark. Plain settings
  (hours, time zone) could move to a file outside them later, so they ship
  freely.
- **The test setup is kernel.** The locked tests count only if they run, so
  `vitest.config.ts` and every other `*.config.*` file and the `tsconfig`
  files are kernel, and any change to `package.json` `scripts` is a decision.
- **Sending.** Webhooks to the poster that made the card, and (planned, #33)
  web push to the owner's own devices. No email, SMS, chat or payments.
- **GitHub.** None. Docket holds no GitHub token and calls no GitHub API.
- **Platform.** One cron (every minute), the two custom domains, static
  assets. A new binding or cron is a decision.
- **Dependencies.** The packages listed, from `registry.npmjs.org` only.
  A new package is a decision. Any version, new or bumped, of a direct or a
  transitive package (read from the lockfile) must be at least 14 days old.
  A git, tarball, file or link spec, an `overrides` or `resolutions` entry, a
  root `preinstall`, `install`, `postinstall` or `prepare` script, or any
  change to `.npmrc` or to `package.json` `scripts`, is a decision. Install scripts run today only for
  `esbuild`, `workerd` and `fsevents` (see Known gaps).

```charter
version: 1
hosts:
  - web.push.apple.com
  - fcm.googleapis.com
  - updates.push.services.mozilla.com
  - "*.notify.windows.com"
  - showmethebots.cloudflareaccess.com
env:
  - DB
  - ASSETS
  - VAPID_PUBLIC_KEY
  - VAPID_PRIVATE_KEY
  - WEBHOOK_SECRET_E2E
frames:
  - prs.showmethebots.com
scopes: []
dependencies:
  - hono
  - jose
  - markdown-it
  - "@cloudflare/vitest-plugin"
  - "@cloudflare/workers-types"
  - "@eslint/js"
  - "@playwright/test"
  - "@types/node"
  - eslint
  - jsonc-parser
  - typescript
  - typescript-eslint
  - vitest
  - wrangler
min_age_days: 14
install_scripts: [esbuild, workerd, fsevents]
sends: [webpush, webhook]
kernel:
  - ".claude/**"
  - ".github/**"
  - "test/charter/**"
  - "**/AGENTS.md"
  - "**/CLAUDE.md"
  - "**/CLAUDE.local.md"
  - "**/.*"
  - "**/.*/**"
  - "plugin/**"
  - "**/wrangler.*"
  - "**/.wrangler/**"
  - "**/*.config.*"
  - "**/tsconfig*.json"
  - "**/jsconfig*.json"
  - "**/node_modules"
  - "**/node_modules/**"
  - "**/npm-shrinkwrap.json"
  - "**/binding.gyp"
```

The kernel keeps every structural risk path Docket has today: every dotfile
(`.mcp.json`, `.npmrc` and the rest), a vendored `node_modules` that could
shadow a package such as `jose`, `npm-shrinkwrap.json` (which `npm ci` prefers
over the lockfile) and `binding.gyp` (an implicit install script). The risk
paths it does not keep are covered by the powers above (packages, migrations)
or stay until their locked tests land (Known gaps).

`hosts` is every host Docket's code may call: the push services and the
Access team domain, for its signing keys. Docket's own two hosts are named
only in `wrangler.jsonc` routes and the workflows, both kernel. Receiver hosts are not in `hosts`: they live
in `RECEIVERS` in `wrangler.jsonc`, which is kernel, so adding one always goes
to Clark.

## Rules

The rules from AGENTS.md and the project profile's trust boundary, written so
a test can hold each one. The tests that hold them go in `test/charter/`,
which is kernel: builders may not edit them, and a change that would need them
changed is a decision. Here "the owner" always means Clark (his login with the
swipe app's audience), never a card's poster.

Writes and cards

1. Nothing but the shared functions in `src/cards.ts` and `src/devices.ts`
   writes to D1.
2. Whose card it is rests on `posted_by` alone, set from the identified
   caller, never from the request body or `source`.
3. A card needs a title, a `context`, and a body or at least one link. The
   API refuses it otherwise.
4. Any caller may read every card, but picks up answers (`GET /api/answers`)
   only for its own cards.
5. Only the caller that posted a card may change or withdraw it, the owner
   included.
6. An answer counts only for the revision the owner saw. An answer that names
   no revision is to revision 1.
7. Card text is rendered with `textContent`, never as an HTML string.

Who may do what

8. Only the owner may answer, snooze or undo a card, or list, add or remove
   the devices that get notifications.
9. Every decision about who is calling, or what they may do, is made in
   `src/auth/`. Routes read the caller with `callerOf`.
10. `src/auth/entry.ts` checks every request before a route sees it, refuses
    by default, and holds the only list of requests answered without an
    identity: `GET /healthz`, which returns the commit and no card data.
11. `GET /api/me` returns only the caller's `role` and `name`.
12. A request other than `GET` or `HEAD` with another origin's `Origin` is
    refused, so a route that changes something never takes `GET`.
13. Static assets are served only after the Worker runs (`run_worker_first`).
14. On dev only, one configured test service token may act as the owner. The
    `Docket-Test-Role: poster` header only lowers it to a poster and does
    nothing for any other caller. Production refuses `TEST_OWNER_CLIENT_ID`:
    every request answers 500.

Calls out

15. Webhooks are HMAC-SHA256 signed over the timestamp plus the body, with a
    secret per receiver, and go only to a host registered for the card's
    poster, checked when the card is written and again when sent.
16. `http://localhost` receivers work only with `LOCALHOST_RECEIVERS` on a
    local server, which `wrangler.jsonc` never sets.
17. No redirect is followed, and no receiver's reply is stored.
18. A device's address must be on a push service named in `src/auth/`, and no
    response holds a device's address or keys.

GitHub and the page

19. Docket never acts on GitHub as Clark. A right swipe alone never adds a
    label. Code that embeds the PR feed's confirm box or reads its result
    lives only in files or folders whose name contains `labeler`.
20. The swipe app's whole Content Security Policy is built in one file whose
    name contains `csp`.
21. No secret appears in the repo, an issue, a pull request or a log.

## Known gaps

- **The rules have no locked tests yet.** `test/charter/` does not exist. Until
  a rule has its test there, the files it guards stay on today's risk paths
  (`src/auth/`, the `csp` and `labeler` files, migrations), and this charter
  does not replace them. A rule leaves the risk paths only when its test
  lands.
- **Install scripts run in CI.** `npm ci` in `ci.yml` and `deploy-prod.yml`
  runs install scripts, so `esbuild`'s and `workerd`'s run in CI and in the
  deploy job. Only chuck's validate passes `--ignore-scripts`. The checks pass without them. Closing
  this takes Clark changing the workflows to `npm ci --ignore-scripts`, after
  which `install_scripts` becomes `[]`.

## What a builder does with this

- Build anything inside the powers. Leave every dotfile (`.claude/`,
  `.github/`, `.npmrc`, `.mcp.json`), the Wrangler, test and TypeScript
  configs, `package.json` `scripts`, `node_modules`, `npm-shrinkwrap.json`,
  `binding.gyp`, `plugin/`, `AGENTS.md`, `CLAUDE.local.md`, `CLAUDE.md` and `test/charter/` alone, even
  to note what you built (that goes in the README).
- If the work needs a power that is not here, or a rule here is wrong, say so
  in the pull request under "Charter change needed", in one or two plain
  sentences. Clark decides it as an architecture call.
