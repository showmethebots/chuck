# Worker image: one Claude Code headless task per ephemeral Fly Machine.
# chuck-worker is the entrypoint (docs/superpowers/specs/
# 2026-11-03-delivery-loop-design.md, "In the Machine"). Playwright and
# Chromium are here for validate runs.
#
# chuck-worker starts as root only to confine egress (#62): it creates a
# network namespace whose one way out is an allowlist proxy, then drops
# the whole process to worker before running git, validate.setup or
# claude inside it. The proxy is report-only for now (it logs hosts off
# the run's allowlist and lets them through, though never to a private
# address, #68), so until it enforces, give validate throwaway test
# credentials only.

FROM golang:1.27-trixie AS go

FROM --platform=$BUILDPLATFORM golang:1.27-trixie AS build
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w" -o /out/chuck-worker ./cmd/chuck-worker

FROM node:24-trixie-slim
# Opus 5.6 and Sonnet 5.6 need 2.1.354 or later.
ARG CLAUDE_CODE_VERSION=2.1.355
ARG PLAYWRIGHT_VERSION=1.65.2
ENV PLAYWRIGHT_BROWSERS_PATH=/ms-playwright
RUN apt-get update \
    && apt-get install -y --no-install-recommends git ca-certificates openssh-client curl gh \
    && rm -rf /var/lib/apt/lists/*
COPY --from=go /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH
RUN npm install -g "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}" "playwright@${PLAYWRIGHT_VERSION}" \
    && playwright install --with-deps chromium \
    && rm -rf /var/lib/apt/lists/* \
    && npm cache clean --force
COPY --from=build /out/chuck-worker /usr/local/bin/chuck-worker
# Claude Code will not skip permission prompts as root, and nothing but
# chuck-worker's own namespace setup runs as root (no USER line: it drops
# to worker itself). worker owns the browser directory so a repo's
# validate.setup can install the Chromium its own Playwright version
# wants (without --with-deps: no root).
RUN useradd --create-home --shell /bin/bash worker \
    && chown -R worker:worker /ms-playwright
ENV HOME=/home/worker
WORKDIR /home/worker
ENTRYPOINT ["/usr/local/bin/chuck-worker"]
