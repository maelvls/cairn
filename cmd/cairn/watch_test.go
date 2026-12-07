package main

import (
	"bytes"
	"context"
	"encoding/json"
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
	events := make(chan *client.CommentEvent)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.events(ctx, events, false, time.Hour); close(done) }()
	db := func(cursor string) *client.CommentEvent {
		return &client.CommentEvent{Cursor: cursor, Name: "db.write", Data: json.RawMessage(`{"versionId":"v1"}`)}
	}
	ready := func(cursor string) *client.CommentEvent {
		return &client.CommentEvent{Cursor: cursor, Name: "ready", Data: json.RawMessage(`{}`)}
	}
	events <- db("e.9") // replayed
	events <- ready("e.10")
	events <- db("e.11")
	events <- db("e.12")
	c := commentEvent(t, "comment.created", store.Comment{ID: "c1", Author: "Ann", Via: "web", Body: "hi"})
	c.Cursor = "e.13"
	events <- c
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
