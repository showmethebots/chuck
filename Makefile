.PHONY: test e2e lint vuln validate run image worker-image smoke deploy skills-sync skills-check

test:
	go vet ./...
	go test -race ./...

# Pinned so a new govulncheck cannot fail a build nobody changed; bump it on purpose.
GOVULNCHECK = go run golang.org/x/vuln/cmd/govulncheck@v1.11.0

lint: vuln
	golangci-lint run ./...

vuln:
	$(GOVULNCHECK) ./...

# One issue from intake to done, and the ratchet issue it opens: the real
# engine, store, run API and chuck-worker binary (through worker.Local), with
# a fake GitHub and a fake claude. Behind a build tag so make test stays fast.
e2e:
	go test -race -tags e2e -count=1 ./internal/e2e

validate:
	go run ./cmd/chuck validate

# Runs the daemon locally without Litestream; state goes to ./data.
run:
	CHUCK_HEARTBEAT=5s go run ./cmd/chuck run

image:
	docker build -t chuck:dev --build-arg VERSION=$$(git describe --always --dirty 2>/dev/null || echo dev) .

worker-image:
	docker build -f deploy/worker.Dockerfile -t chuck-worker:dev .

smoke: image
	deploy/smoke-restore.sh chuck:dev

deploy:
	fly deploy . --config deploy/fly.toml --dockerfile Dockerfile

# The one place the agent-skills ref lives. Bump it with skills-adopt's
# "Bumping the pinned ref" steps, then run skills-sync.
# Runs through npm 11 because npm 10 (bundled with Node 22) fails on a
# full-length SHA in a git spec with "GitFetcher requires an Arborist
# constructor". Drop the npm@11 wrapper once every machine is on npm 11.
AGENT_SKILLS = npx -y npm@11 exec -y --package=github:cwinters8/agent-skills\#ff5a351f5792a7b178aaf2333113f98427433b3f -- agent-skills

skills-sync:
	$(AGENT_SKILLS) sync

skills-check:
	$(AGENT_SKILLS) sync --check
