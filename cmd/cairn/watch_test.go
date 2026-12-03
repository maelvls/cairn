package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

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
