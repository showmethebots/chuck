# Docket charter

Draft charter from showmethebots/docket PR 83, used as a fixture.

```charter
version: 1
hosts:
  - web.push.apple.com
  - fcm.googleapis.com
  - updates.push.services.mozilla.com
  - "*.notify.windows.com"
  - docket.showmethebots.com
  - docket-dev.showmethebots.com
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
install_scripts: []
sends: [webpush, webhook]
kernel:
  - "test/charter/**"
  - "**/AGENTS.md"
  - "**/CLAUDE.md"
```

## Rules

Prose after the block is for people.
