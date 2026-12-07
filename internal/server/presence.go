package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Agent presence: whether an agent (`cairn watch` fed to Claude Code's
// Monitor) is attached to an artifact, and whether it is busy with
// something people did in the browser. The viewer shows it as a pulse in
// its toolbar, so whoever comments knows someone will react, and when.
//
// The server cannot see the agent think; it infers it from the events that
// travel to the watcher:
//
//   - watching: an agent watcher holds the comments stream open (it says so
//     with ?agent=<name>), or held it less than presenceGrace ago (a Monitor
//     being re-armed reconnects within seconds);
//   - thinking: since then, something written in the browser reached it (a
//     comment, a reply, an edit, a reopened thread, a database write), and
//     no agent has written back yet (a comment or a database write made with
//     the CLI or over MCP), for at most thinkingTimeout.
//
// In-memory, like the event bus: a restart forgets it, and the watchers
// reconnect.

const (
	presenceGrace   = 90 * time.Second
	thinkingTimeout = 10 * time.Minute
	maxAgentName    = 40
)

type presenceState struct {
	State string    `json:"state"` // offline, watching, thinking
	Agent string    `json:"agent,omitempty"`
	Since time.Time `json:"since,omitzero"` // when thinking began
}

type artifactPresence struct {
	watchers int
	agent    string
	left     time.Time // when the last watcher disconnected
	thinking time.Time // zero: idle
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
		a = &artifactPresence{}
		p.m[artifactID] = a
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

// observe updates the state with an event published on the bus.
func (p *presence) observe(e Event) {
	var browser bool
	switch e.Name {
	case "comment.created", "comment.updated", "comment.reopened", "db.write":
		var d struct {
			Via string `json:"via"`
		}
		json.Unmarshal(e.Data, &d)
		browser = d.Via == "web"
		// Reopened and resolved events carry the comment's origin, not who
		// acted: an agent never reopens, and resolving says nothing new
		// (the agent's reply, which comes first, already did).
		if e.Name == "comment.reopened" && !browser {
			return
		}
	default:
		return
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
	switch {
	case browser && a.thinking.IsZero():
		a.thinking = p.now()
	case !browser:
		a.thinking = time.Time{}
	}
}

func (p *presence) state(artifactID string) presenceState {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.m[artifactID]
	if !p.attached(a) {
		return presenceState{State: "offline"}
	}
	if !a.thinking.IsZero() && p.now().Sub(a.thinking) < thinkingTimeout {
		return presenceState{State: "thinking", Agent: a.agent, Since: a.thinking.UTC()}
	}
	return presenceState{State: "watching", Agent: a.agent}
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
