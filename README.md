# Cairn

> **Fork [maelvls/cairn](https://github.com/maelvls/cairn)**, whose main
> branch is `mael-fork` (there is no `main` here; upstream's is
> [aloisdeniel/cairn](https://github.com/aloisdeniel/cairn); `google-auth`,
> the previous main branch, stays for old links). It adds Google
> sign-in, which replaces email/password when a Google OAuth client is
> configured (see "Google sign-in" under [Operations](#operations)), an
> [MCP endpoint with OAuth 2.1](#mcp) for AI clients, and a
> [gallery and viewer](#gallery-and-viewer) closer to Claude Artifacts:
> live previews, pins, comment threads that agents answer, a data and source
> panel, and a viewer that follows new versions as they are pushed. Releases
> are tagged `v<upstream>-google.<n>` and ship the same binaries and
> multi-arch image as upstream:
>
> ```sh
> curl -fsSL https://raw.githubusercontent.com/maelvls/cairn/mael-fork/docs/install.sh | CAIRN_INSTALL_DIR="$HOME/.local/bin" sh
> docker pull ghcr.io/maelvls/cairn:latest
> ```

Cairn is a self-hosted server for uploading, managing and hosting collections
of **artifacts** — single-page web apps with optional shared SQLite data — an
open alternative to Claude Artifacts for small trusted teams and AI-agent
workflows.

One Go binary contains the server, an admin UI, and a client CLI designed to
be driven by AI agents.

```
┌───────────────┐   cairn push    ┌──────────────────────────────┐
│  agent / dev  │ ──────────────▶ │  cairn serve                 │
└───────────────┘                 │  ├─ /artifacts/{id}/{vid}/   │  full screen
        ▲                         │  ├─ /shared/{id}             │  framed + metadata
        │ cairn db query          │  ├─ /admin                   │  admin UI
        └──────────────────────── │  └─ /api/...                 │  JSON APIs
                                  └──────────────────────────────┘
                                     data/ (SQLite + files)
```

## Concepts

- **Artifact** — uuid, name, description, public/private flag, associated
  *resources* (e.g. a Claude session id), and a sequence of versions.
- **Version** — uuid, name, changelog, and a directory with at least an
  `index.html`. Each version also owns a lazily-created SQLite database shared
  by everyone who uses that version, accessed through a raw-SQL HTTP API, and
  a **file storage** where clients upload and download arbitrary files.
  Versions can be re-uploaded in place (work-in-progress iteration) — the
  shared database and file storage survive re-uploads.
- **Users** — created by admins; no email verification, no self-signup. A new
  account has no password: **the user chooses one at first sign-in**.
- **API keys** — created by admins, tied to a user, revocable. For CLIs and
  agents.

### Trust model (read this)

Cairn trusts its users, deliberately: every authenticated user can manage
artifacts and run **raw SQL** against artifact databases, and artifacts are
served same-origin with the APIs. This keeps everything simple and is fine for
a small circle of invited people. Do **not** point untrusted crowds at a Cairn
instance. Guardrails exist (per-query timeout, row caps, read-only access for
anonymous visitors of public artifacts) but they are guardrails, not a sandbox.

## Quick start

```sh
go build ./cmd/cairn

# First run creates the admin account — no password on the command line:
# you choose it in the browser at first sign-in
./cairn serve --data-dir data --admin-email you@example.com

open http://localhost:8787/admin
```

Create users and API keys in the admin UI (or via `/api/admin/...`). Accounts
— the bootstrap admin included — sign in at `/login` and choose their password
on the spot. (Automation can still pre-set the admin password with
`--admin-password` / `CAIRN_ADMIN_PASSWORD`.)

### Push your first artifact

```sh
./cairn login localhost:8787   # signs in through the browser; the server is remembered
./cairn push examples/guestbook --artifact guestbook --create --public \
    --name v1 --changelog "first version"
./cairn open guestbook            # prints the URL
```

### Docker

```sh
docker run -p 8787:8787 -v cairn-data:/data \
  -e CAIRN_ADMIN_EMAIL=you@example.com \
  ghcr.io/aloisdeniel/cairn:latest
```

Or `docker compose up -d` with the repo's [`docker-compose.yml`](docker-compose.yml)
(hosted Docker managers can point straight at the GitHub repo). To build the
image yourself instead: `docker build -t cairn .`

## URLs

| URL | Meaning |
|---|---|
| `/` | gallery of artifacts (any signed-in user) |
| `/{slug}/` | the latest version of an artifact with a slug, full screen; earlier slugs redirect here |
| `/artifacts/{id}` | redirects to `/artifacts/{id}/latest/` (to `/{slug}/` when the artifact has a slug) |
| `/artifacts/{id}/latest/` | the latest version, full screen: a stable link that keeps following new pushes |
| `/artifacts/{id}/{versionId}/` | one specific version, full screen (pinned) |
| `/shared/{id}` | viewer, following the latest version |
| `/shared/{id}/{versionId}` | viewer, on one version |
| `/admin` | admin UI: users and API keys |
| `/login`, `/logout` | session pages |

Private artifacts redirect anonymous visitors to `/login?next=…`. Because a
version is always served under its own directory URL, relative paths inside
the SPA (`./app.js`, `fetch('data.json')`) just work; extension-less paths
fall back to `index.html` for client-side routing, missing assets 404.

Slugs: give an artifact a short address with `cairn artifact update <id>
--slug plan-garage` (or the viewer's *Edit* dialog, or `PATCH
/api/artifacts/{id}` with `{"slug": "plan-garage"}`), then share
`<host>/plan-garage`. A slug is 1–64 lowercase letters, digits and dashes.
The current slug is the artifact's address: `/plan-garage/` serves its
latest version, and `/artifacts/{id}`, `/artifacts/{id}/latest/…` and
earlier slugs redirect there (path and query kept), so changing the slug
never breaks a link. A slug stays reserved to its artifact until the
artifact is deleted. Version-pinned URLs (`/artifacts/{id}/{versionId}/`)
and the viewer (`/shared/…`) are not redirected. Slugs are also accepted
wherever an artifact id is (`/shared/plan-garage`, `/api/artifacts/plan-garage`).
`--no-slug` (or `"slug": ""`) removes the current slug: earlier slugs then
redirect to `/artifacts/{id}/latest/`. Pages served under `/{slug}/` get
`<meta name="cairn:artifact">` added at the top so `cairn.js` knows its
artifact; `./cairn.js` there is always the server's copy.

Which full-screen link to share: `/artifacts/{id}/latest/` always shows the
newest version; a URL with a version id never changes version. `cairn push`
prints both ("full screen" and "this version"), and the viewer's *Full
screen* button opens the first while it follows the latest version, the
second once a version is picked. A page opened under `latest` stays on the
version it loaded (`cairn.js` pins its data calls to it) and picks up a newer
one at the next reload. Each version has its own database and files, so after
a release the `latest` link shows the new version's (fresh) data.

### Gallery and viewer

The **gallery** (`/`) shows every artifact as a card with a preview of its
latest version, most recently updated first: search (`/`, see below), filters (pinned,
mine, public, private, open comments), sort, grid or list. Each user pins
their own artifacts to the top. Drop an `.html` page or a `.zip` on the page
(or use "New artifact") to publish one without the CLI.

The **search** ranks the artifacts, best first, on their titles, descriptions
and addresses, and on what is inside: the text of the latest version's pages
(scripts included), its database, the names of its files, and the comments.
A result found inside quotes the passage. Accents, plurals and small typos
don't matter, `Enter` opens the first result, and a pasted link finds its
artifact. The text inside PDFs and images is not searched, and only the last
2000 rows of a table and the first 8 MB of a file are. Agents have the same
search (MCP `search_artifacts`, `GET /api/search?q=`).

Previews are **captured thumbnails**: when a signed-in user opens a version
that has none, the viewer renders the page as a 1280×800 desktop viewport in
the browser (with a vendored copy of
[html2canvas](https://html2canvas.hertzen.com) 1.4.1, MIT, served at
`/_ui/html2canvas.min.js`) and uploads a 640×400 WebP or JPEG. Re-uploading
the version deletes its thumbnail, so the next visit captures it again. Cards
without one fall back to a live, scaled-down iframe of the page.

The **viewer** (`/shared/{id}`) frames the artifact with a toolbar (version
picker, copy link, full screen) and a side panel:

- **Details** (`i`): title, visibility, pin, links, version history (rename,
  replace files, delete), publish a new version by dropping a file.
- **Comments** (`c`): threads on the artifact for signed-in users, each
  remembering the version it was written on; replies, resolve, reopen.
  "Point at an element" (`e`) picks an element of the page (hover outlines
  it, `Esc` cancels), or any text you select by dragging, like one price or
  one row of a table: the thread quotes it, and clicking the quote scrolls to
  it and flashes it (found by CSS path, else by its text). Agents read and
  answer them (MCP `list_comments`/`add_comment`,
  `cairn comments`), and their comments are marked as such. New comments
  can push a notification to your phone over [ntfy](https://ntfy.sh): click
  your name in the gallery header → Notifications…
- **Data** (`d`): the version's tables with row counts, a table browser, a
  SQL console, the database download and the file storage.
- **Source** (`s`): the version's published files. "Compare with" picks
  another version (by default the one before): files are marked added (+),
  removed (−) or changed (~), with a summary and an "only changed files"
  filter, and a changed text file opens as a unified diff (3 lines of
  context, old and new line numbers; binaries compare by size).

Without a version in the URL the viewer follows the latest one: when an agent
pushes a new version, or overwrites the current one, the page reloads by
itself. Anonymous visitors of public artifacts get the viewer without
comments and without write actions.

## Writing an artifact

A version is a directory with an `index.html`. Include the client library with
a relative script tag — the server injects it into every version's URL space:

```html
<script src="./cairn.js"></script>
<script>
  await cairn.ready();
  const me = await cairn.me();               // null when anonymous
  await cairn.db.migrate('001-schema', [     // run-once, concurrency-safe
    {sql: 'CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)'}
  ]);
  await cairn.db.query('INSERT INTO notes (body) VALUES (?)', ['hi']);
  const res = await cairn.db.query('SELECT * FROM notes');  // {columns, rows}
  const dir = await cairn.users();           // global user directory
</script>
```

`cairn.db.query(sql, params, {version: otherVersionId})` reads another
version's database (read-only) — use it to migrate data forward after
publishing a new version. `cairn.db.batch([...])` runs statements in one
transaction.

Each version also has a **file storage** for binary data that does not belong
in SQLite (images, exports, attachments):

```js
await cairn.files.upload('photos/cat.png', blob);   // Blob/File/string; auth required
await cairn.files.list();                           // [{path, size, modifiedAt}]
const blob = await cairn.files.download('photos/cat.png');  // null when absent
img.src = cairn.files.url('photos/cat.png');        // direct URL (remote mode)
await cairn.files.remove('photos/cat.png');
```

Like the database, file storage is per-version, survives re-uploads, and is
readable anonymously on public artifacts while writes require authentication.
`list`/`download`/`url` accept `{version: otherVersionId}` for read-only
access to a sibling version's files.

When the server has an Anthropic API key (`--anthropic-api-key`, see
[Operations](#operations)), pages can **call Claude** — Cairn's take on
`window.claude` in Claude Artifacts:

```js
const st = await cairn.ai.status();   // {enabled, model, remaining, ...}; null signed out
const summary = await cairn.ai.ask('Summarize: ' + text, {system: 'One sentence.', maxTokens: 300});
const reply = await cairn.ai.chat([
  {role: 'user', content: 'Hi!'},
  {role: 'assistant', content: 'Hello! What can I do?'},
  {role: 'user', content: 'Name three rivers.'},
]);
const full = await cairn.ai.complete({prompt: 'Hi'});   // {text, model, usage, stop_reason}
```

The call goes through the server with the server's key: **signed-in users
only** (an anonymous visitor of a public artifact gets a 401), each within a
daily request quota (`--ai-daily-limit`, 429 when reached). Errors carry
`.status` (401 signed out, 429 quota, 503 AI not configured, 502 upstream
error). Everything a page puts in a prompt is sent to Anthropic: never include
data the viewer should not see. In debug mode `cairn.ai` rejects with "cairn.ai
needs a Cairn server".

**Local debug mode.** Open the same directory without a Cairn server (any
static file server, or `file://`) and `cairn.js` switches to an in-browser
SQLite (sql.js/WebAssembly) persisted in browser storage; `cairn.me()` returns
`{id: 0, name: "Debug"}`. First load fetches sql.js from a CDN and caches it
for offline use; fully offline setups can drop `sql-wasm.js`/`sql-wasm.wasm`
next to `index.html`. See `examples/guestbook`.

More examples in [`examples/`](examples/): [`poll`](examples/poll/) — a
multi-file artifact (CSS, JS, SVG assets, a fetched `config.json`) —
[`drive`](examples/drive/) — a shared file drive built entirely on the
per-version file storage (uploads, folders, thumbnails, downloads) — and
[`todo-react`](examples/todo-react/) — TypeScript + React bundled with esbuild,
where a typed `TodoStore` hides every cairn.js detail from the UI.

## HTTP API

Authentication: `Authorization: Bearer <jwt>` (from `POST /api/auth/login`) or
`Bearer <api-key>`, or the session cookie set at login. Reads of public
artifacts need no auth; **writes always need auth**.

The `{id}` segment of artifact routes (APIs and page URLs alike) accepts
either the artifact id or a **resource reference** — a resource value such as
a Claude session id, or a resource row id. If the reference matches more than
one artifact the request fails with `409 Conflict`; use the artifact id then.

```
POST   /api/auth/login                      {email, password[, confirm]}  (403 with Google sign-in)
GET    /api/auth/config                     {password, google}: sign-in methods
GET    /api/me
GET|PATCH /api/me/settings                  {ntfyTopic} (empty: none), plus the server's ntfyUrl
POST   /api/me/settings/test-notification   [{ntfyTopic}] sends a test to it, else to the saved topic
GET    /api/users                           directory: id, name, email (any authed user)
GET    /api/artifacts                       ?name= ?limit= ?offset=  most recently updated first, with
                                            latestVersion (+ thumbnail URL when captured), versionCount,
                                            openComments, pinned
POST   /api/artifacts                       {name, description, public, slug}
GET|PATCH|DELETE /api/artifacts/{id}         PATCH {name, description, public, slug}; "slug": "" clears it
PUT|DELETE /api/artifacts/{id}/pin          pin for the calling user
POST   /api/artifacts/{id}/resources        {type, value}
DELETE /api/artifacts/{id}/resources/{rid}
GET    /api/artifacts/{id}/comments         ?status=open|resolved (default: all), oldest first
GET    /api/artifacts/{id}/comments/stream  SSE: live stream of comment.created|resolved|reopened|updated
                                            and db.write events; keepalive ": ping" every 15 s;
                                            Last-Event-ID (an event's SSE id) replays what was missed first
POST   /api/artifacts/{id}/comments         {body, parentId, versionId, anchor}
                                            anchor (thread roots only): {selector, quote ≤ 300 chars, path}
PATCH  /api/artifacts/{id}/comments/{cid}   {body} (author) and/or {resolved}
DELETE /api/artifacts/{id}/comments/{cid}   author or admin; a root takes its replies
GET    /api/artifacts/{id}/versions
POST   /api/artifacts/{id}/versions         multipart: archive (zip, or a single .html page), name, changelog
GET|PATCH|DELETE /api/artifacts/{id}/versions/{vid}
PUT    /api/artifacts/{id}/versions/{vid}   re-upload (data survives)
GET    /api/artifacts/{id}/versions/{vid}/source     published files: [{path, size, modifiedAt}]
GET    /api/artifacts/{id}/versions/{vid}/thumbnail  captured preview image (404 when none or stale); signed-in
                                                     users only, even on public artifacts: it can show the viewer
PUT    /api/artifacts/{id}/versions/{vid}/thumbnail  raw body: image/webp, image/jpeg or image/png, ≤ 1 MB;
                                            ?updatedAt= of the captured content (409 if replaced since)
GET    /api/artifacts/{id}/versions/{vid}/db/tables  tables and views, columns, row counts
POST   /api/artifacts/{id}/versions/{vid}/db/query   {sql, params}
POST   /api/artifacts/{id}/versions/{vid}/db/batch   {statements: [{sql, params}]}
GET    /api/artifacts/{id}/versions/{vid}/db/download
GET    /api/artifacts/{id}/versions/{vid}/files      list: [{path, size, modifiedAt}]
GET    /api/artifacts/{id}/versions/{vid}/files/{path}   download (ranges supported)
PUT    /api/artifacts/{id}/versions/{vid}/files/{path}   raw body upload (overwrites)
DELETE /api/artifacts/{id}/versions/{vid}/files/{path}
POST   /api/artifacts/{id}/ai               call Claude (auth required): {prompt | messages: [{role, content}],
                                            system, max_tokens, model} → {text, model, usage, stop_reason}
GET    /api/me/ai                           {enabled, model, models, maxTokens, dailyLimit, remaining}
GET    /api/admin/users|keys ...            admin management
```

`{vid}` is a version id or the alias `latest` (the newest version) on every
route above.

Notes on the AI proxy: exactly one of `prompt` (one user message) or
`messages` (roles `user`/`assistant`, first one `user`; `content` a string or
an array of `text`/`image`/`document` blocks, as in the Messages API).
`max_tokens` is clamped to `--ai-max-tokens` (also the default); `model` is
the server's `--ai-model` unless the page picks another current model from
`models`. `text` concatenates the answer's text blocks; check `stop_reason`
(`end_turn`, `max_tokens`, `refusal`, …). Unknown fields are a 400. Bodies
are capped at 200 KB (413), calls time out after 120 s (more for large
`--ai-max-tokens`); Anthropic errors come back as 502 with their
message. `remaining` is -1 without a daily limit.

Notes on the SQL proxy: one statement per `query` call (use `batch` for
scripts/transactions); write access is enforced at the connection level
(anonymous requests run on a `query_only` pool), never by parsing SQL; BLOBs
are returned base64-encoded; results are capped (`--max-query-rows`).

## CLI for agents

Set two environment variables and every command works headlessly:

```sh
export CAIRN_HOST=https://cairn.example.com
export CAIRN_API_KEY=cairn_xxxxxxxx_yyyyyyyy    # from the admin UI
export CAIRN_AGENT=Claude   # optional: the viewer's chat shows comments as from "Claude", not the key's owner
                            # (the default inside Claude Code, which sets CLAUDECODE=1)

cairn whoami --json
cairn artifact list --json
cairn push ./dist --artifact my-app --create --json   # prints the URLs
cairn push ./dist --artifact my-app --overwrite latest
cairn push ./my-page            # same directory, same artifact (new one the first time)
cairn comments list my-app      # open threads left in the viewer
cairn comments watch my-app     # live feed (SSE): new comments and replies as they arrive, Ctrl-C quits
cairn comments add my-app "Fixed in v3." --reply <comment-id> --resolve
cairn comments add my-app "Too small" --selector "main > h1" --quote "Results"   # about one element
cairn db query --artifact my-app --json "SELECT COUNT(*) FROM notes"
cairn files put ./report.pdf --artifact my-app --path exports/report.pdf
cairn files list --artifact my-app --json
cairn files get exports/report.pdf --artifact my-app --out ./report.pdf
```

All commands accept `--json`; errors exit non-zero with a message on stderr.
`cairn push` without `--artifact` publishes to the artifact the directory was
last pushed to from this machine (remembered in the CLI config), or creates a
private one named after the directory, like re-publishing the same file in
Claude keeps the same artifact. Artifacts without a description take the
`<title>` of their `index.html`.
Associate an agent session with `cairn artifact create --resource
claude-session=<id>` or `POST /api/artifacts/{id}/resources` — afterwards the
session id works anywhere an artifact id or name does:

```sh
cairn push ./dist --artifact <claude-session-id> --overwrite latest
cairn db query --artifact <claude-session-id> "SELECT ..."
```

A ready-made **Claude Code skill** ships in
[`skills/cairn-artifact/`](skills/cairn-artifact/SKILL.md), embedded in the
`cairn` binary: it teaches Claude the whole build → test locally → publish →
iterate workflow and the `cairn.js` API. Install it with:

```sh
cairn skill install                      # into ~/.claude/skills
cairn skill install --dir .claude/skills # for one project only
```

Run it again after updating cairn: the installed copy is replaced so it
matches the binary (a skill installed as a symlink to a checkout is left
alone). `cairn skill show` prints it without installing, `cairn skill list`
lists the skills. Inside this repo it is picked up automatically.

A second skill, [`skills/cairn/`](skills/cairn/SKILL.md), keeps
Claude attached to an artifact the way Claude Artifacts send comments to
Claude: `cairn watch <artifact>` prints one line per comment written in the
browser and per burst of database writes (the agent's own CLI replies are
left out, so it cannot loop). With `--once` it exits after the first one,
so Claude runs it as a background command (no time limit, unlike the
Monitor tool's 30 minutes) and re-arms it from the last event id. Claude answers, edits the page, republishes with
`--overwrite latest` and resolves the thread; a page can also queue requests
for Claude in its database. While it watches, the viewer's toolbar says
"Claude is watching", and pulses "Claude is thinking…" from the moment a
comment or database write from the browser reaches it until Claude writes
back. `cairn pull <artifact> <dir>` downloads a version's published files
when the source is not on the machine. `cairn watch` without an artifact
watches all of them at once (and the ones created while it runs), naming
the artifact on each line.

## MCP

`POST /mcp` is an [MCP](https://modelcontextprotocol.io) server (Streamable
HTTP, stateless: plain JSON answers, no SSE stream, so `GET /mcp` is 405).
Add `<mcp-url>` as a connector in claude.ai, grok.com, ChatGPT… and sign in:
nothing to copy.

Clients authenticate with **OAuth 2.1**, Cairn being its own authorization
server (`internal/server/oauth.go`, needs `--base-url`, which is the issuer):

- `POST /mcp` without a token answers 401 with
  `WWW-Authenticate: Bearer resource_metadata="…"`, pointing at the protected
  resource metadata (RFC 9728), which names Cairn as the authorization server
  (`/.well-known/oauth-authorization-server`, RFC 8414).
- Clients register themselves (`POST /oauth/register`, RFC 7591), public
  (`none`) or with a secret. Redirect URIs must be https, http on loopback, or
  a private-use scheme.
- `/oauth/authorize` sends the user through the usual sign-in (Google when
  configured), then a consent page names the client and where it redirects.
  Only existing Cairn accounts can approve, as everywhere else. PKCE S256 is
  mandatory.
- `/oauth/token`: 5-minute single-use codes, 1-hour access tokens, 30-day
  refresh tokens rotated at each use and revoked with the account's sessions
  (disable, password reset). Only hashes are stored.
- Access tokens are bound to the MCP endpoint (`aud`): they are refused
  everywhere else, so a connector can't call `/api` directly.

`--mcp-url` (`CAIRN_MCP_URL`) is the endpoint's external URL when a reverse
proxy serves it from another host or path (default `<base-url>/mcp`). The
proxy forwards that path to `/mcp` and
`/.well-known/oauth-protected-resource<path>` as is; authorization stays on
`<base-url>`, where the sign-in cookie lives. For example, with
`--mcp-url https://mcp.example.com/cairn/mcp`, in Caddy:

```
https://mcp.example.com {
	handle /cairn/mcp {
		rewrite * /mcp
		reverse_proxy cairn:8787
	}
	handle /.well-known/oauth-protected-resource/cairn/mcp {
		reverse_proxy cairn:8787
	}
}
```

API keys and session tokens work on `/mcp` too, for scripts.

### Gateway trust

A gateway of MCP connectors (one connector for several services, such as the
one at `https://vls.dev/mcp`) can call `/mcp` in a user's name instead of
holding a Cairn token per user (`internal/server/gateway.go`). Off unless
`--gateway-jwks` is set:

| Flag | Env | |
|------|-----|-|
| `--gateway-jwks` | `CAIRN_GATEWAY_JWKS` | JWKS file of the issuer of the gateway's workload tokens (empty: off) |
| `--gateway-issuer` | `CAIRN_GATEWAY_ISSUER` | their `iss` (default `https://vls.dev`) |
| `--gateway-subjects` | `CAIRN_GATEWAY_SUBJECTS` | their `sub`, comma-separated (default `docker:accueil`) |

The gateway sends `Authorization: Bearer <JWT>`, an ES256 token of that
issuer and subject whose `aud` is `--base-url`, checked against the JWKS file
(re-read when an unknown `kid` shows up, at most every 5 s; any other `alg`
is refused), plus `X-Gateway-User-Email` (the account that approved the
assistant at the gateway) and `X-Gateway-Client` (the assistant's name). The
request then runs as the Cairn account with that email, as Google sign-in
finds it: no account, or a disabled one, is a 403, never a new account. A
request carrying `X-Forwarded-For` is refused: the gateway calls Cairn
directly on the machine's network, not through the reverse proxy. Refusals
are logged and answer 401/403 with the reason. The token opens `/mcp` only.

| Tool | |
|------|-|
| `search_artifacts` | find artifacts by title, page text, data, file names and comments |
| `list_artifacts`, `get_artifact` | artifacts, versions, page URLs |
| `publish` | create an artifact from inline files (text or base64), add a version, or overwrite one (`replace_version`) |
| `update_artifact`, `delete_artifact` | rename, describe, public/private; delete |
| `read_source` | list or read a version's published files |
| `db_query`, `db_batch` | SQL on a version's shared database |
| `list_files`, `read_file`, `write_file`, `delete_file` | a version's file storage |
| `list_comments`, `add_comment`, `resolve_comment` | feedback threads from the viewer: read them (an `anchor` quotes the element a thread is about, with its CSS selector), reply (and resolve) after acting on them |

`version` defaults to the latest one everywhere. Each tool replays the
matching `/api` route in-process (`internal/server/mcp.go`), so limits and
validation are the API's.

### Events (push notifications)

`initialize` advertises an `events` capability alongside `tools`. The methods
follow the MCP Triggers & Events working group's
[design sketch](https://github.com/modelcontextprotocol/experimental-ext-triggers-events/blob/main/docs/design-sketch-proposal.md)
(SEP-3415), with its three delivery modes; ChatGPT uses the webhook one
([OpenAI's MCP events guide](https://developers.openai.com/plugins/build/mcp-events)).

| Method | |
|--------|-|
| `events/list` | The event names, their `delivery` modes (`poll`, `push`, `webhook`), `inputSchema` (filter arguments) and `payloadSchema`. |
| `events/poll` | The events since a cursor, request/response. |
| `events/stream` | The events as they happen, on an SSE response. |
| `events/subscribe` | Register a webhook URL for an event; cairn POSTs each matching payload. |
| `events/unsubscribe` | Stop deliveries for the same (name, arguments, callback URL) tuple. |

Five event names are exposed: `comment.created`, `comment.resolved`,
`comment.reopened`, `comment.updated` and `db.write`. The optional
`arguments.artifactId` narrows a subscription to one artifact. Every
signed-in user can read every artifact's events, like the rest of the API.

**Poll** — `events/poll` takes `name`, `arguments`, `cursor` (`null`: from
now), and optionally `maxEvents` (50 by default, 200 at most) and `maxAgeMs`.
It answers `events`, the next `cursor`, `hasMore`, `truncated` and
`nextPollMs` (15 s). No state is kept per client.

**Push** — `events/stream` takes the same parameters, as a request of its own
(not in a batch). The response is an SSE stream of JSON-RPC notifications:
`notifications/events/active` first (the cursor it starts from), then
`notifications/events/event` for each event (with the `cursor` after it), and
`notifications/events/heartbeat` every 25 s. Each carries the request's id
in `_meta["io.modelcontextprotocol/subscriptionId"]`. Closing the request
ends the subscription; reconnect with the last cursor.

**Cursors** — the last 1000 events are kept in memory. A cursor older than
that, or from before a restart, answers `truncated: true` and goes on from
there: re-read the comments or the database to catch up. `eventId` is unique
across restarts, for deduplication.

**Webhook** — `delivery.mode` is `"webhook"`. The callback URL must be
HTTPS (or `http://localhost` for local development). `delivery.secret` is
`whsec_<base64>` (decoded: 24–64 bytes). Before storing the subscription,
cairn POSTs a one-shot verification challenge the callback must echo. Each
event is then POSTed with [Standard Webhooks](https://www.standardwebhooks.com)
headers (`webhook-id`, `webhook-timestamp`, `webhook-signature: v1,<hmac>`)
plus `X-MCP-Subscription-Id`. Subscriptions live in memory and expire after
1 h — clients `events/subscribe` again before `refreshBefore` to extend.
Webhook deliveries aren't replayed (`cursor` is `null`) nor retried.

The sketch is not a ratified SEP yet; when it lands, this endpoint will
follow its final method names and error codes.

A lighter-weight alternative, for scripts and the `cairn` CLI itself, is the
SSE stream at `GET /api/artifacts/{id}/comments/stream` — see
[`cairn comments watch`](#cli-for-agents).

```sh
curl -s https://cairn.example.com/mcp -H "Authorization: Bearer $CAIRN_API_KEY" \
  -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
```

## Operations

- **Data layout** — everything lives under `--data-dir`: `cairn.db`
  (metadata), `secret.key` (JWT signing), `content/` (extracted version
  uploads), `dbs/` (per-version shared databases), `files/` (per-version file
  storage), `thumbs/` (gallery thumbnails; derived, safe to delete).
- **Backup** — `cairn backup --data-dir data --out backup/` snapshots live
  SQLite databases with `VACUUM INTO` and copies the rest. Safe while the
  server runs.
- **Config** — flags > `CAIRN_*` env (`CAIRN_ADDR`, `CAIRN_DATA_DIR`,
  `CAIRN_BASE_URL`, `CAIRN_TOKEN_TTL`, `CAIRN_MAX_UPLOAD_MB`, …). Set
  `--base-url https://…` behind TLS so cookies are marked Secure.
- **Sessions** — logins last `CAIRN_TOKEN_TTL` (default 7 days) *since last
  use*: once a session token is past half its lifetime, any request made
  with it gets a new one, in the `X-Cairn-Token` response header (the CLI
  saves it to its config) and, for browsers, a fresh `cairn_token` cookie.
  API keys never expire; OAuth access tokens are not renewed this way.
  Since renewal starts at half-life, a login left unused for between half
  and all of the TTL (3.5 to 7 days by default) expires.
- **Local mode** — for a single-user server on your own machine,
  `cairn serve --addr 127.0.0.1:8787 --local-user you@example.com` turns
  sign-in off: requests without valid credentials (including expired ones)
  act as that user, and the CLI needs only `CAIRN_HOST` or a stored host.
  The server refuses to start in this mode on a non-loopback address. Since
  any web page in your browser can reach 127.0.0.1, local mode also only
  answers loopback host names and the `--base-url` host (against DNS
  rebinding) and refuses cross-origin writes (`Sec-Fetch-Site`/`Origin`).
  Other programs running on the machine can still call it.
- **Password reset** — an admin resets the account; the user picks a new
  password at next sign-in. Tokens are invalidated instantly on reset/disable.
- **Google sign-in** — set `--google-client-id` / `--google-client-secret`
  (`CAIRN_GOOGLE_CLIENT_ID`, `CAIRN_GOOGLE_CLIENT_SECRET`) and `--base-url`,
  and register `<base-url>/auth/google/callback` as an authorized redirect
  URI of the OAuth client. Google then **replaces** email/password: the login
  page only offers Google, `POST /api/auth/login` answers 403, and "reset
  password" disappears from the admin UI. The trust model does not change:
  only accounts an admin created can sign in, matched on the verified Google
  email (the bootstrap admin's email must be a Google account). API keys keep
  working.
- **CLI sign-in** — `cairn login <server>` (`--host` works too; the scheme
  defaults to https, http for localhost; the server is remembered, so later
  a plain `cairn login` is enough, and with none at all it asks) opens the browser: after
  sign-in (password, Google, or none in local mode), `/auth/cli` asks to
  confirm, then hands a token to the CLI waiting on `127.0.0.1`. Over SSH,
  or on Linux with no display (e.g. a terminal app on a phone), or with
  `--code`, nothing listens there: the page shows a code to paste into the
  terminal instead: a short code (`ABCD-2345`, 10 minutes, single use, only
  redeemable with the state of that `cairn login`, via
  `POST /api/auth/cli/code`). `--code=false` forces the browser hand-off. For
  non-interactive use, `--email` (and `--password`) sign in from the
  terminal instead (password accounts only).
- **Comment notifications** — each user sets their own [ntfy](https://ntfy.sh)
  topic (gallery → their name → Notifications…, with a test button) and
  subscribes to it in the ntfy app. A new comment or reply notifies the
  artifact's creator, the users who pinned it and the people who already
  wrote in the thread — never its author, nor disabled users. Messages go to
  `--ntfy-url` (`CAIRN_NTFY_URL`, default `https://ntfy.sh`; point it at a
  self-hosted ntfy to keep comments off ntfy.sh, with `CAIRN_NTFY_TOKEN` if
  it requires an access token) through ntfy's JSON publish
  API, in the background (10 s timeout, failures logged, never failing the
  comment). With `--base-url` set, tapping a notification opens the
  artifact's comments. ntfy topics are readable by whoever knows their name:
  pick hard-to-guess ones.
- **AI runtime** — `--anthropic-api-key` (`CAIRN_ANTHROPIC_API_KEY`) lets
  artifacts call Claude through `cairn.ai` (`POST /api/artifacts/{id}/ai`);
  without it the endpoint answers 503. The key stays on the server. Signed-in
  users only, `--ai-daily-limit` requests per user per UTC day (default 200,
  `0` = unlimited; counted in memory, so a restart resets it; calls Anthropic
  answers with an error are not counted, aborted ones are), `--ai-max-tokens`
  caps each answer (default 4096; calls time out after 120 s, longer for
  caps above ~4800 tokens),
  `--ai-model` picks the default model (default `claude-sonnet-5-5`; pages may
  also ask for `claude-opus-5-5` or `claude-haiku-5-5`). Requests on Sonnet
  5.5 and Opus 5.5 opt into Anthropic's server-side refusal fallback. Each call
  is logged at info level with the user's email, the artifact and the token
  counts (`ai request …`).

## Cairn vs. Claude Artifacts

| | Claude Artifacts | Cairn |
|---|---|---|
| Hosting | claude.ai, Anthropic accounts | self-hosted, your domain, your disk |
| Content | single-page, strict CSP | full multi-file SPA dirs, no CSP wall |
| Shared data | capability-gated runtime | first-class SQLite (raw SQL, transactions, cross-version migration, downloadable file) + per-version file storage |
| Versioning | product history | explicit versions + changelogs, stable URLs, re-upload; the viewer follows the latest live |
| Feedback | comments on artifacts | comment threads per artifact, read and answered by agents (MCP, CLI) |
| Automation | Claude's Artifact tool | any agent via CLI/API keys — model-agnostic |
| AI runtime | `window.claude` in page | `cairn.ai.ask/chat/complete` through the server's Anthropic key, signed-in users only, per-user daily quota |
| Security | sandboxed for untrusted viewers | trust-based, invited users only |

## Development

```sh
go test ./...        # unit + integration tests
./scripts/e2e.sh     # full end-to-end smoke test against a real server
```
