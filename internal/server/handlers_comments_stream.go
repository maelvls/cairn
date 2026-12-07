package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// Server-Sent Events stream of activity on one artifact:
// GET /api/artifacts/{id}/comments/stream. Subscribers see the events the
// bus publishes on the artifact (comment.created, comment.resolved,
// comment.reopened, comment.updated, db.write) as they happen. It is meant
// to power `cairn watch` and `cairn comments watch`: a CLI replacement for
// polling or /loop.
//
// Transport: plain SSE (`text/event-stream`). The server sends a comment on
// its own ("init") so the client knows the stream is live; after that each
// event is a message named after it, carrying an envelope with its payload
// (the Comment JSON for comments) as data. A 15-second comment line keeps
// intermediaries from timing the connection out.
//
// Each event's SSE id is a cursor naming the server process and the event
// (EventBus.cursor). A client reconnecting with it as Last-Event-ID first
// gets what it missed in between, from the bus's log (the last
// eventLogKeep events of the server), then a `ready` frame, then the live
// events. The ready frame's id is a cursor too, so that a client that saw
// no event can resume all the same. A bare event id is accepted too, as
// this process's (EventBus.resume). A cursor from before a restart gets
// the events this process logged so far: nothing of the previous one
// survives (the state stays canonical in the HTTP API, a client that cares
// reconciles there).
//
// Logged events reach subscribers in id order (EventBus.Publish), so a
// client resuming from the last id it got misses none.

const sseHeartbeatInterval = 15 * time.Second

func (s *Server) handleCommentsStream(w http.ResponseWriter, r *http.Request) {
	a := requestArtifact(r)
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	// Subscribe before reading the log, so that nothing published in
	// between falls through: what is in both is sent once.
	ch, cancel := s.bus.Subscribe(artifactTopic(a.ID))
	defer cancel()
	// An agent watcher (cairn watch) names itself, so the viewer can show
	// that someone reacts to the comments (presence.go).
	if name := agentName(r); name != "" {
		defer s.presence.join(a.ID, name)()
	}
	// replayed is the log position the replay went up to: the live events
	// up to it were in the log by then, so they are sent from there (when
	// they are this artifact's). It stays fixed, rather than following the
	// last id sent: only the log's order is guaranteed, an event published
	// without being logged could come after a greater id.
	var replay []Event
	var replayed uint64
	ready := s.bus.headSeq() // where a client that saw nothing yet resumes
	if id := r.Header.Get("Last-Event-ID"); id != "" {
		if pos, ok := s.bus.resume(id); ok {
			replay, replayed, _ = s.bus.after(pos, func(e Event) bool { return e.ArtifactID == a.ID }, 0)
			ready = replayed
		}
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no") // disable proxy buffering (nginx, caddy)
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, ": watching %s\n\n", a.ID)

	send := func(e Event) bool {
		seq, ok := eventSeq(e)
		if ok && seq <= replayed {
			return true
		}
		return writeSSEEvent(w, e, s.bus.cursor(seq)) == nil
	}
	for _, e := range replay {
		seq, _ := eventSeq(e) // logged events all have one
		if writeSSEEvent(w, e, s.bus.cursor(seq)) != nil {
			return
		}
	}
	// A ready frame, once caught up: its id is a cursor for a client that
	// has seen no event yet, to resume from with nothing lost.
	if writeSSEReady(w, a.ID, s.bus.cursor(ready)) != nil {
		return
	}
	flusher.Flush()

	heartbeat := time.NewTicker(sseHeartbeatInterval)
	defer heartbeat.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case e, ok := <-ch:
			if !ok || !send(e) {
				return
			}
			flusher.Flush()
		}
	}
}

// writeSSEEvent writes one event frame, with cursor as its SSE id. data is
// the raw payload (a Comment JSON for comments); we re-marshal a small
// envelope so the CLI can pull `name`, `id`, `cursor` and `artifactId`
// without parsing headers.
func writeSSEEvent(w http.ResponseWriter, e Event, cursor string) error {
	envelope := map[string]any{
		"id":         e.ID,
		"cursor":     cursor,
		"name":       e.Name,
		"artifactId": e.ArtifactID,
		"occurredAt": e.OccurredAt,
		"data":       json.RawMessage(e.Data),
	}
	payload, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", cursor, e.Name, payload); err != nil {
		return err
	}
	return nil
}

// writeSSEReady writes the frame saying the stream caught up: what was
// missed is sent, live events follow. Its id is the cursor to resume from.
func writeSSEReady(w http.ResponseWriter, artifactID, cursor string) error {
	payload, err := json.Marshal(map[string]string{"name": "ready", "cursor": cursor, "artifactId": artifactID})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "id: %s\nevent: ready\ndata: %s\n\n", cursor, payload)
	return err
}
