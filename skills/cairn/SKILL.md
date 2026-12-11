---
name: cairn
description: The proactive Cairn agent (session "💪 cairn agent", started as `/cairn` with no artifact, watches every artifact). Stays attached to a Cairn artifact (or to all of them at once) and reacts live to what people do on it in the browser: comments (answer, change the page and republish, resolve) and writes to its shared database (requests the page queues for Claude), the way Claude Artifacts send comments to Claude. Use when asked to watch, follow, babysit or "react to" an artifact or all artifacts (invoked with no artifact, it watches every one), to "listen to my comments" or "wait for feedback" on one, to keep iterating on an artifact from the comments, to make a page whose buttons or forms ask Claude to do something, or to "start the cairn agent".
---

# Reacting live to a Cairn artifact

`cairn watch <artifact>` prints one short line per thing people do on the
artifact in their browser. With `--once` it exits after the first one: run
it as a **background shell command** (Bash `run_in_background`), which has
no time limit, and its exit wakes this session within seconds, with no
polling and no `/loop`. Do not use the Monitor tool for this: it kills
every watch after 30 minutes, so the session wakes up to re-arm it even
when nothing happens. Load the `cairn-artifact` skill too: it has the
publish, comments and database commands this one relies on.

**No artifact given** (`/cairn` alone, or "watch all my artifacts"):
watch every artifact with one waiter, `cairn watch --once` without an artifact.
It prints one `watching …` line per artifact, picks up artifacts created
while it runs (within 30 s), and puts the artifact on every event line (the
`ready` line, printed once every artifact's stream is connected, names
none):

```
[ev 5f3a9c1e.11] ready: caught up, new events follow
[ev 5f3a9c1e.12] guestbook (5f0c…): comment 94bf… by Ann on index.html: make it darker
```

Do the steps below the same way, with these differences: catch up on every
artifact (`cairn artifact list`, then `cairn comments list <id>` on each);
learn what a page is for, and pull its source, only when something happens
on it, not up front; and act on the artifact named in each line.

## Session name

`/cairn` with no artifact is a standing proactive agent named
`💪 cairn agent`. Start it with
`claude --bg --name "💪 cairn agent" "/cairn"` (no `/loop`: the background
waiter wakes it). In a session started that way, and only there, if
`~/.claude/bin/session-name` exists, run
`~/.claude/bin/session-name "💪 cairn agent"` right after each re-arm
(never before: the waiter comes first): a background session renames
itself (`ok` or `renamed`); when it exits 1 (an interactive session), pass
on the `/rename 💪 cairn agent` line it prints once, the first time, not on
every re-arm. A session asked to watch in the middle of other work, or
watching a single artifact, keeps its own name.

## Start

1. **Find the artifact and its source.** Run `cairn watch <artifact>` once
   with a short timeout (`timeout 5 cairn watch <artifact>`), or read the
   first line of the waiter's output file once it is armed:

   ```
   watching <name> (<id>), latest version <vid>, viewer <url>; source: <dirs>; db: items(12 rows), …
   ```

   `source` lists the local directories this artifact was pushed from. When
   it says none, get the published files with `cairn pull <id> <dir>` (into
   the project you work in, or a new directory) before editing anything;
   a later `cairn push <dir>` then goes back to the same artifact. If the
   page is built (React, esbuild…), edit the sources, not the build output,
   and ask where they are when no directory is known.

2. **Catch up.** Comments left before you started do not come through the
   stream: `cairn comments list <id>` and handle the open threads whose
   last word is not yours, as below.

3. **Know what the page is for.** Skim `index.html` and the tables
   (`cairn db query --artifact <id> "SELECT name, sql FROM sqlite_master"`),
   and ask the user what you should do when the database changes if it is
   not obvious (see "Database writes").

4. **Arm the waiter** (Bash, `run_in_background: true`, no timeout):

   ```sh
   cairn watch <id> --once     # one artifact
   cairn watch --once          # every artifact
   ```

   It prints the `watching …` header, the `ready` line, then exits after the
   first event line (with any database lines still in their debounce
   window). When it exits, read its output file and **re-arm first, before
   handling anything**, with `--last-event-id <id>`, `id` being the last
   `[ev id]` it printed (like `5f3a9c1e.17`; the `ready` line has one too):

   ```sh
   cairn watch <id> --once --last-event-id 5f3a9c1e.17
   ```

   The new waiter first prints what happened in between, so nothing is
   missed while you work, and it exits at once if something already did.
   Re-arming right away also keeps the viewer's "Claude is watching" and
   "thinking" states: the server forgets them 90 s after the last waiter
   left. Your own `--resolve` and database writes come back as events
   (see "What the lines mean"): note them, re-arm, move on. Event ids are
   shared by all artifacts, so this works for `cairn watch` alone too. The
   server keeps only its last 1000 events, and none from before it
   restarted, so after a long gap or a restart (a different prefix before
   the dot) catch up with `cairn comments list <id>` as in step 2. Before
   arming, check (TaskList) that no waiter for the same artifact runs
   already. Keep going until the user says to stop, then `TaskStop` the
   waiter.

   The waiter exits with an error when the CLI cannot start (bad artifact,
   no credentials); network drops it rides out by itself. On a non-zero
   exit, read the error before re-arming, and do not re-arm in a loop.

5. **Tell the user** in one line that you are watching, with the viewer URL
   (`<host>/shared/<id>`): they comment there, and the page reloads by
   itself after each of your pushes. The viewer's toolbar shows "Claude is
   watching" while a waiter runs (`--as <name>` to show another name).

The viewer turns that into a pulsing "Claude is thinking…" as soon as
something done in the browser reaches you, and shows "Claude ···" (a typing
indicator) at the end of each thread waiting for you. A thread stops waiting
when you reply in it (`--reply <thread-id>`; a new thread does not count) or
it is resolved; a database write from the page, when you write to the
database. Either way, after 10 minutes at most. So reply last, once the
change is pushed, and reply in every thread you handled, even to say you did
nothing: otherwise the page says you are still writing.

The session must stay alive for this to work (a background job, or a
terminal left open): say so if the user seems about to close it.

## What the lines mean

```
[ev 5f3a9c1e.11] ready: caught up, new events follow
[ev 5f3a9c1e.12] comment 94bf… by Ann on index.html "Results" (main > h2): make it darker
[ev 5f3a9c1e.13] reply 1c2d… in thread 94bf… by Ann: and bigger
[ev 5f3a9c1e.14] edited 1c2d… by Ann: and much bigger
[ev 5f3a9c1e.15] reopened 94bf…
[ev 5f3a9c1e.16] resolved 94bf…
[ev 5f3a9c1e.17] db: 3 writes to version 884a… (cairn db query to see them)
```

Only comments written (or edited) in the browser are printed: your own replies (posted
with the CLI) never come back to you, so answering cannot loop. `resolved`
lines are printed whoever resolved: the ones right after your own
`--resolve` are yours, ignore them. `db` lines merge writes landing within
3 s (`--debounce`) and say nothing about who wrote: count the writes you
make yourself and ignore the matching line. The `ready` line asks nothing
of you: it only gives an id to re-arm from.

## Comments

For each `comment`, `reply`, `edited` or `reopened` line:

1. Read the whole thread when it is not a new one
   (`cairn comments list <id> --json`, find it by id). The quote and
   selector say which element it is about: find it in the source by the
   quoted text first, the selector is brittle.
2. Decide, then act:
   - **A change to make** — edit the source, check it (at least that the
     page still loads: `index.html` at the root, no console error you can
     spot), publish over the current version so its data is kept, then
     answer and resolve:

     ```sh
     cairn push <dir> --artifact <id> --overwrite latest
     cairn comments add <id> "Darker palette, and the title is bigger." --reply <thread-id> --resolve
     ```

     Only make a new version (`--name v2`, empty database) when the user
     asks for one.
   - **A question** — answer it in a reply; resolve only if nothing is left
     to do.
   - **Unclear, or a choice only the user can make** — ask in a reply and
     leave the thread open.
   - **Not for you** (people talking to each other) — do nothing.
3. Write replies like a colleague in the comment's language: what changed,
   in one or two sentences. Link every merge request, ticket, doc, commit
   or thread you mention, as `[label](https://…)`: the viewer shows the
   label only (`[!2128](https://gitlab.com/…/merge_requests/2128)` reads
   "!2128"). It renders no other Markdown. Several comments arriving
   together: handle them all, then push once.
4. Say in one line in the session what you did, so someone reading it later
   follows along.

## Database writes

A `db` line means the page's users changed its data. What to do depends on
what the page is for, which is why you asked at the start:

- **Nothing asked** — look (`cairn db query --artifact <id> "SELECT * FROM
  <table> ORDER BY rowid DESC LIMIT 5"`), and mention in the session only
  what matters (a new submission, a vote that changes the outcome). Do not
  write to the database unless the user said so.
- **A queue of requests for Claude** — the page's way of asking you to do
  something, like a button in Claude Artifacts that calls Claude, except
  that you have this whole session's tools (files, other CLIs, the web).
  Process each pending row and write the answer back:

  ```sh
  cairn db query --artifact <id> "SELECT id, prompt FROM claude_requests WHERE status = 'pending' ORDER BY id"
  cairn db query --artifact <id> --params '["<answer>", 7]' \
    "UPDATE claude_requests SET status = 'done', answer = ?, answered_at = datetime('now') WHERE id = ?"
  ```

  Mark a row `'working'` first when it takes more than a few seconds, and
  `'error'` with the reason in `answer` when you cannot do it. Your own
  updates come back as `db` lines: ignore those.

When you build a page meant to be driven this way, give it that table
(created with `cairn.db.migrate`), insert a row per request, and have the
page re-read the row every 2 seconds until `status` is `done` or `error`
(`cairn.js` has no live queries). Say on the page that Claude answers only
while a session watches it. For simple text generation that needs no tools,
`cairn.ai.ask` from the page is enough and needs no watcher.

## Without background commands

In an agent that is not woken when a background command exits, run
`cairn watch <id> --json` (no `--once`) in the background into a file and
read the new lines on each turn, or, as a last resort, poll
`cairn comments list <id>` on a timer: it does not see database writes.
