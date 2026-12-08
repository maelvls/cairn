package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aloisdeniel/cairn/internal/client"
	"github.com/aloisdeniel/cairn/internal/store"
)

const watchUsage = `usage: cairn watch [<artifact>] [--all] [--as Claude] [--debounce 3s] [--json] [--last-event-id <id>] [--once]

Prints what people do on an artifact, one short line per event, for an agent
to react to (e.g. Claude Code's Monitor tool, or a background shell with
--once):

  [ev 5f3a9c1e.11] ready: caught up, new events follow
  [ev 5f3a9c1e.12] comment 94bf… by Ann on index.html "Results" (main > h2): make it darker
  [ev 5f3a9c1e.13] reply 1c2d… in thread 94bf… by Ann: and bigger
  [ev 5f3a9c1e.14] resolved 94bf…
  [ev 5f3a9c1e.15] db: 3 writes to version 884a… (cairn db query to see them)

Without an artifact, watches every artifact you can list, and picks up the
ones created while it runs (checked every 30s, and what happened on them
before is printed too). Each event line then names its artifact after the
event id:

  [ev 5f3a9c1e.12] guestbook (5f0c…): comment 94bf… by Ann: make it darker

Only comments written (or edited) in the browser are printed: those posted
with the CLI or over MCP (the agent's own replies) are left out, unless
--all. Writes to the shared database carry no detail; the ones landing
within --debounce of each other are merged into one line. The first line
describes the artifact (one line per artifact without one): its viewer URL,
the local directories it was pushed from (or none: see cairn pull) and its
tables; the ready line follows once connected (after what --last-event-id
missed; without an artifact, once every artifact's stream is).

Each line starts with an event id: pass the last one as --last-event-id
when restarting, and the server first sends what happened in between (ids
are shared by all artifacts, so this works without an artifact too). Only
as far back as its last 1000 events, and nothing from before a server
restart. A bare number (as printed before ids named the server process) is
taken as the running server's: after a restart, it can skip events.

While it runs, the artifact's viewer shows that --as (default: Claude)
watches, pulsing while something done in the browser waits for an answer:
until a comment or database write made with the CLI or over MCP, or for 10
minutes at most.

Runs until interrupted (SIGINT or SIGTERM); reconnects by itself. With
--once, exits after the first event line instead (the header and ready lines
do not count; what --last-event-id missed does, so nothing is skipped
between runs), with the database lines still in their --debounce window
printed too: run it again with the last id printed as --last-event-id. That
suits an agent that waits on a command exiting, with no time limit, rather
than on a stream.
`

// watchLine is one event as --json prints it.
type watchLine struct {
	Event        string               `json:"event"` // comment, reply, resolved, reopened, edited, db, ready
	ID           string               `json:"id"`    // event id, for --last-event-id
	Artifact     string               `json:"artifact,omitempty"`
	ArtifactName string               `json:"artifactName,omitempty"`
	Comment      string               `json:"comment,omitempty"`
	Thread       string               `json:"thread,omitempty"`
	Author       string               `json:"author,omitempty"`
	Via          string               `json:"via,omitempty"`
	Body         string               `json:"body,omitempty"`
	Anchor       *store.CommentAnchor `json:"anchor,omitempty"`
	Version      string               `json:"version,omitempty"`
	Writes       int                  `json:"writes,omitempty"`
	Occurred     string               `json:"occurredAt,omitempty"`
}

// artifactEvent is an event of one of the watched artifacts.
type artifactEvent struct {
	artifact *store.Artifact
	*client.CommentEvent
}

// watchRelist is how often watching every artifact looks for new ones.
var watchRelist = 30 * time.Second

func runWatch(args []string) error {
	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	all := fs.Bool("all", false, "also print comments posted with the CLI or over MCP")
	as := fs.String("as", "Claude", "the name the viewer shows as watching")
	debounce := fs.Duration("debounce", 3*time.Second, "merge database writes landing within this window into one line")
	jsonOut := fs.Bool("json", false, "one JSON object per line")
	lastID := fs.String("last-event-id", "", "resume after this event id (as printed, like 5f3a9c1e.12)")
	once := fs.Bool("once", false, "exit after the first event line")
	fs.Usage = func() { fmt.Fprint(fs.Output(), watchUsage) }
	pos, err := positionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return errors.New(watchUsage)
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	out := &watchPrinter{json: *jsonOut, w: os.Stdout, every: len(pos) == 0}
	// Monitor stops its command with SIGTERM: print the pending lines then
	// too.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	events := make(chan artifactEvent)

	if len(pos) == 1 {
		a, err := c.ResolveArtifact(pos[0])
		if err != nil {
			return err
		}
		out.header(c, a)
		go watchArtifact(ctx, c, a, *lastID, *as, events)
		return printEvents(ctx, out, events, *debounce, *all, *once, []string{a.ID})
	}
	list, err := c.ListArtifacts()
	if err != nil {
		return err
	}
	started := make(chan struct{})
	go watchEvery(ctx, c, list, out, *lastID, *as, events, started)
	// The header lines come first: meanwhile the streams wait to be read
	// (the server sends from its event log, so nothing is lost).
	<-started
	initial := make([]string, len(list))
	for i, a := range list {
		initial[i] = a.ID
	}
	return printEvents(ctx, out, events, *debounce, *all, *once, initial)
}

// watchArtifact forwards the events of one artifact until ctx ends,
// reconnecting with a backoff and resuming after the last event it got.
func watchArtifact(ctx context.Context, c *client.Client, a *store.Artifact, lastID, agent string, events chan<- artifactEvent) {
	backoff := time.Second
	cur := lastID
	for ctx.Err() == nil {
		n, err := pumpEvents(ctx, c, a, cur, agent, events)
		if n != "" {
			cur = n
		}
		if err == nil || ctx.Err() != nil {
			backoff = time.Second
			continue
		}
		fmt.Fprintf(os.Stderr, "watch %s: %v (retry in %s)\n", a.Name, err, backoff)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

// streamStopped is the event watchEvery sends printEvents for an artifact
// whose stream it stops (the artifact is gone): printEvents then stops
// waiting for its ready frame. Not a name the server sends.
const streamStopped = "watch: stream stopped"

// watchEvery watches the artifacts in initial, closes started once their
// header lines are printed, then looks for new and deleted ones every
// watchRelist.
func watchEvery(ctx context.Context, c *client.Client, initial []*store.Artifact, out *watchPrinter, lastID, agent string, events chan<- artifactEvent, started chan<- struct{}) {
	running := map[string]context.CancelFunc{}
	update := func(list []*store.Artifact, from string) {
		seen := map[string]bool{}
		for _, a := range list {
			seen[a.ID] = true
			if running[a.ID] != nil {
				continue
			}
			actx, acancel := context.WithCancel(ctx)
			running[a.ID] = acancel
			go watchArtifact(actx, c, a, from, agent, events)
			out.header(c, a)
		}
		for id, stop := range running {
			if seen[id] {
				continue
			}
			stop()
			delete(running, id)
			select {
			case events <- artifactEvent{&store.Artifact{ID: id}, &client.CommentEvent{Name: streamStopped}}:
			case <-ctx.Done():
				return
			}
		}
	}
	update(initial, lastID)
	if len(initial) == 0 {
		out.note("no artifacts yet; new ones will be watched as they appear")
	}
	close(started)
	// An artifact found later was created after the listing above: every
	// event the server logged for it is new, so its stream replays them all
	// (a bare 0 is the start of the running server's log), unless
	// --last-event-id says where to resume.
	from := lastID
	if from == "" {
		from = "0"
	}
	t := time.NewTicker(watchRelist)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			list, err := c.ListArtifacts()
			if err != nil {
				fmt.Fprintf(os.Stderr, "watch: listing artifacts: %v\n", err)
				continue
			}
			update(list, from)
		}
	}
}

// printEvents prints events until ctx ends. Database writes are batched per
// artifact: the first one starts the window, the line is printed when it
// closes. Lines come out in event order, so that the last id printed is a
// checkpoint: a line first prints the pending database lines before it.
// Once the streams of the initial artifacts are all caught up, a ready line
// gives a checkpoint even when nothing happens; later ready frames
// (reconnections, artifacts found later) only move the cursor their stream
// resumes from. With once, it returns after the first event line, printing
// the pending database lines first.
func printEvents(ctx context.Context, out *watchPrinter, events <-chan artifactEvent, debounce time.Duration, all, once bool, initial []string) error {
	pending := map[string]*watchLine{}
	flushed := make(chan *watchLine)
	// flushBefore prints the pending lines whose last write comes before
	// the event numbered seq (all of them for 0), in event order.
	flushBefore := func(seq uint64) {
		var ls []*watchLine
		for _, l := range pending {
			if seq == 0 || cursorSeq(l.ID) < seq {
				ls = append(ls, l)
			}
		}
		sort.Slice(ls, func(i, j int) bool { return cursorSeq(ls[i].ID) < cursorSeq(ls[j].ID) })
		for _, l := range ls {
			out.print(l)
			delete(pending, l.Artifact)
		}
	}
	// printDB closes the window of the pending line l, after the other
	// artifacts' earlier ones.
	printDB := func(l *watchLine) {
		delete(pending, l.Artifact)
		flushBefore(cursorSeq(l.ID))
		out.print(l)
	}
	// Until the ready line: waiting holds the initial artifacts whose
	// stream is not caught up yet, and latest the cursor each initial
	// stream got last. Once none waits, every event up to the lowest of
	// those has been received, for all of them.
	waiting, latest := map[string]bool{}, map[string]string{}
	for _, id := range initial {
		waiting[id], latest[id] = true, ""
	}
	readyDone := len(waiting) == 0
	checkReady := func() {
		if readyDone || len(waiting) > 0 {
			return
		}
		readyDone = true
		at := ""
		for _, cur := range latest {
			if at == "" || cursorSeq(cur) < cursorSeq(at) {
				at = cur
			}
		}
		if at == "" { // every initial artifact went away
			return
		}
		flushBefore(0)
		out.print(&watchLine{Event: "ready", ID: at})
	}
	for {
		select {
		case <-ctx.Done():
			flushBefore(0)
			return nil
		case l := <-flushed:
			if pending[l.Artifact] == l {
				printDB(l)
			}
		case e := <-events:
			a := e.artifact
			if !readyDone {
				if e.Name == streamStopped {
					delete(waiting, a.ID)
					delete(latest, a.ID)
				} else if _, ok := latest[a.ID]; ok {
					latest[a.ID] = eventCursor(e.CommentEvent)
					if e.Name == "ready" {
						delete(waiting, a.ID)
					}
				}
			}
			switch e.Name {
			case "ready", streamStopped:
			case "db.write":
				var d struct {
					VersionID string `json:"versionId"`
				}
				json.Unmarshal(e.Data, &d)
				p := pending[a.ID]
				if p != nil && p.Version != d.VersionID {
					printDB(p)
					p = nil
				}
				if p == nil {
					p = &watchLine{Event: "db", Artifact: a.ID, ArtifactName: a.Name, Version: d.VersionID, Occurred: e.OccurredAt}
					pending[a.ID] = p
					go func() {
						select {
						case <-time.After(debounce):
							select {
							case flushed <- p:
							case <-ctx.Done():
							}
						case <-ctx.Done():
						}
					}()
				}
				p.Writes++
				p.ID = eventCursor(e.CommentEvent)
			default:
				if l := commentLine(e.CommentEvent, all); l != nil {
					flushBefore(0)
					l.Artifact, l.ArtifactName = a.ID, a.Name
					out.print(l)
				}
			}
			checkReady()
		}
		if once && out.printedEvent() {
			flushBefore(0)
			return nil
		}
	}
}

// cursorSeq is the event number in a cursor ("5f3a9c1e.12", or a bare "12"
// from older servers), to order those of one server process.
func cursorSeq(cursor string) uint64 {
	n, _ := strconv.ParseUint(cursor[strings.LastIndexByte(cursor, '.')+1:], 10, 64)
	return n
}

// pumpEvents forwards the events of one SSE connection, returning the
// cursor of the last event seen.
func pumpEvents(ctx context.Context, c *client.Client, a *store.Artifact, lastEventID, agent string, events chan<- artifactEvent) (string, error) {
	// Cancelling ctx ends the request, and with it the read below.
	resp, err := c.WatchComments(ctx, a.ID, lastEventID, agent)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	r := client.NewSSEReader(resp.Body)
	last := lastEventID
	for {
		e, err := r.Next()
		if err != nil {
			if ctx.Err() != nil || err == io.EOF {
				return last, nil
			}
			return last, err
		}
		if e.Data == "" {
			continue
		}
		ce, err := e.AsCommentEvent()
		if err != nil {
			continue
		}
		if ce.Cursor = eventCursor(ce); ce.Cursor != "" {
			last = ce.Cursor
		}
		select {
		case events <- artifactEvent{a, ce}:
		case <-ctx.Done():
			return last, nil
		}
	}
}

// eventCursor is what to resume after e with: the cursor the server sent,
// else (older servers) the event id.
func eventCursor(e *client.CommentEvent) string {
	if e.Cursor != "" {
		return e.Cursor
	}
	return e.ID
}

// commentLine turns a comment event into a line, or nil when it is to be
// left out.
func commentLine(e *client.CommentEvent, all bool) *watchLine {
	cm, _ := e.Comment()
	if cm == nil {
		return nil
	}
	l := &watchLine{ID: eventCursor(e), Comment: cm.ID, Thread: cm.ParentID, Author: byline(cm), Via: cm.Via, Version: cm.VersionID, Occurred: e.OccurredAt}
	switch e.Name {
	case "comment.created":
		l.Event, l.Body, l.Anchor = "comment", cm.Body, cm.Anchor
		if cm.ParentID != "" {
			l.Event = "reply"
		}
	case "comment.updated":
		l.Event, l.Body = "edited", cm.Body
		// The comment's via is how it was created; editedVia, how it was
		// edited (servers before it don't send it).
		var d struct {
			EditedVia string `json:"editedVia"`
		}
		if json.Unmarshal(e.Data, &d); d.EditedVia != "" {
			l.Via = d.EditedVia
		}
	case "comment.resolved":
		l.Event = "resolved"
	case "comment.reopened":
		l.Event = "reopened"
	default:
		return nil
	}
	// Who resolved or reopened is not in the event: only new and edited
	// text is filtered on its origin.
	if !all && (l.Event == "comment" || l.Event == "reply" || l.Event == "edited") && l.Via != "web" {
		return nil
	}
	return l
}

type watchPrinter struct {
	mu     sync.Mutex // headers and events are printed from different goroutines
	json   bool
	w      io.Writer
	every  bool // watching every artifact: lines name theirs
	events int  // event lines printed (not ready lines)
}

// printedEvent tells whether an event line (other than ready) was printed.
func (p *watchPrinter) printedEvent() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.events > 0
}

func (p *watchPrinter) print(l *watchLine) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if l.Event != "ready" {
		p.events++
	}
	if !p.every {
		// A copy: printEvents keys pending db lines by l.Artifact.
		c := *l
		c.Artifact, c.ArtifactName = "", ""
		l = &c
	}
	if p.json {
		b, _ := json.Marshal(l)
		fmt.Fprintln(p.w, string(b))
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[ev %s] ", l.ID)
	if p.every && l.Artifact != "" { // the ready line is about them all
		fmt.Fprintf(&b, "%s (%s): ", l.ArtifactName, l.Artifact)
	}
	switch l.Event {
	case "db":
		s := "s"
		if l.Writes == 1 {
			s = ""
		}
		fmt.Fprintf(&b, "db: %d write%s to version %s (cairn db query to see them)", l.Writes, s, l.Version)
	case "comment":
		fmt.Fprintf(&b, "comment %s by %s", l.Comment, l.Author)
		if a := l.Anchor; a != nil {
			if a.Path != "" {
				fmt.Fprintf(&b, " on %s", a.Path)
			}
			if a.Quote != "" {
				fmt.Fprintf(&b, " %q", oneLine(a.Quote, 80))
			}
			if a.Selector != "" {
				fmt.Fprintf(&b, " (%s)", a.Selector)
			}
		}
		fmt.Fprintf(&b, ": %s", oneLine(l.Body, 0))
	case "reply":
		fmt.Fprintf(&b, "reply %s in thread %s by %s: %s", l.Comment, l.Thread, l.Author, oneLine(l.Body, 0))
	case "edited":
		fmt.Fprintf(&b, "edited %s by %s: %s", l.Comment, l.Author, oneLine(l.Body, 0))
	case "ready":
		b.WriteString("ready: caught up, new events follow")
	default:
		fmt.Fprintf(&b, "%s %s", l.Event, l.Comment)
	}
	// For resolved/reopened, Via is the comment's origin, not the actor's.
	if l.Via != "" && l.Via != "web" && l.Event != "resolved" && l.Event != "reopened" {
		fmt.Fprintf(&b, " [via %s]", l.Via)
	}
	fmt.Fprintln(p.w, b.String())
}

// note prints a line that is not an event.
func (p *watchPrinter) note(msg string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.json {
		b, _ := json.Marshal(map[string]any{"event": "note", "message": msg})
		fmt.Fprintln(p.w, string(b))
		return
	}
	fmt.Fprintln(p.w, msg)
}

// header describes the artifact once, so the agent knows where its source
// is and what its database holds.
func (p *watchPrinter) header(c *client.Client, a *store.Artifact) {
	vid, _ := resolveVersionID(c, a.ID, "")
	dirs := pushedDirs(c.Host, a.ID)
	var tables []string
	if vid != "" {
		if ts, err := c.DBTables(a.ID, vid); err == nil {
			for _, t := range ts {
				tables = append(tables, fmt.Sprintf("%s(%d rows)", t.Name, t.Rows))
			}
		}
	}
	viewer := c.Host + "/shared/" + a.ID
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.json {
		b, _ := json.Marshal(map[string]any{"event": "watching", "artifact": a.ID, "name": a.Name, "version": vid, "viewer": viewer, "dirs": dirs, "tables": tables})
		fmt.Fprintln(p.w, string(b))
		return
	}
	src := "none on this machine (cairn pull " + a.ID + " <dir> to get it)"
	if len(dirs) > 0 {
		src = strings.Join(dirs, ", ")
	}
	db := "empty"
	if len(tables) > 0 {
		db = strings.Join(tables, ", ")
	}
	fmt.Fprintf(p.w, "watching %s (%s), latest version %s, viewer %s; source: %s; db: %s\n", a.Name, a.ID, vid, viewer, src, db)
}

// pushedDirs are the local directories last pushed to artifactID on host.
func pushedDirs(host, artifactID string) []string {
	var dirs []string
	for k, id := range loadConfig().Pushed {
		if dir, ok := strings.CutPrefix(k, host+" "); ok && id == artifactID {
			if _, err := os.Stat(dir); err == nil {
				dirs = append(dirs, dir)
			}
		}
	}
	sort.Strings(dirs)
	return dirs
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if max > 0 && len([]rune(s)) > max {
		s = string([]rune(s)[:max]) + "…"
	}
	return s
}

const pullUsage = `usage: cairn pull <artifact> [dir] [--version <vid>] [--force]

Downloads the files published in a version (default: the latest) into dir
(default: ./<artifact name>), and remembers that dir comes from this
artifact, so that a later 'cairn push <dir>' publishes back to it. Refuses
a non-empty dir unless --force (files there are then overwritten, others
kept).
`

func runPull(args []string) error {
	fs := flag.NewFlagSet("pull", flag.ExitOnError)
	version := fs.String("version", "", "version id (default: latest)")
	force := fs.Bool("force", false, "write into a non-empty directory")
	fs.Usage = func() { fmt.Fprint(fs.Output(), pullUsage) }
	pos, err := positionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 1 || len(pos) > 2 {
		return errors.New(pullUsage)
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	a, err := c.ResolveArtifact(pos[0])
	if err != nil {
		return err
	}
	vid, err := resolveVersionID(c, a.ID, *version)
	if err != nil {
		return err
	}
	dir := safeDirName(a.Name)
	if len(pos) == 2 {
		dir = pos[1]
	}
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 && !*force {
		return fmt.Errorf("%s is not empty (--force to write into it)", dir)
	}
	files, err := c.SourceFiles(a.ID, vid)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Files are written through root: with --force, a symlink already in
	// dir (assets -> /elsewhere) must not take a write outside of it.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, f := range files {
		if !validRelPath(f.Path) {
			return fmt.Errorf("refusing file path %q", f.Path)
		}
		if err := pullFile(c, a.ID, vid, f.Path, root); err != nil {
			return err
		}
	}
	rememberPush(c.Host, dir, a.ID)
	abs, _ := filepath.Abs(dir)
	fmt.Printf("pulled %d files of %s version %s into %s\n", len(files), a.Name, vid, abs)
	return nil
}

func pullFile(c *client.Client, aid, vid, name string, root *os.Root) error {
	body, err := c.DownloadPage(aid, vid, name)
	if err != nil {
		return err
	}
	defer body.Close()
	return writeInRoot(root, name, body)
}

// writeInRoot writes the file at slash path name under root, creating its
// directories, and refuses to follow a symlink out of root.
func writeInRoot(root *os.Root, name string, r io.Reader) error {
	name = filepath.FromSlash(name)
	if d := filepath.Dir(name); d != "." {
		if err := root.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	f, err := root.Create(name)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// validRelPath accepts slash paths that stay inside the target directory.
func validRelPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return false
	}
	for _, s := range strings.Split(p, "/") {
		if s == "" || s == "." || s == ".." {
			return false
		}
	}
	return true
}

func safeDirName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == 0 {
			return '-'
		}
		return r
	}, strings.TrimSpace(name))
	if name == "" || name == "." || name == ".." {
		return "artifact"
	}
	return name
}
