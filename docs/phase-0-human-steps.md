# Phase 0: manual steps for Clark

What a person must do before the delivery loop
(`docs/superpowers/specs/2026-11-03-delivery-loop-design.md`, "Rollout /
Phase 0") can run in production, in the order the steps become possible.
Run every `fly` command from the repo root. Sections marked **(done)** are
already true of production and are kept so the setup can be rebuilt.

chuck runs the loop only when every `${VAR}` in `config/chuck.yaml`
outside `setup_app` resolves, so nothing here spends Claude credit until the last of those is
set. Until then `/healthz` works, deliveries are stored as handled and
nothing acts on them.

## 1. GitHub Apps (done)

chuck receives GitHub activity through GitHub Apps. A private App can only
be installed on the account that owns it, so production has two, both
sending to `https://chuck.fly.dev/webhooks/github` with one webhook secret:

- `chuck-showme-bot`, owned by `showmethebots` (formerly `orionsbelt-dev`),
  installed on all `showmethebots` repositories. This is the App the loop
  acts as (`apps:` in `config/chuck.yaml`).
- `chuck-winters`, owned by `cwinters8`, installed on `agent-ci-kit` and
  `agent-skills`. It only delivers webhooks.

The webhook secret is the Fly secret `GITHUB_APP_WEBHOOK_SECRET`. To rotate
it, make a new one, set it on both Apps (**General** → **Webhook secret**)
and on chuck. Secrets in these steps go through a variable, never on the
command line, so they stay out of shell history:

```sh
S=$(openssl rand -hex 32); printf '%s' "$S" | pbcopy   # paste into both Apps
fly secrets set -c deploy/fly.toml GITHUB_APP_WEBHOOK_SECRET="$S"
unset S
```

To recreate an App: **New GitHub App** under the owner's settings, Webhook
URL and secret as above, Repository permissions as in section 3, events
Issue comment, Issues, Pull request, Pull request review, Pull request
review comment, Push and Workflow run (not Check run, Check suite or
Status), installable only on that account. GitHub makes an App generate a
private key before it can be installed; only `chuck-showme-bot`'s goes to
chuck (section 3), any other is deleted.

### Dev App, for local testing

Only needed to run chuck on a laptop against real GitHub traffic.

1. `brew install ngrok`, sign up at https://ngrok.com, and save the
   authtoken from the dashboard:

   ```sh
   read -rs 'S?ngrok authtoken: '; echo   # zsh; in bash: read -rsp 'ngrok authtoken: ' S
   ngrok config add-authtoken "$S"
   unset S
   ```

2. In the ngrok dashboard → **Domains**, claim the free static domain
   (`….ngrok-free.app`). It stays the same across sessions.
3. Start the tunnel: `ngrok http --url=<your-domain> 8080`.
4. Create an App as above with: name `chuck-showme-bot-dev`; **Webhook URL**
   `https://<your-domain>/webhooks/github`; a **new** secret from
   `openssl rand -hex 32`, in your local `.env` (copied from `.env.example`)
   as `GITHUB_APP_WEBHOOK_SECRET`; read-only permissions; **Install** on
   `showmethebots` → **Only select repositories** → `demos`.
5. In `.env`, set `CHUCK_WEBHOOK_ALLOW_ANY_IP=1`. Deliveries through a
   tunnel arrive from the tunnel, not GitHub's IP ranges, and there is no
   Fly proxy to set `Fly-Client-IP`, so without it every delivery gets 403.
   The signature is still checked. Never set it on Fly.
6. Run chuck from the repo root with `make run`. Later sessions follow
   "Running locally" in the [README](../README.md#running-locally).

## 2. The `chuck-workers` app (done 2026-12-09)

Workers run model-driven code, so they get their own Fly app on their own
private network: on the organization's default network a worker could
reach chuck directly, skipping the Claude proxy and `Fly-Client-IP`, and
every other app over its private address.

1. Create the app. No Machines, no public IPs, no secrets: chuck creates
   one Machine per run and it destroys itself.

   ```sh
   fly apps create chuck-workers --org personal --network chuck-workers
   fly ips list -a chuck-workers   # want: none
   ```

2. Add the egress floor (#62) before any worker runs; a policy applies to
   Machines started after it. No `flyctl` command sets one.

   ```sh
   curl -sS https://api.machines.dev/v1/apps/chuck-workers/network_policies \
     -H "Authorization: Bearer $(fly auth token)" \
     -H 'Content-Type: application/json' \
     --data '{
       "name": "egress-floor",
       "selector": { "all": true },
       "rules": [
         { "action": "allow", "direction": "egress",
           "ports": [
             { "protocol": "tcp", "port": 443 },
             { "protocol": "udp", "port": 53 },
             { "protocol": "tcp", "port": 53 }
           ] }
       ]
     }'
   ```

   Once an egress rule exists every other egress port is denied. Fly rules
   have no destination, so HTTPS stays open to every host: this is a port
   floor under `chuck-worker`'s own allowlist, not a destination limit.
   Check it on the first worker Machine: `curl -sI https://example.com`
   works and `curl -m 5 -sI http://example.com` times out.

3. Give chuck a token for the workers app only. chuck uses it for the
   Machines API and never hands it to a worker.

   ```sh
   T=$(fly tokens create deploy -a chuck-workers -x 8760h \
     -n 'chuck launcher (FLY_WORKERS_API_TOKEN on chuck)')
   printf 'FLY_WORKERS_API_TOKEN=%s\n' "$T" | fly secrets import -c deploy/fly.toml --stage
   unset T
   ```

   `--stage` waits for the next deploy instead of restarting chuck. The
   token expires 2027-12-09; make a new one the same way before then and
   revoke the old one (`fly tokens list -a chuck-workers`).

4. Give CI a separate token to push the worker image, on the `production`
   environment beside `FLY_API_TOKEN` (Settings → Environments →
   production):

   ```sh
   fly tokens create deploy -a chuck-workers -x 8760h -n 'chuck CI worker image push' \
     | gh secret set FLY_WORKERS_DEPLOY_TOKEN --env production -R showmethebots/chuck
   ```

5. Push a first worker image, so the app's registry exists before CI's
   first push. CI does the same on every deploy
   (`deploy/worker.fly.toml`).

   ```sh
   fly deploy . -c deploy/worker.fly.toml --build-only --push \
     --dockerfile deploy/worker.Dockerfile --remote-only \
     --image-label sha-$(git rev-parse HEAD)
   ```

## 3. Give `chuck-showme-bot` its key, permissions and OAuth client

Open https://github.com/organizations/showmethebots/settings/apps/chuck-showme-bot.

1. **Permissions & events** → **Repository permissions**. These are
   `github.ChuckPermissions`; chuck mints narrower tokens from them for
   itself and each worker stage.
   - Actions: **Read and write**
   - Checks: **Read-only**
   - Contents: **Read and write**
   - Issues: **Read and write**
   - Metadata: **Read-only**
   - Pull requests: **Read and write**
   - Commit statuses: **Read and write**
   - Everything else: **No access**. Never Administration, Workflows or
     Secrets.

   Save, then accept the new permissions on the installation
   (https://github.com/organizations/showmethebots/settings/installations,
   **Configure** → **Review request**). The installation reaches every
   `showmethebots` repository, and these permissions apply to all of them;
   to limit what a mistake can touch during Phase 1, switch it to **Only
   select repositories** with the demo repo the loop runs on.

2. **General** → **Identifying and authorizing users**:
   **Callback URL** `https://chuck.fly.dev/oauth/callback`. Leave **Request
   user authorization (OAuth) during installation** and **Enable Device
   Flow** off. Save.

3. **General** → **Client secrets** → **Generate a new client secret**,
   and note the **Client ID** and **App ID** at the top of the page.
   **Private keys** → **Generate a private key**; it downloads a `.pem`.

4. Set all four on chuck in one go, then delete the `.pem` (Fly keeps the
   only copy chuck needs; a new key can always be generated):

   ```sh
   read -rs 'S?client secret: '; echo   # zsh; in bash: read -rsp 'client secret: ' S
   fly secrets set -c deploy/fly.toml --stage \
     GITHUB_APP_ID=<App ID> \
     GITHUB_OAUTH_CLIENT_ID=<Client ID> \
     GITHUB_OAUTH_CLIENT_SECRET="$S" \
     GITHUB_APP_PRIVATE_KEY="$(cat ~/Downloads/chuck-showme-bot.*.private-key.pem)"
   unset S
   rm ~/Downloads/chuck-showme-bot.*.private-key.pem
   ```

   The App ID and Client ID are not secrets.

   Delete any older private key on the App page.

## 4. Claude credentials (partly done)

The Claude proxy holds chuck's Claude credential; workers never see it.

- `ANTHROPIC_API_KEY` is set (kept from the retired shadow phase). It is
  tried first.
- Optional fallback for when the key is out of credit or at a spend limit:
  run `claude setup-token` on a machine signed in to the subscription,
  then paste the token at the prompt:

  ```sh
  read -rs 'S?token: '; echo   # zsh; in bash: read -rsp 'token: ' S
  fly secrets set -c deploy/fly.toml --stage CLAUDE_CODE_OAUTH_TOKEN="$S"
  unset S
  ```

Optional, for the warden's reviewer (#200, shadow): an OpenAI key of its
own, from a project with a monthly budget. Setting it sends the diffs of
PRs that change the kernel to OpenAI, private repos' included. Without it
the warden runs its rules alone.

```sh
read -rs 'S?key: '; echo   # zsh; in bash: read -rsp 'key: ' S
fly secrets set -c deploy/fly.toml --stage OPENAI_API_KEY="$S"
unset S
```

## 5. Retire the shadow's Slack secrets

chuck no longer reads them, and nothing posts to Slack.

1. `fly secrets unset SLACK_BOT_TOKEN SLACK_APP_TOKEN CHUCK_SLACK_MAIN_CHANNEL CHUCK_SLACK_SHADOW_CHANNEL -c deploy/fly.toml --stage`.
   Keep `ANTHROPIC_API_KEY`.
2. Delete the chuck Slack app (and the dev one, if you made one) at
   https://api.slack.com/apps, and archive its channels if you no longer
   want them.

## 6. Turn it on

`humans` in `config/chuck.yaml` already lists `cwinters8` (40615752);
add anyone else chuck should trust by numeric id, by pull request.

`CHUCK_PUBLIC_URL` is in `deploy/fly.toml` `[env]`, and the deploy job sets
`CHUCK_WORKER_IMAGE` to the worker image it pushed from the same commit.
So once sections 2 to 4 are done, the next deploy from CI turns the loop
on: merge a PR, or re-run the latest `main` run's `deploy` job.

A hand deploy (`make deploy`) does not set `CHUCK_WORKER_IMAGE`, so it
turns the loop off until CI deploys again.

Check:

```sh
fly secrets list -c deploy/fly.toml   # every name above Deployed, none Staged
fly logs -c deploy/fly.toml           # "loop on" and "workers on", no "workers off"
curl -s https://chuck.fly.dev/healthz
```

Phase 1 then runs with `auto_advance: false`: every stage starts from a
dashboard button, which needs a consumer repo set up as the spec's "Rollout
/ Phase 0" lists (ruleset, `CODEOWNERS`, `loop.json`, Playwright, deploy
workflows).
