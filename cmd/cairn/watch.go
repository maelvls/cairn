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
	"strings"
	"time"

	"github.com/aloisdeniel/cairn/internal/client"
	"github.com/aloisdeniel/cairn/internal/store"
)

const watchUsage = `usage: cairn watch <artifact> [--all] [--as Claude] [--debounce 3s] [--json] [--last-event-id <id>]

Prints what people do on an artifact, one short line per event, for an agent
to react to (e.g. Claude Code's Monitor tool):

  [ev 12] comment 94bf… by Ann on index.html "Results" (main > h2): make it darker
  [ev 13] reply 1c2d… in thread 94bf… by Ann: and bigger
  [ev 14] resolved 94bf…
  [ev 15] db: 3 writes to version 884a… (cairn db query to see them)

Only comments written in the browser are printed: those posted with the CLI
or over MCP (the agent's own replies) are left out, unless --all. Writes to
the shared database carry no detail; the ones landing within --debounce of
each other are merged into one line. The first line describes the artifact:
its viewer URL, the local directories it was pushed from (or none: see
cairn pull) and its tables. Each line starts with the event id: pass the
last one as --last-event-id when restarting, to miss nothing in between.

While it runs, the artifact's viewer shows that --as (default: Claude)
watches, pulsing while something done in the browser waits for an answer:
until a comment or database write made with the CLI or over MCP, or for 10
minutes at most.

Runs until interrupted; reconnects by itself.
`

// watchLine is one event as --json prints it.
type watchLine struct {
	Event    string               `json:"event"` // comment, reply, resolved, reopened, edited, db
	ID       string               `json:"id"`    // event id, for --last-event-id
	Comment  string               `json:"comment,omitempty"`
	Thread   string               `json:"thread,omitempty"`
	Author   string               `json:"author,omitempty"`
	Via      string               `json:"via,omitempty"`
	Body     string               `json:"body,omitempty"`
	Anchor   *store.CommentAnchor `json:"anchor,omitempty"`
	Version  string               `json:"version,omitempty"`
	Writes   int                  `json:"writes,omitempty"`
	Occurred string               `json:"occurredAt,omitempty"`
}

func runWatch(args []string) error {
	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	all := fs.Bool("all", false, "also print comments posted with the CLI or over MCP")
	as := fs.String("as", "Claude", "the name the viewer shows as watching")
	debounce := fs.Duration("debounce", 3*time.Second, "merge database writes landing within this window into one line")
	jsonOut := fs.Bool("json", false, "one JSON object per line")
	lastID := fs.String("last-event-id", "", "resume after this event id")
	fs.Usage = func() { fmt.Fprint(fs.Output(), watchUsage) }
	pos, err := positionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New(watchUsage)
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	a, err := c.ResolveArtifact(pos[0])
	if err != nil {
		return err
	}
	out := &watchPrinter{json: *jsonOut, w: os.Stdout}
	out.header(c, a)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	events := make(chan *client.CommentEvent)
	go func() {
		backoff := time.Second
		cur := *lastID
		for ctx.Err() == nil {
			n, err := pumpEvents(ctx, c, a.ID, cur, *as, events)
			if n != "" {
				cur = n
			}
			if err == nil || ctx.Err() != nil {
				backoff = time.Second
				continue
			}
			fmt.Fprintf(os.Stderr, "watch: %v (retry in %s)\n", err, backoff)
			select {
			case <-ctx.Done():
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 30*time.Second)
		}
	}()

	// Database writes are batched: the first one starts the window, the line
	// is printed when it closes.
	var pending *watchLine
	var flush <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			if pending != nil {
				out.print(pending)
			}
			return nil
		case <-flush:
			out.print(pending)
			pending, flush = nil, nil
		case e := <-events:
			if e.Name == "db.write" {
				var d struct {
					VersionID string `json:"versionId"`
				}
				json.Unmarshal(e.Data, &d)
				if pending != nil && pending.Version != d.VersionID {
					out.print(pending)
					pending = nil
				}
				if pending == nil {
					pending = &watchLine{Event: "db", Version: d.VersionID, Occurred: e.OccurredAt}
					flush = time.After(*debounce)
				}
				pending.Writes++
				pending.ID = e.ID
				continue
			}
			if l := commentLine(e, *all); l != nil {
				out.print(l)
			}
		}
	}
}

// pumpEvents forwards the events of one SSE connection, returning the last
// event id seen.
func pumpEvents(ctx context.Context, c *client.Client, artifactID, lastEventID, agent string, events chan<- *client.CommentEvent) (string, error) {
	resp, err := c.WatchComments(artifactID, lastEventID, agent)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	go func() {
		<-ctx.Done()
		resp.Body.Close()
	}()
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
		if ce.ID != "" {
			last = ce.ID
		}
		select {
		case events <- ce:
		case <-ctx.Done():
			return last, nil
		}
	}
}

// commentLine turns a comment event into a line, or nil when it is to be
// left out.
func commentLine(e *client.CommentEvent, all bool) *watchLine {
	cm, _ := e.Comment()
	if cm == nil {
		return nil
	}
	l := &watchLine{ID: e.ID, Comment: cm.ID, Thread: cm.ParentID, Author: cm.Author, Via: cm.Via, Version: cm.VersionID, Occurred: e.OccurredAt}
	switch e.Name {
	case "comment.created":
		l.Event, l.Body, l.Anchor = "comment", cm.Body, cm.Anchor
		if cm.ParentID != "" {
			l.Event = "reply"
		}
	case "comment.updated":
		l.Event, l.Body = "edited", cm.Body
	case "comment.resolved":
		l.Event = "resolved"
	case "comment.reopened":
		l.Event = "reopened"
	default:
		return nil
	}
	// Who resolved or reopened is not in the event: only new and edited
	// text is filtered on its origin.
	if !all && (l.Event == "comment" || l.Event == "reply" || l.Event == "edited") && cm.Via != "web" {
		return nil
	}
	return l
}

type watchPrinter struct {
	json bool
	w    io.Writer
}

func (p *watchPrinter) print(l *watchLine) {
	if p.json {
		b, _ := json.Marshal(l)
		fmt.Fprintln(p.w, string(b))
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[ev %s] ", l.ID)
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
	default:
		fmt.Fprintf(&b, "%s %s", l.Event, l.Comment)
	}
	// For resolved/reopened, Via is the comment's origin, not the actor's.
	if l.Via != "" && l.Via != "web" && l.Event != "resolved" && l.Event != "reopened" {
		fmt.Fprintf(&b, " [via %s]", l.Via)
	}
	fmt.Fprintln(p.w, b.String())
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
	for _, f := range files {
		if !validRelPath(f.Path) {
			return fmt.Errorf("refusing file path %q", f.Path)
		}
		if err := pullFile(c, a.ID, vid, f.Path, filepath.Join(dir, filepath.FromSlash(f.Path))); err != nil {
			return err
		}
	}
	rememberPush(c.Host, dir, a.ID)
	abs, _ := filepath.Abs(dir)
	fmt.Printf("pulled %d files of %s version %s into %s\n", len(files), a.Name, vid, abs)
	return nil
}

func pullFile(c *client.Client, aid, vid, name, dest string) error {
	body, err := c.DownloadPage(aid, vid, name)
	if err != nil {
		return err
	}
	defer body.Close()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, body); err != nil {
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
