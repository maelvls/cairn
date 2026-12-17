# Cairn — developer notes

Self-hosted artifact server ("open Claude Artifacts"): one Go binary =
server + admin UI + agent-oriented CLI. See README.md for user-facing docs.

## Commands

```sh
go build ./cmd/cairn     # build the binary
go test ./...            # unit + integration tests (httptest, temp dirs)
./scripts/e2e.sh         # end-to-end smoke test against a real server
gofmt -l . && go vet ./...
node internal/server/web/ui_diff_test.mjs   # ui.diffLines/ui.hunks (viewer source diff)
```

## Map

- `cmd/cairn/` — subcommand dispatch. `serve.go` (server), `backup.go`,
  `client_cmds.go` (login/artifact/push/db/open), `config.go` (CLI state at
  `~/.config/cairn/config.json`, override with `CAIRN_CONFIG`; headless via
  `CAIRN_HOST` + `CAIRN_API_KEY`).
- `internal/store/` — metadata SQLite (`modernc.org/sqlite`, pure Go).
  Embedded migrations in `migrations/*.sql` run at open. `layout.go` defines
  the data dir: `content/{artifactID}/{contentDir}/` for extracted uploads,
  `dbs/{artifactID}/{versionID}.db` for shared databases,
  `files/{artifactID}/{versionID}/` for per-version file storage, and
  `thumbs/{artifactID}/{versionID}.{webp,jpg,png}` for gallery thumbnails —
  deliberately separate so re-uploads never touch data.
- `internal/auth/` — bcrypt passwords, hand-rolled HS256 JWT (claims include
  `tkv` = token_version for instant revocation), API keys
  `cairn_<keyid>_<secret>` stored as SHA-256.
- `internal/versiondb/` — per-version DB manager: refcounted handle cache,
  **read/write enforced by connection pools** (anonymous → `query_only` pool),
  single-statement scanner (the driver executes multi-statement input
  otherwise!), batch = one transaction.
- `internal/server/` — HTTP. `routes.go` is the route table. Serving model:
  `/artifacts/{id}` 302→ `/artifacts/{id}/latest/` (→ `/{slug}/` when the
  artifact has a slug, see Invariants); a version is served at
  `/artifacts/{id}/{vid}/` (trailing slash, so relative paths resolve) where
  `{vid}` is a version id (pinned) or the alias `latest` (served in place, no
  redirect, so the address bar keeps following new pushes); SPA fallback only
  for extension-less `Accept: text/html` requests. `web/` holds embedded assets: `login.html`,
  `gallery.html` (`/`, every signed-in user's home: cards with captured
  thumbnails, else live iframe previews, pins, drop-to-publish),
  `shell.html` (the viewer at `/shared/…`: toolbar + side panel with
  details/versions, comments, data, source; polls versions to follow new
  pushes; its frame is always on a version id, while the full-screen links it
  hands out use `latest` when it follows the latest version; captures the missing thumbnail of the version it shows),
  `admin.html` (users and API keys), `ui.css`/`ui.js` (shared chrome and
  helpers, served at `/_ui/`; vanilla JS, no build step, templates pass state
  as `{{.Boot}}`; `ui.diffLines` and `ui.hunks` are the Source tab's version
  diff, tested with node), `html2canvas.min.js` (vendored html2canvas 1.4.1,
  MIT, unmodified npm `dist/` file; provenance in `web.go`), `cairn.js` (client
  lib; falls back to sql.js-in-browser with user `{id: 0, name: "Debug"}`
  when not served by Cairn).
- `internal/search/` + `internal/server/handlers_search.go` — the gallery's
  search (`GET /api/search`, MCP `search_artifacts`): in memory, no table to
  keep in sync. `search` extracts text (HTML, string literals of scripts) and
  ranks; the server caches the latest version's text by content dir
  (immutable) and its database's text until the versiondb write hook fires.
  Titles and comments are read at each search.
- `internal/server/handlers_thumbnails.go` — thumbnail upload/serving and the
  freshness rule used by the artifact list.
- `internal/server/handlers_comments.go` — comment threads (flat: replies
  point at the root, resolution lives on the root; `via` records web, api or
  mcp; a root may carry an `anchor` {selector, quote, path} naming an element of the
  page (the quote may be only some text selected in it), stored as JSON, picked in the viewer's same-origin frame;
  `agent`/`resolved_agent` come from the `X-Cairn-Agent` header the CLI sends
  (`CAIRN_AGENT`, else "Claude" under Claude Code), because agents use a
  person's account; the header also makes a request `api`, since in local
  mode the CLI sends no token). The viewer shows them as a chat: conversations by last
  activity, resolved = "done", never hidden.
  `notify.go` — comment notifications over ntfy: per-user topic
  (`users.ntfy_topic`, `/api/me/settings`), recipients from
  `store.CommentNotifyTargets`, published in a goroutine (`s.notifyWG`) so
  ntfy never fails a comment; tests use a fake ntfy via `s.httpClient`.
  `handlers_source.go` — read-only views for the viewer: published
  files, and `db/tables` (query_only pool, never creates a database).
- `internal/server/ai.go` — AI runtime behind `cairn.ai`: `POST
  /api/artifacts/{id}/ai` proxies one non-streaming Messages API call with
  the server's `--anthropic-api-key` (plain net/http, `s.anthropicURL`
  overridable by tests, `CAIRN_ANTHROPIC_BASE_URL` for e2e). requireAuth
  only — anonymous visitors must never spend the key; per-user daily quota
  kept in memory (`aiQuota`, refunded on upstream failure); upstream errors
  → 502, scrubbed of the key. `GET /api/me/ai` reports status and quota.
  `web/cairn.js` and `docs/cairn.js` are kept identical.
- `internal/server/mcp.go` — MCP endpoint (`POST /mcp`, stateless
  Streamable HTTP, hand-rolled JSON-RPC). Tools replay `/api` routes
  in-process through `s.mux` with the caller's user in the context
  (`mcpAPI`); add a tool by calling the API, not the store, so the API's
  rules apply. `read_source` is the exception (no API serves raw sources).
- `internal/server/oauth.go` — OAuth 2.1 authorization server for MCP
  clients (RFC 9728/8414/7591, PKCE S256, rotating refresh tokens; tables in
  `migrations/002_oauth.sql`, hashes only). Access tokens are JWTs with `aud`
  = the MCP URL; `userFromJWT` refuses any `aud` token outside `/mcp`. Keep
  it that way: an MCP connector must not become a full API session.
- `internal/server/gateway.go` — gateway trust: with `GatewayJWKS` set, a
  gateway of MCP connectors calls `/mcp` in a user's name (ES256 workload
  JWT checked against a JWKS file, `aud` = BaseURL, `X-Gateway-User-Email`
  → existing account only, refused with `X-Forwarded-For`). Hooked in
  `requireMCPAuth` only; Cairn's own JWTs (HS256, no `kid`) are told apart
  by their header, not their dots.
- `internal/client/` — Go API client used by the CLI (zips + multipart push).
- `examples/` — reference artifacts: `guestbook` (single file, exercised by
  e2e), `poll` (multi-file + assets + config fetch), `drive` (file storage as
  a shared drive; no database), `todo-react` (TypeScript + React + esbuild;
  push its `dist/`, `src/store.ts` wraps cairn.js).
- `skills/cairn-artifact/` — Claude Code skill for building and
  publishing artifacts with the CLI; keep it in sync when CLI flags or the
  cairn.js API change. Embedded in the binary (`skills/embed.go`) for
  `cairn skill install` (`cmd/cairn/skill.go`); `.claude/skills/cairn-artifact`
  is a symlink to it so it is picked up inside this repo.
- `skills/cairn/` — skill to react live to comments and database
  writes, on top of `cairn watch` (`cmd/cairn/watch.go`, also `cairn pull`).
  Keep its line format in sync with the command.
- `internal/server/presence.go` — agent presence shown in the viewer's
  toolbar and as typing indicators in the Comments tab: `cairn watch` opens
  the comments stream with `?agent=<name>`; browser activity (`via` web, db
  writes included: `handlers_db.go` puts `via` in the context for the write
  hook) makes its thread (or the page, for db writes) wait until an agent
  replies in that thread / writes to the database (`via` api/mcp), or the
  thread is resolved. In memory, inferred from bus events;
  `GET /api/artifacts/{id}/presence` lists the waiting threads.

## Invariants worth keeping

- Slugs (`store/slugs.go`, `migrations/007_slugs.sql`): `artifacts.slug` is
  the current one, `artifact_slugs` every slug ever set, so a slug is never
  reassigned while its artifact exists and old short links keep working.
  The current slug is canonical for the latest version: `/{slug}/…`
  (`handleRoot` → `handleSlug`, slugs only) serves it in place, and
  `/artifacts/{id}`, `/artifacts/{ref}/latest/…` and earlier slugs 302 there
  after the read check (so private ids/slugs never leak). Pinned version URLs
  and `/shared/` are never redirected. The path names no artifact there, so
  HTML gets `<meta name="cairn:artifact|cairn:version">` injected
  (`injectPageMeta`, which skips comments, attribute values and raw text)
  and cairn.js reads it; `./cairn.js` under a slug is always the built-in
  copy. A latest version that bundles another copy of cairn.js from before
  slugs (`bundlesOldCairnJS`, cached by content dir) stays at
  `/artifacts/{id}/latest/` and its slugs 302 there instead. Redirects are
  302, never 301: a slug can move back. New top-level routes must be added
  to `reservedSlugs`. A PATCH sets the slug and the other fields in one
  transaction (`store.UpdateArtifact`).
- Versions are re-uploadable; replacement is a content-dir pointer swap
  (`SwapVersionContent`) + RemoveAll of the old dir. Never write into a live
  content dir.
- Never classify SQL as read/write by parsing — connection-level only.
- Thumbnails are derived from a version's content: re-uploading or deleting
  the version deletes them, and one older than the version's `updated_at` is
  treated as absent (404, not listed). They are captured in the browser, so
  the server never renders artifacts itself.
- Uploaded zips: `fs.ValidPath` names only, no symlinks, decompressed-size
  budget, `index.html` required at root (single wrapping top dir is stripped).
  A lone `.html` upload (no zip signature) becomes `index.html`.
- A version's `updated_at` moves only when its files change (re-upload):
  viewers reload the page on it. Metadata edits leave it alone. Timestamps
  are fixed-width RFC 3339 with milliseconds (`store.now`), so they sort as
  strings.
- Google sign-in (`internal/server/google.go`) replaces passwords when a
  client id is configured; it only ever signs in to existing accounts, by
  verified email. The ID token comes from Google's token endpoint directly, so
  its claims are checked but not its signature — keep it that way only as
  long as it is never read from the browser.
- First-login-sets-password is the intended trust model (no invite tokens);
  `confirm` field guards typos. Admin "reset password" returns the account to
  the unclaimed state.
- Users are trusted with everything authenticated; anonymous gets read-only
  access to public artifacts. Keep new endpoints on that line.
- `latest` is a `{vid}` alias on page and API routes. API handlers read
  `r.PathValue("vid")` straight into storage paths (`dbs/`, `files/`), so the
  alias must be resolved before they run: `withArtifact`/`publicAware` rewrite
  it to the real id (`latestAware`). Wrap every new `{vid}` API route in one
  of them; page routes resolve it with `versionByRef`.
- Version pages carry an ETag derived from the content dir (immutable, unique
  per upload) and `latest` responses add `Cache-Control: no-cache`. File
  mtimes are not a safe validator across versions (deleting the newest
  version points `latest` back at older files).
- The `{id}` segment of artifact routes is a *reference*: artifact id first,
  then slug (current or earlier, `artifact_slugs`), else resource value/row
  id (409 on ambiguity). Handlers must use
  `requestArtifact(r)` (set by `withArtifact`/`publicAware`) — never
  `r.PathValue("id")` — as the artifact id for storage paths and queries.
