package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"
)

// ev is a bus event about comment id (a reply when parent is set), or a
// database write when name is db.write. The comment's own via is "api", as
// if the agent had created it: presence goes by who acts, given to observe.
func ev(name, id, parent string) Event {
	data, _ := json.Marshal(map[string]string{"id": id, "parentId": parent, "via": "api"})
	return Event{Name: name, ArtifactID: "a1", Data: data}
}

func TestPresence_Lifecycle(t *testing.T) {
	p := newPresence()
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	threads := func() []string { t.Helper(); return p.state("a1").Threads }

	leave := p.join("a1", "Claude")

	// Edits go by who edits, not by who wrote the comment.
	p.observe(ev("comment.updated", "t1", ""), "web")
	if got := threads(); !slices.Equal(got, []string{"t1"}) {
		t.Fatalf("after a browser edit: %v", got)
	}
	p.observe(ev("comment.updated", "r1", "t1"), "mcp") // the agent edits its reply
	if got := threads(); got != nil {
		t.Fatalf("after the agent's edit of its reply: %v", got)
	}

	// A deleted thread waits for nobody.
	p.observe(ev("comment.created", "t2", ""), "web")
	p.forget("a1", "t2")
	if got := threads(); got != nil {
		t.Fatalf("after deleting t2: %v", got)
	}

	// A wait past the timeout that nobody read is over: a new browser event
	// starts a new one.
	p.observe(ev("comment.created", "t3", ""), "web")
	now = now.Add(thinkingTimeout)
	p.observe(ev("comment.created", "r3", "t3"), "web")
	if st := p.state("a1"); st.State != "thinking" || !st.Since.Equal(now) {
		t.Fatalf("after a new browser reply past the timeout: %+v, want since %s", st, now)
	}

	// A watcher re-armed within the grace period keeps the waits...
	leave()
	now = now.Add(presenceGrace - time.Second)
	leave = p.join("a1", "Claude")
	if got := threads(); !slices.Equal(got, []string{"t3"}) {
		t.Fatalf("after a quick reconnect: %v", got)
	}
	// ...a new session past it starts afresh.
	leave()
	now = now.Add(presenceGrace)
	p.join("a1", "Other")
	if st := p.state("a1"); st.State != "watching" || st.Agent != "Other" || st.Threads != nil {
		t.Fatalf("new session: %+v", st)
	}
}

func TestPresence_States(t *testing.T) {
	p := newPresence()
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	want := func(state string, threads []string, page bool) {
		t.Helper()
		st := p.state("a1")
		if st.State != state || !slices.Equal(st.Threads, threads) || st.Page != page {
			t.Fatalf("state = %+v, want %s threads=%v page=%v", st, state, threads, page)
		}
	}

	// Nobody watching: browser activity changes nothing.
	p.observe(ev("comment.created", "t1", ""), "web")
	want("offline", nil, false)

	leave := p.join("a1", "Claude")
	want("watching", nil, false)
	if got := p.state("a1").Agent; got != "Claude" {
		t.Fatalf("agent = %q", got)
	}

	// Two threads wait, each on its own, oldest first.
	p.observe(ev("comment.created", "t1", ""), "web")
	since := p.state("a1").Since
	now = now.Add(time.Minute)
	p.observe(ev("comment.created", "t2", ""), "web")
	p.observe(ev("comment.created", "r1", "t1"), "web") // a follow-up keeps t1's start
	want("thinking", []string{"t1", "t2"}, false)
	if got := p.state("a1").Since; !got.Equal(since) {
		t.Fatalf("since moved from %s to %s", since, got)
	}
	p.observe(ev("comment.created", "a1r", "t2"), "api") // the agent answers t2
	want("thinking", []string{"t1"}, false)
	p.observe(ev("comment.created", "top", ""), "api") // a new agent thread answers nothing
	want("thinking", []string{"t1"}, false)
	p.observe(ev("comment.resolved", "t1", ""), "web") // resolved, whoever did it
	want("watching", nil, false)

	// Database writes: from the page, then the agent's answer.
	p.observe(ev("db.write", "", ""), "web")
	want("thinking", nil, true)
	p.observe(ev("db.write", "", ""), "mcp")
	want("watching", nil, false)

	// Reopening counts only when done in the browser.
	p.observe(ev("comment.reopened", "t1", ""), "api")
	want("watching", nil, false)
	p.observe(ev("comment.reopened", "t1", ""), "web")
	want("thinking", []string{"t1"}, false)

	// Thinking never sticks.
	now = now.Add(thinkingTimeout)
	want("watching", nil, false)

	// A re-armed watcher reconnects within the grace period; past it, gone.
	leave()
	leave() // idempotent
	want("watching", nil, false)
	now = now.Add(presenceGrace)
	want("offline", nil, false)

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
	browser := func(method, path string, body any, wantStatus int) (out struct{ ID string }) {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, ts.URL+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: tokenCookie, Value: admin.token})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != wantStatus {
			t.Fatalf("browser %s %s: %d, want %d", method, path, resp.StatusCode, wantStatus)
		}
		json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	c := browser("POST", "/api/artifacts/"+aid+"/comments", map[string]string{"body": "make it darker"}, http.StatusCreated)
	if p := state(); p.State != "thinking" || p.Since.IsZero() || !slices.Equal(p.Threads, []string{c.ID}) {
		t.Fatalf("after a browser comment %s: %+v", c.ID, p)
	}

	// The agent's reply, with the CLI.
	admin.mustDo("POST", "/api/artifacts/"+aid+"/comments", map[string]any{"body": "done", "parentId": c.ID}, nil, http.StatusCreated)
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
	browser("POST", q, map[string]string{"sql": "INSERT INTO asks (q) VALUES ('why?')"}, http.StatusOK)
	if p := state(); p.State != "thinking" {
		t.Fatalf("after the page's write: %+v", p)
	}
	admin.mustDo("POST", q, map[string]string{"sql": "UPDATE asks SET a = 'because'"}, nil, http.StatusOK)
	if p := state(); p.State != "watching" {
		t.Fatalf("after the agent's answer: %+v", p)
	}

	// Reopening and editing count by who does it, whoever wrote the
	// comment: the browser reopening a thread the agent started waits, the
	// agent editing a comment written in the browser does not.
	var agentThread struct{ ID string }
	admin.mustDo("POST", "/api/artifacts/"+aid+"/comments", map[string]any{"body": "I changed the colours"}, &agentThread, http.StatusCreated)
	admin.mustDo("PATCH", "/api/artifacts/"+aid+"/comments/"+agentThread.ID, map[string]any{"resolved": true}, nil, http.StatusOK)
	browser("PATCH", "/api/artifacts/"+aid+"/comments/"+agentThread.ID, map[string]any{"resolved": false}, http.StatusOK)
	if p := state(); !slices.Equal(p.Threads, []string{agentThread.ID}) {
		t.Fatalf("after the browser reopened the agent's thread: %+v", p)
	}
	admin.mustDo("PATCH", "/api/artifacts/"+aid+"/comments/"+agentThread.ID, map[string]any{"resolved": true}, nil, http.StatusOK)
	webThread := browser("POST", "/api/artifacts/"+aid+"/comments", map[string]string{"body": "typo"}, http.StatusCreated)
	var reply struct{ ID string }
	admin.mustDo("POST", "/api/artifacts/"+aid+"/comments", map[string]any{"body": "noted", "parentId": webThread.ID}, &reply, http.StatusCreated)
	admin.mustDo("PATCH", "/api/artifacts/"+aid+"/comments/"+webThread.ID, map[string]any{"body": "typo fixed"}, nil, http.StatusOK)
	if p := state(); p.State != "watching" {
		t.Fatalf("after the agent edited a browser comment: %+v", p)
	}

	// Deleting a waiting thread stops the wait; deleting a reply does not.
	browser("POST", "/api/artifacts/"+aid+"/comments", map[string]any{"body": "and?", "parentId": webThread.ID}, http.StatusCreated)
	admin.mustDo("DELETE", "/api/artifacts/"+aid+"/comments/"+reply.ID, nil, nil, http.StatusOK)
	if p := state(); !slices.Equal(p.Threads, []string{webThread.ID}) {
		t.Fatalf("after deleting a reply: %+v", p)
	}
	admin.mustDo("DELETE", "/api/artifacts/"+aid+"/comments/"+webThread.ID, nil, nil, http.StatusOK)
	if p := state(); p.State != "watching" || p.Threads != nil {
		t.Fatalf("after deleting the waiting thread: %+v", p)
	}
}
