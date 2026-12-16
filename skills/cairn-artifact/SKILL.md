---
name: cairn-artifact
description: Build, publish, read and iterate on web artifacts (single-page apps with optional shared SQLite data) on a Cairn server with the cairn CLI. Use when asked to create, publish, update, or share an artifact, dashboard, tool, or mini-app on Cairn, whenever a Cairn artifact URL is given (`<host>/shared/<id>`, `<host>/artifacts/<id>/…`), to read, watch or act on the comments people left on one, to read/write an artifact's shared database or file storage, and whenever a cairn command errored.
---

# Publishing artifacts to Cairn

An artifact is a directory with an `index.html` (plus any relative assets),
hosted at a stable URL by a Cairn server. Each published *version* owns a
shared SQLite database and a file storage that all viewers of that version
read and write through `cairn.js`. Pages can also call Claude with
`cairn.ai` when the server has an Anthropic API key. Read
`cairnjs-reference.md` in this skill directory before writing code that uses
the shared database, file storage, user or AI APIs.

## Prerequisites

Check once per session:

```sh
cairn whoami --json
```

- If the binary is missing, build it from this repo: `go build ./cmd/cairn`.
- If not authenticated, either environment variables are set
  (`CAIRN_HOST` + `CAIRN_API_KEY`) or a stored login exists
  (`cairn login <server>` opens the browser, where the user signs in
  and confirms; it needs the user at the browser. Over SSH or with no
  display it prints a link to open on any device and asks for the short
  code the page shows. Password servers without a browser:
  `cairn login <server> --email <email> --password <password>`).
  Ask the user for a host and credentials if neither works — do not guess.

## Workflow

### 1. Build the artifact directory

Create a self-contained directory (e.g. `./artifact/`):

- `index.html` at the root — required.
- Relative asset paths only (`./app.js`, `fetch('data.json')`). Never absolute
  paths like `/app.js`: the artifact is served under
  `/artifacts/{id}/{versionId}/` (or `/artifacts/{id}/latest/`).
- For client-side routing use hash routing, or extension-less paths (they fall
  back to `index.html`).
- To use the shared database or user info, include
  `<script src="./cairn.js"></script>` — the server injects this file into
  every version's URL space; do not create it yourself.
- Create the schema with the run-once migration helper, never with plain
  `CREATE TABLE` at startup (concurrent viewers would race):

```js
await cairn.ready();
await cairn.db.migrate('001-init', [
  {sql: 'CREATE TABLE items (id INTEGER PRIMARY KEY, body TEXT NOT NULL)'}
]);
```

### 2. Test locally before publishing

Opening the directory without a Cairn server runs `cairn.js` in debug mode:
an in-browser SQLite persisted in browser storage, user `{id: 0, name:
"Debug"}`. Serve it with any static server (`python3 -m http.server -d
./artifact`) and check the browser console for errors, or at minimum verify
the directory has `index.html` at its root.

### 3. Publish

First publication — create the artifact and attach the current session id as
a resource so it can be found again later:

```sh
cairn push ./artifact --artifact "<artifact-name>" --create \
  --name v1 --changelog "<what this version is>" --json
cairn artifact create --name x --resource claude-session=<session-id>  # only if creating without push
```

To attach the session to an artifact created via `push --create`:

```sh
curl -sf -X POST "$CAIRN_HOST/api/artifacts/<artifactId>/resources" \
  -H "Authorization: Bearer $CAIRN_API_KEY" -H 'Content-Type: application/json' \
  -d '{"type":"claude-session","value":"<session-id>"}'
```

Without `--artifact`, `cairn push ./artifact` publishes to the artifact this
directory was last pushed to from this machine, or creates a new private one
named after the directory (its parent for `dist`, `build`…). The artifact's
title comes from the page's `<title>` unless it has a description already.

The `--json` output contains the artifact id, version id and the URLs. Always
report the viewer URL to the user:

- viewer (`viewer_url`): `<host>/shared/<artifactId>` — the page with its
  versions, comments, data and source; it follows the latest version and
  reloads by itself when you push again, so the user can keep it open
- full screen (`url`): `<host>/artifacts/<artifactId>/latest/` — the page
  alone; it always shows the latest version, so it stays valid after later
  pushes. Give this one when the user wants a full-screen link.
- one exact version (`version_url`):
  `<host>/artifacts/<artifactId>/<versionId>/` — pinned: it never moves to a
  newer version. Only give it when the user wants a frozen link.

Public vs private: add `--public` to `push --create` (or
`cairn artifact update <id> --public true|false`) — public means anyone with
the link can view and read data; private requires sign-in. Ask the user if
unclear.

Short address: `cairn artifact update <id> --slug plan-garage` makes
`<host>/plan-garage/` the address of the latest version; the
`/artifacts/<id>/latest/` link and earlier slugs redirect to it, so it is
safe to rename. Load cairn.js with a relative `./cairn.js` so it works there.

### 4. Iterate vs release

- **Iterating on work in progress** — overwrite the current version; its
  shared database is preserved:

  ```sh
  cairn push ./artifact --artifact <id> --overwrite latest
  ```

- **Publishing a new release** — new version, fresh empty database, old
  version stays reachable:

  ```sh
  cairn push ./artifact --artifact <id> --name v2 --changelog "<changes>"
  ```

  If the new version needs the old data, migrate it client-side: read from the
  previous version with `cairn.db.query(sql, params, {version: '<oldVid>'})`
  (read-only) inside a `cairn.db.migrate()` step.

### 5. Act on feedback

People comment on artifacts in the viewer. When asked to improve an
artifact, or to "address the feedback", read the open threads first:

```sh
cairn comments list <id>            # open threads, with their comment ids
cairn comments list <id> --all      # resolved ones too
```

A thread about one element of the page shows an `element:` line: its text
in quotes (or only the text the reviewer selected in it), its CSS selector and
the page. Find it in the source by that text
first (the selector is a DOM path, brittle across rebuilds).

After publishing the change, answer each thread you handled and resolve it,
so the reviewer sees what changed and where:

```sh
cairn comments add <id> "Darker palette in v3 (#3)." --reply <comment-id> --resolve
```

Leave threads you did not handle open, and say why in a reply when relevant.
Comments are plain text where bare URLs and `[label](https://…)` become
links (the viewer shows the label): link what you mention, e.g.
`[!2128](https://gitlab.com/…/merge_requests/2128)`.

To wait for feedback on something you just published, stream it instead of
polling `comments list`:

```sh
cairn comments watch <id>           # one line per new comment, reply, resolve, reopen or edit
cairn comments watch <id> --json    # one JSON object per line
```

It reconnects by itself (backoff up to 30 s); `--last-event-id <id>` (an
event's or the `ready` frame's `cursor` in `--json`) resumes after a known event, first sending
what happened since among the server's last 1000 events (none from before a
server restart). To stay attached and react to comments and database
writes as they happen, load the `cairn` skill (`cairn watch <id> --once` as a
background command, re-armed after each event). Over MCP, the `/mcp` endpoint offers the same as events
(`events/list`, `events/subscribe`, `comment.created`…).
To start a thread about one element (e.g. to point a reviewer at what
changed), give its text and/or a selector; replies never take these flags:

```sh
cairn comments add <id> "New legend here." --quote "Results so far" --selector "main > h2" [--page index.html]
```

### 6. Inspect data when needed

```sh
cairn db query --artifact <id> --json "SELECT * FROM items LIMIT 10"
cairn db query --artifact <id> --params '["x"]' "INSERT INTO items (body) VALUES (?)"
```

(For `db query`, flags must come before the SQL string — it is the final
positional argument.)

File storage (uploads/downloads target the latest version unless `--version`):

```sh
cairn files list --artifact <id> --json
cairn files put ./local.png --artifact <id> --path images/local.png
cairn files get images/local.png --artifact <id> --out ./local.png
cairn files delete images/local.png --artifact <id>
```

## Reading an artifact someone shared

1. `cairn artifact show <id> --json` — the artifact and its versions.
2. `cairn comments list <id> --all` — its feedback (empty is normal).
3. The page itself is **not** in the file storage: `cairn files get
   index.html` is a 404, as expected. Open
   `<host>/artifacts/<id>/latest/` in a browser where the user is signed
   in, or use the read tool of a Cairn MCP connector when one is connected.
   An anonymous `curl` of a private page (or of `/shared/<id>`) only gets a
   redirect to `/login`. To change it, `cairn pull <id> <dir>` downloads the
   published files; `cairn push <dir>` then publishes back to it.

## Addressing artifacts

Anywhere an artifact id is expected (`--artifact`, API paths, page URLs), you
may also pass an exact artifact name or a **resource value such as a Claude
session id**. A reference matching several artifacts fails with a 409 — fall
back to the artifact id. So to find "the artifact from this session":
`cairn artifact show <session-id> --json`.

## Footguns

- `cairn files` is the version's file storage (what `cairn.files` reads and
  writes), not the published page.
- `files put` takes the local file as its positional and the storage path
  as `--path` (default: the file name); `files get` and `files delete` take
  the storage path as their positional and have no `--path`.
- Most commands take their positional (id, file, path) either first or
  after all the flags, never between two flags. `db query` is stricter: the
  SQL must come after every flag.
- `cairn open <id>` already prints the URL (`--print` does not exist);
  `--browser` also opens it, `--shared` gives the viewer URL.
- A group without a subcommand (`cairn files`, `cairn artifact`…) prints its
  usage and exits 1: use `-h` to look at a command, not a bare call.

## Rules

- Never hand-build upload zips or POST multipart yourself; use `cairn push`.
- One SQL statement per `query` call; use `batch`/`migrate` for scripts.
- Store binary or large data (images, exports, attachments) in the file
  storage (`cairn.files`, `cairn files`), never as base64 blobs in the shared
  database; keep the database for structured rows that reference file paths.
- Do not store secrets in artifact files or the shared database: everything is
  readable by all users of the server (and by anyone, if public).
- `cairn.ai` (Claude from the page) works for signed-in viewers only, within
  a daily quota, and only when the server has an Anthropic key: check
  `cairn.ai.status()` and keep the page usable without it.
- On errors the CLI exits non-zero with a message on stderr; `--json` output
  goes to stdout.
