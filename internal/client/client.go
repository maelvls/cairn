// Package client is the Go client for the Cairn API, used by the CLI.
package client

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/aloisdeniel/cairn/internal/auth"
	"github.com/aloisdeniel/cairn/internal/store"
	"github.com/aloisdeniel/cairn/internal/versiondb"
)

type Client struct {
	Host  string // e.g. http://localhost:8787
	Token string // JWT or API key
	HTTP  *http.Client
	// Agent, when set, names the agent acting with this account ("Claude"):
	// sent as X-Cairn-Agent, it is recorded on the comments it writes and
	// the threads it resolves, so the viewer shows the agent, not the
	// account's owner.
	Agent string
	// OnToken, when set, is called with the renewed session token the server
	// sends once the current one is past half its lifetime (Token is
	// already updated). The CLI uses it to save the token, so a login used
	// at least once a week never expires.
	OnToken func(token string)
}

// noteToken picks up a renewed session token from a response.
func (c *Client) noteToken(resp *http.Response) {
	t := resp.Header.Get(auth.RefreshHeader)
	if t == "" || t == c.Token {
		return
	}
	c.Token = t
	if c.OnToken != nil {
		c.OnToken(t)
	}
}

func New(host, token string) *Client {
	return &Client{Host: strings.TrimSuffix(host, "/"), Token: token, HTTP: http.DefaultClient}
}

// APIError is a non-2xx response from the server.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s (%d)", e.Message, e.Status)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

type apiError struct {
	Error string `json:"error"`
}

func (c *Client) do(method, path string, body io.Reader, contentType string, out any) error {
	req, err := http.NewRequest(method, c.Host+path, body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if c.Agent != "" {
		req.Header.Set("X-Cairn-Agent", c.Agent)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	c.noteToken(resp)
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		var apiErr apiError
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		json.Unmarshal(data, &apiErr)
		if apiErr.Error == "" {
			apiErr.Error = method + " " + path + " failed"
		}
		return &APIError{Status: resp.StatusCode, Message: apiErr.Error}
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (c *Client) doJSON(method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	return c.do(method, path, body, "application/json", out)
}

// Auth

type LoginResponse struct {
	Token      string      `json:"token"`
	User       *store.User `json:"user"`
	FirstLogin bool        `json:"firstLogin"`
}

func (c *Client) Login(email, password, confirm string) (*LoginResponse, error) {
	var out LoginResponse
	err := c.doJSON("POST", "/api/auth/login", map[string]string{"email": email, "password": password, "confirm": confirm}, &out)
	if err != nil {
		return nil, err
	}
	c.Token = out.Token
	return &out, nil
}

// AuthConfig reports which sign-in methods the server accepts.
type AuthConfig struct {
	Password bool `json:"password"`
	Google   bool `json:"google"`
}

func (c *Client) AuthConfig() (*AuthConfig, error) {
	var out AuthConfig
	return &out, c.doJSON("GET", "/api/auth/config", nil, &out)
}

// CLICode trades a code shown by the server's /auth/cli page for a token.
func (c *Client) CLICode(state, code string) (string, error) {
	var out struct {
		Token string `json:"token"`
	}
	err := c.doJSON("POST", "/api/auth/cli/code", map[string]string{"state": state, "code": code}, &out)
	return out.Token, err
}

func (c *Client) Me() (*store.User, error) {
	var u store.User
	return &u, c.doJSON("GET", "/api/me", nil, &u)
}

func (c *Client) Users() ([]map[string]any, error) {
	var out []map[string]any
	return out, c.doJSON("GET", "/api/users", nil, &out)
}

// Artifacts

func (c *Client) ListArtifacts() ([]*store.Artifact, error) {
	var out []*store.Artifact
	return out, c.doJSON("GET", "/api/artifacts", nil, &out)
}

func (c *Client) CreateArtifact(name, description string, public bool) (*store.Artifact, error) {
	var out store.Artifact
	return &out, c.doJSON("POST", "/api/artifacts", map[string]any{"name": name, "description": description, "public": public}, &out)
}

func (c *Client) GetArtifact(id string) (*store.Artifact, error) {
	var out store.Artifact
	return &out, c.doJSON("GET", "/api/artifacts/"+id, nil, &out)
}

func (c *Client) UpdateArtifact(id string, fields map[string]any) (*store.Artifact, error) {
	var out store.Artifact
	return &out, c.doJSON("PATCH", "/api/artifacts/"+id, fields, &out)
}

func (c *Client) DeleteArtifact(id string) error {
	return c.doJSON("DELETE", "/api/artifacts/"+id, nil, nil)
}

func (c *Client) AddResource(artifactID, typ, value string) error {
	return c.doJSON("POST", "/api/artifacts/"+artifactID+"/resources", map[string]string{"type": typ, "value": value}, nil)
}

// ResolveArtifact accepts an artifact id, a resource reference (e.g. a
// Claude session id — resolved server-side, ambiguity is an error) or an
// exact artifact name, and returns the artifact.
func (c *Client) ResolveArtifact(idOrName string) (*store.Artifact, error) {
	a, err := c.GetArtifact(idOrName)
	if err == nil {
		if a.ID != idOrName && slices.Contains(a.Slugs, idOrName) {
			// Matched by slug (any user can set one, and old slugs stick):
			// refuse rather than silently pick it over an artifact named so.
			all, lerr := c.ListArtifacts()
			if lerr != nil {
				return nil, lerr
			}
			for _, o := range all {
				if o.Name == idOrName && o.ID != a.ID {
					return nil, fmt.Errorf("%q is the slug of artifact %s and the name of artifact %s — use the id", idOrName, a.ID, o.ID)
				}
			}
		}
		return a, nil
	}
	var apiErr *APIError
	// Fall through to name lookup only on plain not-found; an ambiguous
	// resource reference (409) or any other failure surfaces as-is.
	if !errors.As(err, &apiErr) || apiErr.Status != 404 {
		return nil, err
	}
	all, err := c.ListArtifacts()
	if err != nil {
		return nil, err
	}
	var matches []*store.Artifact
	for _, a := range all {
		if a.Name == idOrName {
			matches = append(matches, a)
		}
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("no artifact with id or name %q", idOrName)
	case 1:
		return matches[0], nil
	default:
		return nil, fmt.Errorf("%d artifacts named %q — use the id", len(matches), idOrName)
	}
}

// Comments

// ListComments returns an artifact's comments, oldest first; status is
// "open", "resolved" or "" for all.
func (c *Client) ListComments(artifactID, status string) ([]*store.Comment, error) {
	var out []*store.Comment
	return out, c.doJSON("GET", "/api/artifacts/"+artifactID+"/comments?status="+url.QueryEscape(status), nil, &out)
}

// AddComment starts a thread (parentID empty), optionally about one element
// of the page (anchor), or replies to one (anchor must be nil).
func (c *Client) AddComment(artifactID, body, parentID, versionID string, anchor *store.CommentAnchor) (*store.Comment, error) {
	var out store.Comment
	req := map[string]any{"body": body, "parentId": parentID, "versionId": versionID}
	if anchor != nil {
		req["anchor"] = anchor
	}
	return &out, c.doJSON("POST", "/api/artifacts/"+artifactID+"/comments", req, &out)
}

func (c *Client) ResolveComment(artifactID, commentID string, resolved bool) (*store.Comment, error) {
	var out store.Comment
	return &out, c.doJSON("PATCH", "/api/artifacts/"+artifactID+"/comments/"+url.PathEscape(commentID),
		map[string]bool{"resolved": resolved}, &out)
}

// CommentEvent is one frame of the comments SSE stream. Data is the Comment
// JSON; Name is the kind of change ("comment.created", "comment.resolved",
// "comment.reopened", "comment.updated", "db.write"). Cursor is what to
// resume after it with (WatchComments' lastEventID): unlike ID, it stays
// valid across server restarts. Servers before cursors send none; it is
// then the SSE id, the event id.
type CommentEvent struct {
	ID         string          `json:"id"`
	Cursor     string          `json:"cursor"`
	Name       string          `json:"name"`
	ArtifactID string          `json:"artifactId"`
	OccurredAt string          `json:"occurredAt"`
	Data       json.RawMessage `json:"data"`
}

// Comment decodes Data back into a Comment. Returns nil, nil when Data is
// empty (e.g. a heartbeat frame that slipped through).
func (e *CommentEvent) Comment() (*store.Comment, error) {
	if len(e.Data) == 0 {
		return nil, nil
	}
	var c store.Comment
	if err := json.Unmarshal(e.Data, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// WatchComments opens the SSE stream GET /api/artifacts/{id}/comments/stream
// and returns a response the caller closes when done. Use ParseCommentSSE
// to consume events from its body; lastEventID (optional, the last event's
// Cursor) is sent as the SSE Last-Event-ID header so that the server sends
// what happened since first. A non-empty agent tells the server an agent
// watches under that name, which the viewer shows. Cancelling ctx ends the
// stream.
func (c *Client) WatchComments(ctx context.Context, artifactID, lastEventID, agent string) (*http.Response, error) {
	u := c.Host + "/api/artifacts/" + url.PathEscape(artifactID) + "/comments/stream"
	if agent != "" {
		u += "?agent=" + url.QueryEscape(agent)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	// SSE is a long-lived stream: disable the default client timeout for
	// this one call. The caller cancels through ctx.
	cl := *c.HTTP
	cl.Timeout = 0
	resp, err := cl.Do(req)
	if err != nil {
		return nil, err
	}
	c.noteToken(resp)
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		var apiErr apiError
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		json.Unmarshal(data, &apiErr)
		if apiErr.Error == "" {
			apiErr.Error = "watch failed"
		}
		return nil, &APIError{Status: resp.StatusCode, Message: apiErr.Error}
	}
	return resp, nil
}

// Versions

func (c *Client) ListVersions(artifactID string) ([]*store.Version, error) {
	var out []*store.Version
	return out, c.doJSON("GET", "/api/artifacts/"+artifactID+"/versions", nil, &out)
}

// Push zips dir and uploads it as a new version, or replaces versionID when
// non-empty.
func (c *Client) Push(artifactID, versionID, dir, name, changelog string) (*store.Version, error) {
	tmp, err := os.CreateTemp("", "cairn-push-*.zip")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	mw := multipart.NewWriter(tmp)
	mw.WriteField("name", name)
	mw.WriteField("changelog", changelog)
	fw, err := mw.CreateFormFile("archive", "artifact.zip")
	if err != nil {
		return nil, err
	}
	if err := zipDir(fw, dir); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	method, path := "POST", "/api/artifacts/"+artifactID+"/versions"
	if versionID != "" {
		method, path = "PUT", path+"/"+versionID
	}
	var out store.Version
	return &out, c.do(method, path, tmp, mw.FormDataContentType(), &out)
}

// zipDir writes dir's regular files into a zip stream, preserving relative
// slash paths.
func zipDir(w io.Writer, dir string) error {
	zw := zip.NewWriter(w)
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil // skip symlinks and specials; the server rejects them anyway
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		f, err := zw.Create(filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		src, err := os.Open(p)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(f, src)
		return err
	})
	if err != nil {
		return err
	}
	return zw.Close()
}

// Shared database

func (c *Client) Query(artifactID, versionID, sqlText string, params []any) (*versiondb.Result, error) {
	var out versiondb.Result
	err := c.doJSON("POST", "/api/artifacts/"+artifactID+"/versions/"+versionID+"/db/query",
		versiondb.Statement{SQL: sqlText, Params: params}, &out)
	return &out, err
}

func (c *Client) Batch(artifactID, versionID string, stmts []versiondb.Statement) ([]*versiondb.Result, error) {
	var out []*versiondb.Result
	err := c.doJSON("POST", "/api/artifacts/"+artifactID+"/versions/"+versionID+"/db/batch",
		map[string]any{"statements": stmts}, &out)
	return out, err
}

// WatchDBRequest is the POST body of the /db/stream endpoint.
type WatchDBRequest struct {
	SQL        string `json:"sql"`
	Params     []any  `json:"params,omitempty"`
	CoalesceMs *int64 `json:"coalesceMs,omitempty"`
}

// DBStreamEvent is what each `db.init` / `db.result` frame carries, decoded
// from the SSE data field. The envelope matches handlers_db_stream.go.
type DBStreamEvent struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	ArtifactID string            `json:"artifactId"`
	VersionID  string            `json:"versionId"`
	OccurredAt string            `json:"occurredAt"`
	Result     *versiondb.Result `json:"result"`
	Error      string            `json:"error,omitempty"`
}

// WatchDB opens the SSE stream POST /db/stream and returns the live HTTP
// response. The caller consumes frames with NewSSEReader(resp.Body).Next and
// closes resp.Body when done. lastEventID (optional) is sent as
// Last-Event-ID so a reconnection skips what it already saw.
func (c *Client) WatchDB(artifactID, versionID string, in WatchDBRequest, lastEventID string) (*http.Response, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("POST",
		c.Host+"/api/artifacts/"+url.PathEscape(artifactID)+"/versions/"+url.PathEscape(versionID)+"/db/stream",
		bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	cl := *c.HTTP
	cl.Timeout = 0 // SSE is long-lived; cancel through resp.Body.Close().
	resp, err := cl.Do(req)
	if err != nil {
		return nil, err
	}
	c.noteToken(resp)
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		var apiErr apiError
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		json.Unmarshal(data, &apiErr)
		if apiErr.Error == "" {
			apiErr.Error = "watch failed"
		}
		return nil, &APIError{Status: resp.StatusCode, Message: apiErr.Error}
	}
	return resp, nil
}

// File storage

// FileInfo describes one file in a version's storage.
type FileInfo struct {
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	ModifiedAt string `json:"modifiedAt"`
}

// filePath builds the API path for a stored file, escaping each segment.
func filePath(artifactID, versionID, name string) string {
	segs := strings.Split(name, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return "/api/artifacts/" + artifactID + "/versions/" + versionID + "/files/" + strings.Join(segs, "/")
}

func (c *Client) ListFiles(artifactID, versionID string) ([]FileInfo, error) {
	var out []FileInfo
	return out, c.doJSON("GET", "/api/artifacts/"+artifactID+"/versions/"+versionID+"/files", nil, &out)
}

func (c *Client) UploadFile(artifactID, versionID, name string, r io.Reader) (*FileInfo, error) {
	var out FileInfo
	return &out, c.do("PUT", filePath(artifactID, versionID, name), r, "application/octet-stream", &out)
}

// DownloadFile streams a stored file; the caller must close the reader.
func (c *Client) DownloadFile(artifactID, versionID, name string) (io.ReadCloser, error) {
	req, err := http.NewRequest("GET", c.Host+filePath(artifactID, versionID, name), nil)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	c.noteToken(resp)
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		var apiErr apiError
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		json.Unmarshal(data, &apiErr)
		if apiErr.Error == "" {
			apiErr.Error = "download " + name + " failed"
		}
		return nil, &APIError{Status: resp.StatusCode, Message: apiErr.Error}
	}
	return resp.Body, nil
}

func (c *Client) DeleteFile(artifactID, versionID, name string) error {
	return c.doJSON("DELETE", filePath(artifactID, versionID, name), nil, nil)
}

// SourceFile is one file published in a version (what the viewer's source
// panel lists).
type SourceFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

// SourceFiles lists the files published in a version.
func (c *Client) SourceFiles(artifactID, versionID string) ([]SourceFile, error) {
	var out []SourceFile
	return out, c.doJSON("GET", "/api/artifacts/"+url.PathEscape(artifactID)+"/versions/"+url.PathEscape(versionID)+"/source", nil, &out)
}

// DownloadPage fetches one published file of a version as served at
// /artifacts/{id}/{vid}/{path}.
func (c *Client) DownloadPage(artifactID, versionID, name string) (io.ReadCloser, error) {
	segs := strings.Split(name, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	// The server redirects …/index.html to its directory: ask for that.
	if segs[len(segs)-1] == "index.html" {
		segs[len(segs)-1] = ""
	}
	req, err := http.NewRequest("GET", c.Host+"/artifacts/"+url.PathEscape(artifactID)+"/"+url.PathEscape(versionID)+"/"+strings.Join(segs, "/"), nil)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	// A private page answers an unauthenticated request with a redirect to
	// /login: report it instead of saving the login page.
	hc := *c.HTTP
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	c.noteToken(resp)
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", name, resp.Status)
	}
	return resp.Body, nil
}

// DBTable describes one table or view of a version's shared database.
type DBTable struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Rows    int64  `json:"rows"`
	Columns []struct {
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"columns"`
}

// DBTables describes a version's shared database.
func (c *Client) DBTables(artifactID, versionID string) ([]DBTable, error) {
	var out []DBTable
	return out, c.doJSON("GET", "/api/artifacts/"+url.PathEscape(artifactID)+"/versions/"+url.PathEscape(versionID)+"/db/tables", nil, &out)
}
