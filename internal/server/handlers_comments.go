package server

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/aloisdeniel/cairn/internal/store"
)

// Comments: threads on an artifact, for the people looking at it and the
// agents iterating on it (MCP list_comments/add_comment, `cairn comments`).
// Like everything authenticated, any user can comment, reply and resolve;
// editing a comment is its author's, deleting it its author's or an admin's.
// Anonymous visitors of public artifacts don't see comments.

const maxCommentRunes = 20_000

const viaCtxKey ctxKey = 101

// withVia marks requests replayed by the MCP endpoint so comments record
// that an agent wrote them.
func withVia(r *http.Request, via string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), viaCtxKey, via))
}

// requestVia is how a request reached the API: "mcp" (an MCP tool), "api"
// (a bearer token or an X-Cairn-Agent header: the CLI, scripts) or "web"
// (the session cookie, or no credentials at all in local mode). The agent
// header counts because in local mode the CLI sends no token: without it,
// an agent's replies would look like the browser's.
func requestVia(r *http.Request) string {
	if v, ok := r.Context().Value(viaCtxKey).(string); ok {
		return v
	}
	if r.Header.Get("Authorization") != "" || strings.TrimSpace(r.Header.Get(agentHeader)) != "" {
		return "api"
	}
	return "web"
}

// agentHeader names the agent a CLI or API call acts for ("Claude"): agents
// use their person's account, and this keeps their comments apart.
const agentHeader = "X-Cairn-Agent"

// requestAgent is the agent behind a request: the X-Cairn-Agent header,
// trimmed like a watcher's name; empty for the browser (a person, always).
func requestAgent(r *http.Request) string {
	if requestVia(r) == "web" {
		return ""
	}
	n := strings.Join(strings.Fields(r.Header.Get(agentHeader)), " ")
	if rs := []rune(n); len(rs) > maxAgentName {
		n = string(rs[:maxAgentName])
	}
	return n
}

func (s *Server) handleListComments(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	switch status {
	case "", "all", "open", "resolved":
	default:
		writeError(w, http.StatusBadRequest, "status must be open, resolved or all")
		return
	}
	cs, err := s.store.ListComments(requestArtifact(r).ID, status)
	if err != nil {
		s.writeStoreError(w, err, "comments")
		return
	}
	writeJSON(w, http.StatusOK, cs)
}

type commentRequest struct {
	Body      *string              `json:"body"`
	ParentID  string               `json:"parentId"`
	VersionID string               `json:"versionId"`
	Anchor    *store.CommentAnchor `json:"anchor"`
	Resolved  *bool                `json:"resolved"`
}

// Anchors stay small: they are shown with every thread and listed to agents.
const (
	maxAnchorQuoteRunes    = 300
	maxAnchorSelectorBytes = 2000
	maxAnchorPathBytes     = 1024
)

// validAnchor normalizes a thread's anchor (nil stays nil): whitespace in
// the quote collapses, the page path loses its leading slash and defaults to
// index.html (the main page).
func validAnchor(a *store.CommentAnchor) (*store.CommentAnchor, string) {
	if a == nil {
		return nil, ""
	}
	n := &store.CommentAnchor{
		Selector: strings.TrimSpace(a.Selector),
		Quote:    strings.Join(strings.Fields(a.Quote), " "),
		Path:     strings.TrimLeft(strings.TrimSpace(a.Path), "/"),
	}
	if n.Path == "" {
		n.Path = "index.html"
	}
	switch {
	case n.Selector == "" && n.Quote == "":
		return nil, "anchor needs a selector or a quote"
	case len(n.Selector) > maxAnchorSelectorBytes:
		return nil, "anchor selector is too long"
	case utf8.RuneCountInString(n.Quote) > maxAnchorQuoteRunes:
		return nil, "anchor quote is too long (300 characters max)"
	case len(n.Path) > maxAnchorPathBytes:
		return nil, "anchor path is too long"
	case !fs.ValidPath(strings.TrimSuffix(n.Path, "/")) || strings.Contains(n.Path, `\`):
		// The viewer loads the page in its frame: it must stay inside the
		// version ("about/" is fine, "../" is not).
		return nil, "anchor path must be a page of the version, like index.html"
	}
	return n, ""
}

func validCommentBody(body *string) (string, string) {
	if body == nil || strings.TrimSpace(*body) == "" {
		return "", "body is required"
	}
	if utf8.RuneCountInString(*body) > maxCommentRunes {
		return "", "body is too long"
	}
	return strings.TrimSpace(*body), ""
}

func (s *Server) handleCreateComment(w http.ResponseWriter, r *http.Request) {
	a, u := requestArtifact(r), requestUser(r)
	var req commentRequest
	if !readJSON(w, r, &req) {
		return
	}
	body, msg := validCommentBody(req.Body)
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	anchor, msg := validAnchor(req.Anchor)
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if anchor != nil && req.ParentID != "" {
		// The thread is about the element; its replies are about the thread.
		writeError(w, http.StatusBadRequest, "only a thread's first comment can have an anchor, not a reply")
		return
	}
	c := &store.Comment{ArtifactID: a.ID, UserID: u.ID, Via: requestVia(r), Agent: requestAgent(r), Body: body, Anchor: anchor}
	if req.ParentID != "" {
		parent, err := s.store.CommentByID(a.ID, req.ParentID)
		if err != nil {
			s.writeStoreError(w, err, "parent comment")
			return
		}
		// Threads are flat: a reply to a reply joins the root's thread.
		c.ParentID = parent.ID
		if parent.ParentID != "" {
			c.ParentID = parent.ParentID
		}
	}
	if req.VersionID != "" {
		if _, err := s.store.VersionByID(a.ID, req.VersionID); err != nil {
			s.writeStoreError(w, err, "version")
			return
		}
		c.VersionID = req.VersionID
	}
	c, err := s.store.CreateComment(c)
	if err != nil {
		s.writeStoreError(w, err, "comment")
		return
	}
	if c.ParentID != "" {
		// A reply reopens a resolved thread: there is something new to read.
		s.store.ResolveComment(a.ID, c.ParentID, "", "")
	}
	s.log.Info("comment added", "artifact", a.ID, "comment", c.ID, "via", c.Via, "by", u.Email)
	s.notifyComment(a, u, c)
	s.publishCommentEvent("comment.created", a, c, requestVia(r))
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) handleUpdateComment(w http.ResponseWriter, r *http.Request) {
	a, u := requestArtifact(r), requestUser(r)
	c, err := s.store.CommentByID(a.ID, r.PathValue("cid"))
	if err != nil {
		s.writeStoreError(w, err, "comment")
		return
	}
	var req commentRequest
	if !readJSON(w, r, &req) {
		return
	}
	if req.Body != nil {
		if c.UserID != u.ID {
			writeError(w, http.StatusForbidden, "only the author can edit a comment")
			return
		}
		body, msg := validCommentBody(req.Body)
		if msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
		if err := s.store.UpdateCommentBody(a.ID, c.ID, body); err != nil {
			s.writeStoreError(w, err, "comment")
			return
		}
	}
	if req.Resolved != nil {
		root := c.ID
		if c.ParentID != "" {
			root = c.ParentID
		}
		by := ""
		if *req.Resolved {
			by = u.ID
		}
		if err := s.store.ResolveComment(a.ID, root, by, requestAgent(r)); err != nil {
			s.writeStoreError(w, err, "comment")
			return
		}
	}
	c, err = s.store.CommentByID(a.ID, c.ID)
	if err != nil {
		s.writeStoreError(w, err, "comment")
		return
	}
	if req.Resolved != nil {
		name := "comment.resolved"
		if !*req.Resolved {
			name = "comment.reopened"
		}
		s.publishCommentEvent(name, a, c, requestVia(r))
	} else if req.Body != nil {
		s.publishCommentEvent("comment.updated", a, c, requestVia(r))
	}
	writeJSON(w, http.StatusOK, c)
}

// publishCommentEvent broadcasts a comment change on the event bus so the
// SSE endpoint and MCP webhook deliverer can push it to listeners. via is
// how the request making the change reached the API (requestVia); the
// comment's own Via says how it was created. A failure to encode the
// payload (shouldn't happen for a well-formed Comment) is swallowed: the
// API response is the source of truth.
func (s *Server) publishCommentEvent(name string, a *store.Artifact, c *store.Comment, via string) {
	if s.bus == nil {
		return
	}
	var payload any = c
	if name == "comment.updated" {
		// Who edited, for watchers that tell the browser's feedback from
		// the agent's own edits.
		payload = struct {
			*store.Comment
			EditedVia string `json:"editedVia"`
		}{c, via}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		s.log.Warn("event marshal", "event", name, "artifact", a.ID, "comment", c.ID, "err", err)
		return
	}
	e := Event{Name: name, ArtifactID: a.ID, Data: data}
	s.presence.observe(e, via)
	s.bus.Publish(e, artifactTopic(a.ID), allEventsTopic)
}

func (s *Server) handleDeleteComment(w http.ResponseWriter, r *http.Request) {
	a, u := requestArtifact(r), requestUser(r)
	c, err := s.store.CommentByID(a.ID, r.PathValue("cid"))
	if err != nil {
		s.writeStoreError(w, err, "comment")
		return
	}
	if c.UserID != u.ID && !u.IsAdmin {
		writeError(w, http.StatusForbidden, "only the author or an admin can delete a comment")
		return
	}
	if err := s.store.DeleteComment(a.ID, c.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.writeStoreError(w, err, "comment")
		return
	}
	if c.ParentID == "" {
		// The thread is gone with its root: nobody waits for an answer in
		// it any more. (A deleted reply leaves its thread as it was.)
		s.presence.forget(a.ID, c.ID)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
