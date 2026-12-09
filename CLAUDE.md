# CLAUDE.md

Repo orientation for any coding agent working here (Claude Code, GLM, or otherwise).

## What this is

`bluejays.space` — a parody headline site for Blue Jays fans (FAX Sports style), plus free Bluesky custom-domain handles at `@username.bluejays.space`. Three services: `handles/` (Go), `web/` (Astro SSR), `classify/` (Node cron job), plus Postgres and MinIO.

**Read [`SPEC.md`](./SPEC.md) before making product decisions.** It's the canonical spec — what to build and why, including the safety-critical rules (parody labeling philosophy, no AI-generated player images). `README.md` and `docs/*.md` reference it as "the spec"; they are not a substitute for reading it.

**Read [`docs/README.md`](./docs/README.md) before picking up follow-up work.** It tracks what's shipped and what's next, and links the per-area specs that hold the concrete decisions (env var names, request shapes, library choices, known gotchas). Docs under `docs/archive/` are retired designs, not live specs.

## Hard rules

**Never generate or use AI-generated images of players.** Only real, sourced photos (MLB/team editorial-use, Wikimedia Commons public domain/CC, or screenshots of the actual post being riffed on). It is the project's biggest risk reduction (`SPEC.md`), so it holds for mockups and placeholders too. `classify/assets/demo.jpg` is a real stock photo.

**No autonomous publishing.** Every headline is a `draft` row until a human flips it to `published` via `/admin`. Don't build a path that skips that gate, even for testing convenience.

## Running it

Run the app through the Docker stack. `web` needs Postgres at request time and 500s without it, and native bindings such as `@rolldown/binding` are installed for linux-x64-musl inside the container, so `astro dev` or `node dist/server/entry.mjs` on the host fails or behaves differently.

```bash
cp .env.example .env
docker compose up -d              # db + minio + web
docker compose run --rm classify  # one-shot draft-classification run
```

Gotcha: `docker compose up -d web` reuses the anonymous `/app/node_modules` volume across recreations, so a stale install can persist after a `package.json`/lockfile change (symptom: `astro build` failing to resolve a dependency that's definitely in the lockfile). Recreate with `docker compose up -d web --renew-anon-volumes --build` to force a fresh install when that happens. To inspect a running service: `docker compose exec web sh`.

See `README.md` for the full command/URL table, and `handles/README.md` for the Go service (built/run standalone, not part of `docker compose up` — but if you need to run its `go` gates locally and Go isn't installed on the host, run them in the `golang:1.26-alpine` image the Dockerfile already targets: `MSYS_NO_PATHCONV=1 docker run --rm -v "$(pwd)/handles:/app" -w /app golang:1.26-alpine sh -c "go vet ./... && go test ./... && go build ./..."`).

## Quality gates

Work is done when these pass:

```bash
npm --prefix web run lint && npm --prefix web run typecheck && npm --prefix web test && npm --prefix web run build
npm --prefix classify run lint && npm --prefix classify test
cd handles && go vet ./... && go test ./... && go build ./...
npm run format:check   # root — Prettier across the whole repo
```

All of the above run in CI (`.github/workflows/ci.yml`) on every push/PR, plus a `docker-build` job that builds all three services' production Dockerfiles, which catches a stale lockfile or a missing install step that otherwise only fails at deploy time.

## Conventions

- **Formatting**: Prettier, single quotes, 2-space indent — root `.prettierrc` covers `web/`, `classify/`, and `.astro` files. Run `npm run format` at the repo root, not per-service.
- **Linting**: `oxlint` per Node service, not ESLint. Scoped to `.ts`/`.js` only — it doesn't understand `.astro` templates (see the ignore pattern in `web/.oxlintrc.json` if you're tempted to lint `.astro` files; it produces false-positive unused-var warnings on frontmatter).
- **Typechecking**: `astro check` for `web` (not raw `tsc`) — it understands `.astro` files, plain `tsc` doesn't.
- **DB access**: plain `pg` (node-postgres), no ORM. Don't introduce one for two tables.
- **Package management**: `web/` and `classify/` keep independent `package-lock.json` files, deliberately not npm workspaces — each service's Dockerfile does its own isolated `npm ci`. Don't merge them into a monorepo workspace; it breaks that isolation for no benefit at this size.
- **Object storage**: self-hosted MinIO (S3-compatible), not Cloudflare R2, despite what an older version of the spec said — see `README.md` → Production (Railway) for why.
- **Dockerfiles**: `web/Dockerfile` has a `builder` stage (full devDependencies, used by `docker-compose.yml` for local dev) and a `runtime` stage (clean `--omit=dev` install, used by Railway/production with no explicit `--target`). If you touch dependencies, verify both paths still work — this exact split was added after a naive `npm prune` broke local dev by stripping devDependencies the dev-compose workflow still needed.

## Code comments

A comment is the last resort — work down the ladder before writing prose: extract the logic into a domain-named function or constant, name the sentinel/block instead of labelling it, pin a business rule with a test pair (or an E2E spec for a cross-service rule), and only then fall back to prose for a genuinely non-obvious constraint (a hidden invariant, an upstream bug, incident history). Well-named identifiers should make the WHAT self-evident; comments are for the WHY. See [`docs/comment-style.md`](./docs/comment-style.md) for the full ladder, rationale, and worked examples from this repo.
