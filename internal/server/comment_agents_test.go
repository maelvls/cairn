package server

import (
	"net/http"
	"testing"

	"github.com/aloisdeniel/cairn/internal/client"
	"github.com/aloisdeniel/cairn/internal/store"
)

// An agent comments and resolves with a person's account; X-Cairn-Agent
// keeps its name on what it does, so the viewer doesn't credit the person.
func TestCommentAgents(t *testing.T) {
	_, ts := testServer(t)
	admin, aid, _ := setupArtifact(t, ts.URL, true)
	bob := newUser(t, ts.URL, admin, "bob@example.com", "Bob")
	base := "/api/artifacts/" + aid + "/comments"

	var root store.Comment
	bob.mustDo("POST", base, map[string]any{"body": "too pale"}, &root, http.StatusCreated)
	if root.Agent != "" {
		t.Fatalf("a person's comment has agent %q", root.Agent)
	}

	claude := client.New(ts.URL, bob.token)
	claude.Agent = "  Claude   Code "
	reply, err := claude.AddComment(aid, "darker now", root.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if reply.Agent != "Claude Code" || reply.Author != "Bob" || reply.Via != "api" {
		t.Fatalf("agent reply: %+v", reply)
	}
	got, err := claude.ResolveComment(aid, root.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.ResolvedAgent != "Claude Code" || got.ResolvedBy == "" {
		t.Fatalf("resolved by the agent: %+v", got)
	}

	// Bob reopens and resolves himself: the agent's name goes away.
	bob.mustDo("PATCH", base+"/"+root.ID, map[string]any{"resolved": false}, &root, http.StatusOK)
	if root.ResolvedAgent != "" || root.ResolvedAt != "" {
		t.Fatalf("reopened: %+v", root)
	}
	bob.mustDo("PATCH", base+"/"+root.ID, map[string]any{"resolved": true}, &root, http.StatusOK)
	if root.ResolvedAgent != "" || root.ResolvedAt == "" {
		t.Fatalf("resolved by Bob: %+v", root)
	}
}

// In local mode the CLI sends no token: its agent header still names the
// agent, and makes the comment an API one, not the browser's.
func TestCommentAgentsLocalMode(t *testing.T) {
	base := localServer(t)
	claude := client.New(base, "")
	claude.Agent = "Claude"
	a, err := claude.CreateArtifact("x", "", false)
	if err != nil {
		t.Fatal(err)
	}
	c, err := claude.AddComment(a.ID, "done", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Agent != "Claude" || c.Via != "api" {
		t.Fatalf("local agent comment: %+v", c)
	}
	person := client.New(base, "")
	c, err = person.AddComment(a.ID, "thanks", "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Agent != "" || c.Via != "web" {
		t.Fatalf("local person comment: %+v", c)
	}
}
