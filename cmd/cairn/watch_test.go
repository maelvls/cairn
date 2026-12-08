package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aloisdeniel/cairn/internal/client"
	"github.com/aloisdeniel/cairn/internal/store"
)

func commentEvent(t *testing.T, name string, c store.Comment) *client.CommentEvent {
	t.Helper()
	b, _ := json.Marshal(c)
	return &client.CommentEvent{ID: "7", Name: name, Data: b}
}

func TestCommentLineKeepsBrowserCommentsOnly(t *testing.T) {
	web := store.Comment{ID: "c1", Author: "Ann", Via: "web", Body: "make it\ndarker", Anchor: &store.CommentAnchor{Quote: "Results", Selector: "main > h2", Path: "index.html"}}
	api := store.Comment{ID: "c2", ParentID: "c1", Author: "Ann", Via: "api", Body: "Done"}

	l := commentLine(commentEvent(t, "comment.created", web), false)
	if l == nil || l.Event != "comment" {
		t.Fatalf("web comment: %+v", l)
	}
	var out bytes.Buffer
	(&watchPrinter{w: &out}).print(l)
	want := `[ev 7] comment c1 by Ann on index.html "Results" (main > h2): make it darker`
	if got := strings.TrimSpace(out.String()); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}

	if l := commentLine(commentEvent(t, "comment.created", api), false); l != nil {
		t.Fatalf("agent reply printed: %+v", l)
	}
	if l := commentLine(commentEvent(t, "comment.created", api), true); l == nil || l.Event != "reply" || l.Thread != "c1" {
		t.Fatalf("--all reply: %+v", l)
	}
	// Resolving carries no actor: always printed.
	if l := commentLine(commentEvent(t, "comment.resolved", api), false); l == nil || l.Event != "resolved" {
		t.Fatalf("resolved: %+v", l)
	}
}

func TestCommentLineFiltersEditsOnTheEditor(t *testing.T) {
	edit := func(createdVia, editedVia string) *client.CommentEvent {
		b, _ := json.Marshal(map[string]string{"id": "c1", "author": "Ann", "via": createdVia, "editedVia": editedVia, "body": "darker"})
		return &client.CommentEvent{ID: "7", Cursor: "ab12.7", Name: "comment.updated", Data: b}
	}
	if l := commentLine(edit("api", "web"), false); l == nil || l.Event != "edited" || l.Via != "web" || l.ID != "ab12.7" {
		t.Fatalf("browser edit of a CLI comment: %+v", l)
	}
	if l := commentLine(edit("web", "api"), false); l != nil {
		t.Fatalf("CLI edit of a browser comment printed: %+v", l)
	}
	// Older servers say nothing of the editor: the comment's origin.
	if l := commentLine(edit("web", ""), false); l == nil || l.Via != "web" {
		t.Fatalf("edit without editedVia: %+v", l)
	}
}

// A comment arriving while database writes wait for the end of their
// debounce window prints them first: printed ids only go up.
func TestWatchPrintsInEventOrder(t *testing.T) {
	var out bytes.Buffer
	p := &watchPrinter{w: &out}
	events := make(chan artifactEvent)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { printEvents(ctx, p, events, time.Hour, false, false, []string{"a1"}); close(done) }()
	a := &store.Artifact{ID: "a1", Name: "guestbook"}
	db := func(cursor string) artifactEvent {
		return artifactEvent{a, &client.CommentEvent{Cursor: cursor, Name: "db.write", Data: json.RawMessage(`{"versionId":"v1"}`)}}
	}
	ready := func(cursor string) artifactEvent {
		return artifactEvent{a, &client.CommentEvent{Cursor: cursor, Name: "ready", Data: json.RawMessage(`{}`)}}
	}
	events <- db("e.9") // replayed
	events <- ready("e.10")
	events <- db("e.11")
	events <- db("e.12")
	c := commentEvent(t, "comment.created", store.Comment{ID: "c1", Author: "Ann", Via: "web", Body: "hi"})
	c.Cursor = "e.13"
	events <- artifactEvent{a, c}
	events <- ready("e.13") // a reconnection: not printed
	events <- db("e.14")
	cancel()
	<-done
	want := "[ev e.9] db: 1 write to version v1 (cairn db query to see them)\n" +
		"[ev e.10] ready: caught up, new events follow\n" +
		"[ev e.12] db: 2 writes to version v1 (cairn db query to see them)\n" +
		"[ev e.13] comment c1 by Ann: hi\n" +
		"[ev e.14] db: 1 write to version v1 (cairn db query to see them)\n"
	if got := out.String(); got != want {
		t.Fatalf("got\n%swant\n%s", got, want)
	}
}

// everyEvents builds events of the artifacts a test watches.
func everyEvents() (db, ready func(*store.Artifact, string) artifactEvent, stopped func(*store.Artifact) artifactEvent) {
	db = func(a *store.Artifact, cursor string) artifactEvent {
		return artifactEvent{a, &client.CommentEvent{Cursor: cursor, Name: "db.write", Data: json.RawMessage(`{"versionId":"v1"}`)}}
	}
	ready = func(a *store.Artifact, cursor string) artifactEvent {
		return artifactEvent{a, &client.CommentEvent{Cursor: cursor, Name: "ready", Data: json.RawMessage(`{}`)}}
	}
	stopped = func(a *store.Artifact) artifactEvent {
		return artifactEvent{&store.Artifact{ID: a.ID}, &client.CommentEvent{Name: streamStopped}}
	}
	return
}

// runPrintEvents runs printEvents on the events send sends, until it
// returns, and gives what it printed.
func runPrintEvents(t *testing.T, debounce time.Duration, initial []string, send func(chan<- artifactEvent)) string {
	t.Helper()
	var out bytes.Buffer
	events := make(chan artifactEvent)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		printEvents(ctx, &watchPrinter{w: &out, every: true}, events, debounce, false, false, initial)
		close(done)
	}()
	send(events)
	cancel()
	<-done
	return out.String()
}

var (
	wa1 = &store.Artifact{ID: "a1", Name: "guestbook"}
	wa2 = &store.Artifact{ID: "a2", Name: "poll"}
	wa3 = &store.Artifact{ID: "a3", Name: "new"}
)

// Watching every artifact, the ready line waits for the stream of each
// artifact listed at the start, carries the lowest of the cursors they got
// last, and a comment prints the db lines pending on any artifact first.
func TestWatchEveryPrintsInEventOrder(t *testing.T) {
	db, ready, _ := everyEvents()
	got := runPrintEvents(t, time.Hour, []string{"a1", "a2"}, func(events chan<- artifactEvent) {
		events <- ready(wa1, "e.5") // a2 is not caught up yet
		events <- db(wa1, "e.9")    // a1 is past its ready cursor now
		events <- db(wa2, "e.6")
		events <- ready(wa2, "e.8")
		events <- ready(wa3, "e.20") // found later: not printed
		events <- db(wa1, "e.21")
		c := commentEvent(t, "comment.created", store.Comment{ID: "c1", Author: "Ann", Via: "web", Body: "hi"})
		c.Cursor = "e.22"
		events <- artifactEvent{wa2, c}
	})
	want := "[ev e.6] poll (a2): db: 1 write to version v1 (cairn db query to see them)\n" +
		"[ev e.9] guestbook (a1): db: 1 write to version v1 (cairn db query to see them)\n" +
		"[ev e.8] ready: caught up, new events follow\n" +
		"[ev e.21] guestbook (a1): db: 1 write to version v1 (cairn db query to see them)\n" +
		"[ev e.22] poll (a2): comment c1 by Ann: hi\n"
	if got != want {
		t.Fatalf("got\n%swant\n%s", got, want)
	}
}

// An initial artifact whose stream is stopped (deleted before it caught up)
// is no longer waited for; with none left, there is no ready line.
func TestWatchEveryReadyWithoutStoppedStreams(t *testing.T) {
	db, ready, stopped := everyEvents()
	got := runPrintEvents(t, time.Hour, []string{"a1", "a2"}, func(events chan<- artifactEvent) {
		events <- ready(wa1, "e.4")
		events <- stopped(wa2)
	})
	if want := "[ev e.4] ready: caught up, new events follow\n"; got != want {
		t.Fatalf("got\n%swant\n%s", got, want)
	}

	got = runPrintEvents(t, time.Hour, []string{"a1"}, func(events chan<- artifactEvent) {
		events <- stopped(wa1)
		events <- db(wa3, "e.7")
	})
	if want := "[ev e.7] new (a3): db: 1 write to version v1 (cairn db query to see them)\n"; got != want {
		t.Fatalf("got\n%swant\n%s", got, want)
	}
}

// A db line closing (here on a version change) first prints the other
// artifacts' pending lines that come before it.
func TestWatchEveryDBLinesInEventOrder(t *testing.T) {
	db, _, _ := everyEvents()
	got := runPrintEvents(t, time.Hour, nil, func(events chan<- artifactEvent) {
		events <- db(wa1, "e.5")
		events <- db(wa2, "e.6")
		events <- db(wa3, "e.8")
		events <- artifactEvent{wa2, &client.CommentEvent{Cursor: "e.9", Name: "db.write", Data: json.RawMessage(`{"versionId":"v2"}`)}}
	})
	want := "[ev e.5] guestbook (a1): db: 1 write to version v1 (cairn db query to see them)\n" +
		"[ev e.6] poll (a2): db: 1 write to version v1 (cairn db query to see them)\n" +
		"[ev e.8] new (a3): db: 1 write to version v1 (cairn db query to see them)\n" +
		"[ev e.9] poll (a2): db: 1 write to version v2 (cairn db query to see them)\n"
	if got != want {
		t.Fatalf("got\n%swant\n%s", got, want)
	}
}

// Relisting starts the streams of new artifacts from the start of the
// server's log (they may have had comments before they were found), and
// says which streams it stopped.
func TestWatchEveryRelist(t *testing.T) {
	t.Setenv("CAIRN_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	defer func(d time.Duration) { watchRelist = d }(watchRelist)
	watchRelist = 20 * time.Millisecond

	type conn struct{ artifact, lastID string }
	conns := make(chan conn, 16)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/artifacts", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]*store.Artifact{wa2, wa3}) // a1 deleted, a3 new
	})
	mux.HandleFunc("GET /api/artifacts/{id}/versions", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("[]"))
	})
	mux.HandleFunc("GET /api/artifacts/{id}/comments/stream", func(w http.ResponseWriter, r *http.Request) {
		conns <- conn{r.PathValue("id"), r.Header.Get("Last-Event-ID")}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(": watching\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &client.Client{Host: srv.URL, HTTP: srv.Client()}
	events := make(chan artifactEvent)
	started := make(chan struct{})
	go watchEvery(ctx, c, []*store.Artifact{wa1, wa2}, &watchPrinter{w: io.Discard, every: true}, "", "Claude", events, started)
	<-started

	select {
	case e := <-events:
		if e.Name != streamStopped || e.artifact.ID != "a1" {
			t.Fatalf("event %s for %s, want a1's stream stopped", e.Name, e.artifact.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a1's stream was not reported stopped")
	}
	// a1's stream may be stopped before it connects: wait for a2 and a3.
	got := map[string]string{}
	for {
		_, ok2 := got["a2"]
		_, ok3 := got["a3"]
		if ok2 && ok3 {
			break
		}
		select {
		case cn := <-conns:
			got[cn.artifact] = cn.lastID
		case <-time.After(5 * time.Second):
			t.Fatalf("streams opened: %v", got)
		}
	}
	if got["a1"] != "" || got["a2"] != "" || got["a3"] != "0" {
		t.Fatalf("Last-Event-ID by artifact: %v, want none for a1 and a2, 0 for a3", got)
	}
}

func TestWriteInRootStaysInside(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "assets")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "victim.js"), filepath.Join(dir, "app.js")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, name := range []string{"assets/app.js", "app.js"} {
		if err := writeInRoot(root, name, strings.NewReader("x")); err == nil {
			t.Errorf("%s: written through a symlink out of the directory", name)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("files written outside: %v", entries)
	}
	if err := writeInRoot(root, "js/deep/app.js", strings.NewReader("ok")); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "js", "deep", "app.js")); err != nil || string(b) != "ok" {
		t.Fatalf("nested file: %q %v", b, err)
	}
}

func TestValidRelPath(t *testing.T) {
	for p, ok := range map[string]bool{"index.html": true, "a/b.js": true, "../x": false, "/etc/passwd": false, "a//b": false, "a/./b": false, `a\b`: false, "": false} {
		if validRelPath(p) != ok {
			t.Errorf("validRelPath(%q) = %v", p, !ok)
		}
	}
}

func TestWatchEveryLinesNameTheirArtifact(t *testing.T) {
	web := store.Comment{ID: "c1", Author: "Ann", Via: "web", Body: "darker"}
	l := commentLine(commentEvent(t, "comment.created", web), false)
	l.Artifact, l.ArtifactName = "a1", "guestbook"

	var out bytes.Buffer
	(&watchPrinter{w: &out, every: true}).print(l)
	want := `[ev 7] guestbook (a1): comment c1 by Ann: darker`
	if got := strings.TrimSpace(out.String()); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}

	out.Reset()
	(&watchPrinter{w: &out, json: true, every: true}).print(&watchLine{Event: "db", ID: "8", Artifact: "a1", ArtifactName: "guestbook", Writes: 2, Version: "v1"})
	var got watchLine
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Artifact != "a1" || got.ArtifactName != "guestbook" {
		t.Fatalf("json: %s (%v)", out.String(), err)
	}

	// A single artifact keeps the old format.
	out.Reset()
	l.Artifact, l.ArtifactName = "a1", "guestbook"
	(&watchPrinter{w: &out}).print(l)
	if got := strings.TrimSpace(out.String()); got != `[ev 7] comment c1 by Ann: darker` {
		t.Fatalf("single artifact: %s", got)
	}
}

// A db line flushed by the debounce timer must leave the window, so the
// next write opens a new one, also with a single artifact (whose lines
// print without the artifact).
func TestWatchDBWindowsFlushOneAfterAnother(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan artifactEvent)
	var out bytes.Buffer
	done := make(chan error)
	go func() {
		done <- printEvents(ctx, &watchPrinter{w: &out}, events, 20*time.Millisecond, false, false, []string{"a1"})
	}()
	a := &store.Artifact{ID: "a1", Name: "guestbook"}
	write := func(id string) {
		events <- artifactEvent{a, &client.CommentEvent{ID: id, Name: "db.write", Data: json.RawMessage(`{"versionId":"v1"}`)}}
	}
	write("1")
	time.Sleep(100 * time.Millisecond)
	write("2")
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	want := "[ev 1] db: 1 write to version v1 (cairn db query to see them)\n[ev 2] db: 1 write to version v1 (cairn db query to see them)\n"
	if got := out.String(); got != want {
		t.Fatalf("got\n%swant\n%s", got, want)
	}
}

// With once, printEvents returns after the first event line: the ready line
// and comments left out do not count, and the database lines pending on
// other artifacts are printed before it returns.
func TestWatchOnceStopsAfterFirstEvent(t *testing.T) {
	db, ready, _ := everyEvents()
	var out bytes.Buffer
	events := make(chan artifactEvent)
	done := make(chan error, 1)
	go func() {
		done <- printEvents(context.Background(), &watchPrinter{w: &out, every: true}, events, time.Hour, false, true, []string{"a1"})
	}()
	events <- ready(wa1, "e.4")
	api := commentEvent(t, "comment.created", store.Comment{ID: "c0", Author: "Claude", Via: "api", Body: "done"})
	api.Cursor = "e.5"
	events <- artifactEvent{wa1, api} // the agent's own reply: left out
	events <- db(wa2, "e.6")          // waits for its debounce window
	c := commentEvent(t, "comment.created", store.Comment{ID: "c1", Author: "Ann", Via: "web", Body: "hi"})
	c.Cursor = "e.7"
	events <- artifactEvent{wa1, c}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("printEvents did not return after the first event")
	}
	want := "[ev e.4] ready: caught up, new events follow\n" +
		"[ev e.6] poll (a2): db: 1 write to version v1 (cairn db query to see them)\n" +
		"[ev e.7] guestbook (a1): comment c1 by Ann: hi\n"
	if got := out.String(); got != want {
		t.Fatalf("got\n%swant\n%s", got, want)
	}

	// A lone db write returns once its window closes.
	out.Reset()
	events = make(chan artifactEvent)
	go func() {
		done <- printEvents(context.Background(), &watchPrinter{w: &out}, events, 20*time.Millisecond, false, true, []string{"a1"})
	}()
	events <- db(wa1, "e.8")
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("printEvents did not return after the db line")
	}
	if want := "[ev e.8] db: 1 write to version v1 (cairn db query to see them)\n"; out.String() != want {
		t.Fatalf("got\n%swant\n%s", out.String(), want)
	}
}
