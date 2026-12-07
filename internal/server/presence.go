package server

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Agent presence: whether an agent (`cairn watch` fed to Claude Code's
// Monitor) is attached to an artifact, and what it owes an answer to. The
// viewer shows it as a pulse in its toolbar and as a typing indicator under
// each thread waiting for the agent, so whoever comments knows someone will
// react, and where.
//
// The server cannot see the agent think; it infers it from the events that
// travel to the watcher:
//
//   - watching: an agent watcher holds the comments stream open (it says so
//     with ?agent=<name>), or held it less than presenceGrace ago (a Monitor
//     being re-armed reconnects within seconds);
//   - thinking: since then, something written in the browser waits for the
//     agent, for at most thinkingTimeout. Each thread waits on its own: a
//     comment, reply, edit or reopening made in the browser makes its thread
//     wait until an agent replies in it (with the CLI or over MCP) or
//     someone resolves it. A database write from the page makes the page
//     wait until an agent writes to the database.
//
// In-memory, like the event bus: a restart forgets it, and the watchers
// reconnect.

const (
	presenceGrace   = 90 * time.Second
	thinkingTimeout = 10 * time.Minute
	maxAgentName    = 40
)

type presenceState struct {
	State   string    `json:"state"` // offline, watching, thinking
	Agent   string    `json:"agent,omitempty"`
	Since   time.Time `json:"since,omitzero"`    // when the oldest wait began
	Threads []string  `json:"threads,omitempty"` // root ids of the waiting threads, oldest first
	Page    bool      `json:"page,omitempty"`    // a database write from the page waits
}

// pageWait is the key of the page's database writes in artifactPresence.waits.
const pageWait = ""

type artifactPresence struct {
	watchers int
	agent    string
	left     time.Time            // when the last watcher disconnected
	waits    map[string]time.Time // thread root id (or pageWait) → since when
}

type presence struct {
	mu  sync.Mutex
	m   map[string]*artifactPresence
	now func() time.Time
}

func newPresence() *presence {
	return &presence{m: map[string]*artifactPresence{}, now: time.Now}
}

// join records an agent watcher on artifactID; the returned func records its
// departure.
func (p *presence) join(artifactID, agent string) (leave func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.m[artifactID]
	if a == nil {
		a = &artifactPresence{waits: map[string]time.Time{}}
		p.m[artifactID] = a
	}
	if a.watchers == 0 && p.now().Sub(a.left) >= presenceGrace {
		// A new session, not a re-armed one: what the last one owed
		// answers to is not this one's.
		clear(a.waits)
	}
	a.watchers++
	a.agent = agent
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			a.watchers--
			if a.watchers == 0 {
				a.left = p.now()
			}
		})
	}
}

// attached says an agent watches a (or did a moment ago). Callers hold p.mu.
func (p *presence) attached(a *artifactPresence) bool {
	return a != nil && (a.watchers > 0 || p.now().Sub(a.left) < presenceGrace)
}

// observe updates the state with an event about to be published on the
// bus. via is how the request that caused it reached the API (requestVia):
// for an edit, a resolution or a reopening, not the comment's own origin.
// Callers observe before they publish, so that an agent cannot answer an
// event before it counts as waiting.
func (p *presence) observe(e Event, via string) {
	var d struct {
		ID       string `json:"id"`
		ParentID string `json:"parentId"`
	}
	switch e.Name {
	case "comment.created", "comment.updated", "comment.reopened", "comment.resolved", "db.write":
		json.Unmarshal(e.Data, &d)
	default:
		return
	}
	browser := via == "web"
	root := d.ParentID
	if root == "" {
		root = d.ID
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.m[e.ArtifactID]
	if !p.attached(a) {
		if a != nil && a.watchers == 0 {
			delete(p.m, e.ArtifactID)
		}
		return
	}
	now := p.now()
	wait := func(key string) {
		// A wait older than thinkingTimeout is over (state ignores it):
		// this is a new one.
		if since, ok := a.waits[key]; !ok || now.Sub(since) >= thinkingTimeout {
			a.waits[key] = now
		}
	}
	// A resolved thread waits for nobody, whoever resolved it.
	switch {
	case e.Name == "db.write" && browser:
		wait(pageWait)
	case e.Name == "db.write":
		delete(a.waits, pageWait)
	case e.Name == "comment.resolved":
		delete(a.waits, root)
	case browser:
		wait(root)
	case (e.Name == "comment.created" || e.Name == "comment.updated") && d.ParentID != "":
		delete(a.waits, root) // the agent's reply, or its edit of one
	}
}

// forget stops thread rootID from waiting: it was deleted.
func (p *presence) forget(artifactID, rootID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if a := p.m[artifactID]; a != nil {
		delete(a.waits, rootID)
	}
}

func (p *presence) state(artifactID string) presenceState {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.m[artifactID]
	if !p.attached(a) {
		return presenceState{State: "offline"}
	}
	st := presenceState{State: "watching", Agent: a.agent}
	now := p.now()
	for key, since := range a.waits {
		if now.Sub(since) >= thinkingTimeout {
			delete(a.waits, key) // never sticks
			continue
		}
		if st.Since.IsZero() || since.Before(st.Since) {
			st.Since = since.UTC()
		}
		if key == pageWait {
			st.Page = true
		} else {
			st.Threads = append(st.Threads, key)
		}
	}
	if !st.Since.IsZero() {
		st.State = "thinking"
	}
	sort.Slice(st.Threads, func(i, j int) bool {
		ti, tj := a.waits[st.Threads[i]], a.waits[st.Threads[j]]
		return ti.Before(tj) || ti.Equal(tj) && st.Threads[i] < st.Threads[j]
	})
	return st
}

// agentName is the ?agent= value of a comments stream, trimmed to something
// the viewer can show; empty when the client is not an agent watcher.
func agentName(r *http.Request) string {
	n := strings.Join(strings.Fields(r.URL.Query().Get("agent")), " ")
	if r := []rune(n); len(r) > maxAgentName {
		n = string(r[:maxAgentName])
	}
	return n
}

// handlePresence reports whether an agent watches the artifact:
// GET /api/artifacts/{id}/presence.
func (s *Server) handlePresence(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.presence.state(requestArtifact(r).ID))
}
