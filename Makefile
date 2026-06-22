# Lethe — build automation.
#
# The product builds with plain `go build`; this Makefile only wraps the local
# quality gates (bundle-gate, e2e), the Docker Compose demo helpers, and the
# docs-site tooling.

# LETHE_SECRET is the HMAC seed the engine requires. For LOCAL runs it falls back
# to a non-empty PLACEHOLDER so the harness boots; CI MUST pass a real secret from
# a protected variable. NEVER hardcode a real secret here.
LETHE_SECRET ?= local-validation-placeholder-not-a-real-secret

.PHONY: bundle-gate e2e

# ---------------------------------------------------------------------------
# Phase 18 (plan 18-05): the LOCAL source of truth for SC#3 (E2E journey) and
# SC#4 (bundle-size gate). The GitLab .gitlab-ci.yml jobs are thin portable
# wrappers around these exact commands — no acceptance criterion depends on a CI
# run executing; everything below is checkable locally.
# ---------------------------------------------------------------------------

## bundle-gate: assert a CLEAN-build console dist is < 5 MB (SC#4, D-09).
#
# Measures a CLEAN build, NOT the stale committed dist: vite has
# emptyOutDir:false, so committed dist/ accumulates stale hashed chunks. We empty
# it (preserving the 14-01 .gitkeep embed placeholder) before `npm run build`, run
# `npm ci` for a lockfile-pinned reproducible tree, then `du -sm` pipes to an awk
# gate that EXITS NON-ZERO at >= 5 MB. This is the same assertion the Playwright
# verify block and the GitLab bundle-gate job use.
bundle-gate:
	cd web/console && \
		find dist -mindepth 1 ! -name '.gitkeep' -delete 2>/dev/null || true; \
		npm ci && npm run build && \
		du -sm dist | awk '{ if ($$1 >= 5) { print "FAIL: dist is " $$1 " MB (>= 5 MB ceiling)"; exit 1 } else { print "OK: dist is " $$1 " MB (< 5 MB)" } }'

## e2e: run the SC#3 critical journey against the COMPILED gateway (D-07).
#
# Prerequisite: a local Postgres must be up — `docker compose up -d postgres`
# (compose.yaml: postgres:16-alpine, lethe/lethe/lethe_mapping on :5432). This
# target (1) builds the SPA so the Go embed sees a FRESH dist, (2) go builds BOTH
# binaries (the lethe-gateway embeds the just-built dist — exercising the
# server.go empty-dist panic guard), (3) exports the boot env (PG* matched to
# compose.yaml + the LETHE_SECRET placeholder convention + LETHE_PUBLIC_URL +
# the binary paths global-setup reads), and (4) runs the Playwright e2e script.
# global-setup.ts boots the binary, waits on :8080/readyz AND :8081/, seeds via
# lethe-admin, and drives the journey.
e2e: PGHOST ?= localhost
e2e: PGPORT ?= 5432
e2e: PGDATABASE ?= lethe_mapping
e2e: PGUSER ?= lethe
e2e: PGPASSWORD ?= lethe
e2e:
	cd web/console && npm ci && npm run build
	go build -o lethe-gateway ./cmd/lethe-gateway
	go build -o lethe-admin   ./cmd/lethe-admin
	LETHE_SECRET="$(LETHE_SECRET)" \
	LETHE_GATEWAY_BIN="$(CURDIR)/lethe-gateway" \
	LETHE_ADMIN_BIN="$(CURDIR)/lethe-admin" \
	LETHE_PUBLIC_URL="http://localhost:8081" \
	PGHOST="$(PGHOST)" PGPORT="$(PGPORT)" PGDATABASE="$(PGDATABASE)" \
	PGUSER="$(PGUSER)" PGPASSWORD="$(PGPASSWORD)" \
		npm --prefix web/console run e2e

# ---------------------------------------------------------------------------
# Local Docker Compose demo helpers (compose.yaml: postgres + gateway + console
# + profile-gated seed). `make demo` is the one-command full-product boot.
# ---------------------------------------------------------------------------
.PHONY: demo demo-down demo-clean demo-logs

## demo: build + boot the full stack, wait for health, then seed the demo tenant.
#
# The seed service has profiles:[seed], so it is only started by the explicit
# `docker compose run --rm seed` below (a plain `up` never runs it). The seed
# prints the DEMO READY block with working credentials + a clone token.
demo:
	docker compose up -d --build
	@for i in $$(seq 1 40); do \
		docker compose ps gateway | grep -q '(healthy)' && break; \
		echo "waiting for gateway to become healthy ($$i)"; sleep 3; \
	done
	docker compose run --rm seed

## demo-down: stop the demo containers but KEEP the volumes (Postgres + cache).
demo-down:
	docker compose down

## demo-clean: full greenfield reset — wipe Postgres + cache volumes.
demo-clean:
	docker compose down -v

## demo-logs: tail the gateway logs.
demo-logs:
	docker compose logs -f gateway

# ---------------------------------------------------------------------------
# User documentation (docs/): a VitePress site whose screenshots are captured
# from the REAL console by a Playwright pass (web/console/docs-shots/). The
# capture boots its own gateway on ALTERNATE ports (:18080/:18081) so it never
# collides with a locally-running `make demo` / recette stack on :8080/:8081.
# ---------------------------------------------------------------------------
.PHONY: docs-shots docs docs-dev

## docs-shots: capture the console screenshots into docs/.vitepress/public/screenshots.
#
# Prerequisite: a reachable Postgres. By default this targets the compose
# `postgres` on :5432 (`docker compose up -d postgres`); override PG* to point at
# an isolated instance (e.g. PGPORT=5433) if you don't want demo rows in a shared
# DB. The capture wipes + reseeds a throwaway `acme` tenant (tenant FKs cascade),
# so re-runs are deterministic. Like `make e2e` it builds the SPA (fresh embed) +
# both binaries before driving Playwright.
docs-shots: PGHOST ?= localhost
docs-shots: PGPORT ?= 5432
docs-shots: PGDATABASE ?= lethe_mapping
docs-shots: PGUSER ?= lethe
docs-shots: PGPASSWORD ?= lethe
docs-shots:
	cd web/console && npm ci && npm run build
	go build -o lethe-gateway ./cmd/lethe-gateway
	go build -o lethe-admin   ./cmd/lethe-admin
	LETHE_SECRET="$(LETHE_SECRET)" \
	LETHE_GATEWAY_BIN="$(CURDIR)/lethe-gateway" \
	LETHE_ADMIN_BIN="$(CURDIR)/lethe-admin" \
	PGHOST="$(PGHOST)" PGPORT="$(PGPORT)" PGDATABASE="$(PGDATABASE)" \
	PGUSER="$(PGUSER)" PGPASSWORD="$(PGPASSWORD)" \
		npm --prefix web/console run docs:shots

## docs: build the static VitePress site into docs/.vitepress/dist.
docs:
	cd docs && npm ci && npm run build

## docs-dev: serve the docs locally with hot reload (http://localhost:5173).
docs-dev:
	cd docs && npm install && npm run dev
