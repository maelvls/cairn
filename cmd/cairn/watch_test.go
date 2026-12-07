package main

import (
	"bytes"
	"context"
	"encoding/json"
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
	go func() { done <- printEvents(ctx, &watchPrinter{w: &out}, events, 20*time.Millisecond, false) }()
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
