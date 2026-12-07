package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func commentEvent(aid, name, via string) Event {
	data, _ := json.Marshal(map[string]string{"id": "c1", "via": via})
	return Event{Name: name, ArtifactID: aid, Data: data}
}

func TestPresence_States(t *testing.T) {
	p := newPresence()
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	want := func(state string) {
		t.Helper()
		if got := p.state("a1").State; got != state {
			t.Fatalf("state = %s, want %s", got, state)
		}
	}

	// Nobody watching: browser activity changes nothing.
	p.observe(commentEvent("a1", "comment.created", "web"))
	want("offline")

	leave := p.join("a1", "Claude")
	want("watching")
	if got := p.state("a1").Agent; got != "Claude" {
		t.Fatalf("agent = %q", got)
	}

	// The browser asks, the agent answers.
	p.observe(commentEvent("a1", "comment.created", "web"))
	want("thinking")
	since := p.state("a1").Since
	now = now.Add(time.Minute)
	p.observe(commentEvent("a1", "comment.created", "web"))
	if got := p.state("a1").Since; !got.Equal(since) {
		t.Fatalf("a second comment moved since from %s to %s", since, got)
	}
	p.observe(commentEvent("a1", "comment.resolved", "api")) // says nothing
	want("thinking")
	p.observe(commentEvent("a1", "comment.created", "api"))
	want("watching")

	// Database writes: from the page, then the agent's answer.
	p.observe(commentEvent("a1", "db.write", "web"))
	want("thinking")
	p.observe(commentEvent("a1", "db.write", "mcp"))
	want("watching")

	// Reopening counts only when done in the browser.
	p.observe(commentEvent("a1", "comment.reopened", "api"))
	want("watching")
	p.observe(commentEvent("a1", "comment.reopened", "web"))
	want("thinking")

	// Thinking never sticks.
	now = now.Add(thinkingTimeout)
	want("watching")

	// A re-armed watcher reconnects within the grace period; past it, gone.
	leave()
	leave() // idempotent
	want("watching")
	now = now.Add(presenceGrace)
	want("offline")

	// Other artifacts are unaffected.
	if got := p.state("a2").State; got != "offline" {
		t.Fatalf("a2 = %s", got)
	}
}

func TestPresence_HTTP(t *testing.T) {
	_, ts := testServer(t)
	admin := login(t, ts.URL, "admin@example.com", "admin-password")
	aid := createArtifact(t, admin, "demo", false)
	state := func() presenceState {
		t.Helper()
		var p presenceState
		admin.mustDo("GET", "/api/artifacts/"+aid+"/presence", nil, &p, http.StatusOK)
		return p
	}
	if p := state(); p.State != "offline" {
		t.Fatalf("before watching: %+v", p)
	}

	// A plain stream subscriber is no agent.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	open := func(query string) {
		req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/artifacts/"+aid+"/comments/stream"+query, nil)
		req.Header.Set("Authorization", "Bearer "+admin.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		time.Sleep(50 * time.Millisecond) // let the handler subscribe
	}
	open("")
	if p := state(); p.State != "offline" {
		t.Fatalf("plain subscriber: %+v", p)
	}
	open("?agent=" + "Claude%20Code")
	if p := state(); p.State != "watching" || p.Agent != "Claude Code" {
		t.Fatalf("agent watching: %+v", p)
	}

	// What the browser sends: the session cookie, no bearer token.
	browser := func(path string, body any, wantStatus int) {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", ts.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: tokenCookie, Value: admin.token})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != wantStatus {
			t.Fatalf("browser POST %s: %d, want %d", path, resp.StatusCode, wantStatus)
		}
	}
	browser("/api/artifacts/"+aid+"/comments", map[string]string{"body": "make it darker"}, http.StatusCreated)
	if p := state(); p.State != "thinking" || p.Since.IsZero() {
		t.Fatalf("after a browser comment: %+v", p)
	}

	// The agent's reply, with the CLI.
	admin.mustDo("POST", "/api/artifacts/"+aid+"/comments", map[string]any{"body": "done"}, nil, http.StatusCreated)
	if p := state(); p.State != "watching" {
		t.Fatalf("after the agent's reply: %+v", p)
	}

	// The page writes to its database, the agent writes the answer back.
	vid := pushVersion(t, admin, aid, "<p>hi</p>")
	q := "/api/artifacts/" + aid + "/versions/" + vid + "/db/query"
	admin.mustDo("POST", q, map[string]string{"sql": "CREATE TABLE asks (q TEXT, a TEXT)"}, nil, http.StatusOK)
	if p := state(); p.State != "watching" {
		t.Fatalf("after the agent's own write: %+v", p)
	}
	browser(q, map[string]string{"sql": "INSERT INTO asks (q) VALUES ('why?')"}, http.StatusOK)
	if p := state(); p.State != "thinking" {
		t.Fatalf("after the page's write: %+v", p)
	}
	admin.mustDo("POST", q, map[string]string{"sql": "UPDATE asks SET a = 'because'"}, nil, http.StatusOK)
	if p := state(); p.State != "watching" {
		t.Fatalf("after the agent's answer: %+v", p)
	}
}
