package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aloisdeniel/cairn/internal/server/web"
	"github.com/aloisdeniel/cairn/internal/store"
)

// pageAuth gates artifact page loads: public artifacts are open, private ones
// redirect browsers to the login page.
func (s *Server) pageAuth(w http.ResponseWriter, r *http.Request, a *store.Artifact) bool {
	if s.canRead(r, a) {
		return true
	}
	next := url.QueryEscape(r.URL.RequestURI())
	http.Redirect(w, r, "/login?next="+next, http.StatusFound)
	return false
}

func artifactPageHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Allow embedding only by our own shell frame.
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
}

// resolvePageArtifact resolves the {id} segment for page routes (artifact id
// or resource reference), writing plain-text errors.
func (s *Server) resolvePageArtifact(w http.ResponseWriter, r *http.Request) *store.Artifact {
	a, err := s.resolveArtifactRef(r.PathValue("id"))
	if err != nil {
		var ambiguous errAmbiguousResource
		if errors.As(err, &ambiguous) {
			http.Error(w, ambiguous.Error(), http.StatusConflict)
			return nil
		}
		http.NotFound(w, r)
		return nil
	}
	return a
}

// handleArtifactRedirect sends /artifacts/{id} to /artifacts/{id}/latest/:
// a trailing-slash base URL so relative assets resolve, and one that keeps
// following new versions, so the address a visitor copies never goes stale.
// The {id} may be a resource reference (e.g. a Claude session id); the
// redirect canonicalizes it to the artifact id.
func (s *Server) handleArtifactRedirect(w http.ResponseWriter, r *http.Request) {
	a := s.resolvePageArtifact(w, r)
	if a == nil {
		return
	}
	if !s.pageAuth(w, r, a) {
		return
	}
	if _, err := s.store.LatestVersion(a.ID); err != nil {
		writeNoVersion(w, err)
		return
	}
	http.Redirect(w, r, latestPageURL(a, "", r.URL.RawQuery), http.StatusFound)
}

// latestPageURL is the address of an artifact's latest version, rest being
// an escaped path inside it: /{slug}/rest when the artifact has a slug, else
// /artifacts/{id}/latest/rest.
func latestPageURL(a *store.Artifact, rest, rawQuery string) string {
	u := "/artifacts/" + a.ID + "/" + latestVersionAlias + "/" + rest
	if a.Slug != "" {
		u = "/" + a.Slug + "/" + rest
	}
	if rawQuery != "" {
		u += "?" + rawQuery
	}
	return u
}

// writeNoVersion reports a failed latest-version lookup on a page route.
func writeNoVersion(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "this artifact has no versions yet", http.StatusNotFound)
		return
	}
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// handleVersionPage serves the files of one version. The path shape is
// /artifacts/{id}/{vid}/{path...} — a trailing-slash canonical base URL, so
// relative routing inside the SPA needs no rewriting at all. A {vid} of
// "latest" serves the newest version in place (no redirect to its id).
func (s *Server) handleVersionPage(w http.ResponseWriter, r *http.Request) {
	a := s.resolvePageArtifact(w, r)
	if a == nil {
		return
	}
	if !s.pageAuth(w, r, a) {
		return
	}
	ref := r.PathValue("vid")
	if ref == latestVersionAlias && a.Slug != "" {
		// The latest version of an artifact with a slug lives at /{slug}/:
		// older links (by id or earlier slug) move there. Pinned version
		// URLs stay as they are.
		parts := strings.SplitN(r.URL.EscapedPath(), "/", 5) // "", artifacts, id, latest, rest
		rest := ""
		if len(parts) == 5 {
			rest = parts[4]
		}
		http.Redirect(w, r, latestPageURL(a, rest, r.URL.RawQuery), http.StatusFound)
		return
	}
	v, err := s.versionByRef(a.ID, ref)
	if err != nil {
		if ref == latestVersionAlias {
			writeNoVersion(w, err)
			return
		}
		http.NotFound(w, r)
		return
	}
	if ref == latestVersionAlias {
		// The same URL serves different content after each push: always
		// revalidate (the ETag below makes that a cheap 304 when unchanged).
		w.Header().Set("Cache-Control", "no-cache")
	}
	rel := r.PathValue("path")
	artifactPageHeaders(w)
	s.serveVersionFile(w, r, a, v, rel, false)
}

// serveContentFile serves one file of a version's content dir. A content dir
// is immutable and unique per upload, so it makes an exact validator: file
// mtimes cannot be trusted across versions (deleting the newest version makes
// "latest" point at older files, which If-Modified-Since would call fresh).
func serveContentFile(w http.ResponseWriter, r *http.Request, v *store.Version, name string) {
	sum := sha256.Sum256([]byte(v.ContentDir))
	w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:8])+`"`)
	http.ServeFile(w, r, name)
}

// handleVersionNoSlash canonicalizes /artifacts/{id}/{vid} (no trailing
// slash) so relative asset paths resolve inside the version.
func (s *Server) handleVersionNoSlash(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, r.URL.Path+"/", http.StatusMovedPermanently)
}

// serveVersionFile serves one file of a version. onSlug is set when the page
// is served under /{slug}/ rather than /artifacts/{id}/{vid}/: HTML pages
// then carry the artifact id in a <meta> tag (cairn.js cannot read it from
// the path), and cairn.js is always Cairn's own, which knows that tag.
func (s *Server) serveVersionFile(w http.ResponseWriter, r *http.Request, a *store.Artifact, v *store.Version, rel string, onSlug bool) {
	root := s.layout.ContentDir(a.ID, v.ContentDir)
	clean, ok := cleanRequestPath(rel)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if clean == "" {
		clean = "index.html"
	}
	// cairn.js is always available inside a version's URL space so artifacts
	// can load it with a relative <script src="./cairn.js"> that also works
	// when the directory is opened locally (drop the file next to index.html).
	if clean == "cairn.js" {
		if _, err := os.Stat(filepath.Join(root, "cairn.js")); err != nil || onSlug {
			s.serveCairnJS(w, r)
			return
		}
	}
	target := filepath.Join(root, filepath.FromSlash(clean))
	st, err := os.Stat(target)
	if err == nil && st.IsDir() {
		idx := filepath.Join(target, "index.html")
		if _, ierr := os.Stat(idx); ierr == nil {
			// Directories need a trailing slash for relative resolution.
			if !strings.HasSuffix(r.URL.Path, "/") {
				http.Redirect(w, r, r.URL.Path+"/", http.StatusMovedPermanently)
				return
			}
			target, st, err = idx, nil, nil
			if st, err = os.Stat(idx); err != nil {
				http.NotFound(w, r)
				return
			}
		} else {
			http.NotFound(w, r)
			return
		}
	}
	if err != nil {
		// SPA fallback: extension-less paths negotiated as HTML get
		// index.html; real assets 404 so missing files fail loudly.
		if path.Ext(clean) == "" && acceptsHTML(r) {
			serveVersionContent(w, r, a, v, filepath.Join(root, "index.html"), onSlug)
			return
		}
		http.NotFound(w, r)
		return
	}
	if !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	// Defense in depth: never follow a path that escapes the version dir.
	if resolved, err := filepath.EvalSymlinks(target); err != nil || !strings.HasPrefix(resolved+string(filepath.Separator), mustEval(root)+string(filepath.Separator)) {
		http.NotFound(w, r)
		return
	}
	serveVersionContent(w, r, a, v, target, onSlug)
}

// serveVersionContent is serveContentFile, plus the page tag of a slug page.
func serveVersionContent(w http.ResponseWriter, r *http.Request, a *store.Artifact, v *store.Version, name string, onSlug bool) {
	ext := strings.ToLower(filepath.Ext(name))
	if !onSlug || (ext != ".html" && ext != ".htm") {
		serveContentFile(w, r, v, name)
		return
	}
	b, err := os.ReadFile(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	sum := sha256.Sum256([]byte(v.ContentDir + "\x00" + a.ID))
	w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:8])+`"`)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(injectPageMeta(b, a.ID, v.ID)))
}

// pageTopTags are the tags injectPageMeta inserts after, in order of choice.
var pageTopTags = []*regexp.Regexp{
	regexp.MustCompile(`(?i)<head(?:\s[^>]*)?>`),
	regexp.MustCompile(`(?i)<html(?:\s[^>]*)?>`),
	regexp.MustCompile(`(?i)<!doctype[^>]*>`),
}

// firstScript finds the first script tag: the meta tags must come before it.
var firstScript = regexp.MustCompile(`(?i)<script[\s>]`)

// injectPageMeta puts <meta name="cairn:artifact"> and <meta
// name="cairn:version"> at the top of an HTML page, ahead of any script:
// right after <head>, else after <html>, else after the doctype, else first,
// and in any case before the first <script>.
// The version is the one actually served, so cairn.js talks to the version
// the page came from even if a push lands before it would have pinned one.
func injectPageMeta(page []byte, artifactID, versionID string) []byte {
	tag := []byte(`<meta name="cairn:artifact" content="` + html.EscapeString(artifactID) +
		`"><meta name="cairn:version" content="` + html.EscapeString(versionID) + `">`)
	at := 0
	for _, re := range pageTopTags {
		if loc := re.FindIndex(page); loc != nil {
			at = loc[1]
			break
		}
	}
	// A script ahead of that point (e.g. before <head>) would run before
	// the tags exist: put them in front of it instead.
	if loc := firstScript.FindIndex(page); loc != nil && loc[0] < at {
		at = loc[0]
	}
	out := make([]byte, 0, len(page)+len(tag))
	out = append(out, page[:at]...)
	out = append(out, tag...)
	return append(out, page[at:]...)
}

func mustEval(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func acceptsHTML(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

// Viewer: /shared/{id}[/{vid}] frames the fullscreen page with a toolbar
// and a side panel (details and versions, comments, data, source). Without
// {vid} it follows the latest version, switching as new ones are published.

type shellData struct {
	Artifact *store.Artifact
	Version  *store.Version
	Boot     map[string]any // the page script's initial state
}

// pageUser is what Cairn's pages know about the signed-in user.
func pageUser(u *store.User) map[string]any {
	if u == nil {
		return nil
	}
	return map[string]any{"id": u.ID, "name": u.Name, "email": u.Email, "isAdmin": u.IsAdmin}
}

func (s *Server) handleShared(w http.ResponseWriter, r *http.Request) {
	a := s.resolvePageArtifact(w, r)
	if a == nil {
		return
	}
	if !s.pageAuth(w, r, a) {
		return
	}
	versions, err := s.store.ListVersions(a.ID)
	if err != nil || len(versions) == 0 {
		http.Error(w, "this artifact has no versions yet", http.StatusNotFound)
		return
	}
	current := versions[0]
	// Following the latest version: no {vid}, or the "latest" alias spelled
	// out. A version picked explicitly stays pinned.
	vid := r.PathValue("vid")
	follow := vid == "" || vid == latestVersionAlias
	if !follow {
		found := false
		for _, v := range versions {
			if v.ID == vid {
				current, found = v, true
				break
			}
		}
		if !found {
			http.NotFound(w, r)
			return
		}
	}
	u, _ := s.currentUser(r)
	a = s.withResources(a)
	boot := map[string]any{
		"artifact": a,
		"version":  current,
		"versions": versions,
		"follow":   follow,
		"user":     pageUser(u),
		"pinned":   u != nil && s.store.IsPinned(u.ID, a.ID),
	}
	data := shellData{Artifact: a, Version: current, Boot: boot}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err := s.templates().ExecuteTemplate(w, "shell.html", data); err != nil {
		s.log.Error("render shell", "err", err)
	}
}

// Login / logout pages

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	// Already logged in? Straight through.
	if u, err := s.currentUser(r); err == nil && u != nil {
		http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusFound)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err := s.templates().ExecuteTemplate(w, "login.html", map[string]any{
		"Next":   safeNext(r.URL.Query().Get("next")),
		"Google": s.googleEnabled(),
	}); err != nil {
		s.log.Error("render login", "err", err)
	}
}

func (s *Server) handleLogoutPage(w http.ResponseWriter, r *http.Request) {
	s.clearSessionCookie(w)
	http.Redirect(w, r, "/login", http.StatusFound)
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		s.handleSlug(w, r)
		return
	}
	u, err := s.currentUser(r)
	if err != nil || u == nil {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	// The gallery: every signed-in user's home, admin or not.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err := s.templates().ExecuteTemplate(w, "gallery.html", map[string]any{
		"User": u,
		"Boot": map[string]any{"user": pageUser(u), "mcpUrl": s.mcpResource()},
	}); err != nil {
		s.log.Error("render gallery", "err", err)
	}
}

// serveUIAsset serves the stylesheet and helpers Cairn's pages share.
func (s *Server) serveUIAsset(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	data, err := web.UI.ReadFile(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	switch path.Ext(name) {
	case ".css":
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case ".js":
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if name == "html2canvas.min.js" {
		// Vendored at a fixed version: it only changes with Cairn itself.
		w.Header().Set("Cache-Control", "public, max-age=604800")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	w.Write(data)
}

// handleAdminPage serves the admin UI; the page itself talks to the JSON
// APIs. Anonymous visitors are sent to login, non-admins get a 403.
func (s *Server) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	u, err := s.currentUser(r)
	if err != nil || u == nil {
		http.Redirect(w, r, "/login?next=/admin", http.StatusFound)
		return
	}
	if !u.IsAdmin {
		http.Error(w, "admin access required", http.StatusForbidden)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err := s.templates().ExecuteTemplate(w, "admin.html", map[string]any{
		"Google": s.googleEnabled(),
	}); err != nil {
		s.log.Error("render admin", "err", err)
	}
}

func (s *Server) serveCairnJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(web.CairnJS)
}

// templates parses the embedded HTML templates once.
func (s *Server) templates() *template.Template {
	s.tmplOnce.Do(func() {
		s.tmpl = template.Must(template.ParseFS(web.Templates, "*.html"))
	})
	return s.tmpl
}

// handleSlug serves an artifact's short address: /{slug}/[{path...}] is its
// latest version, served in place like /artifacts/{id}/latest/ (which, like
// /artifacts/{id}, redirects here once the artifact has a slug). An earlier
// slug redirects to the current one, path and query kept; with no current
// slug, to /artifacts/{id}/latest/. Only slugs are looked up here (not ids
// or resources): the root namespace belongs to slugs.
func (s *Server) handleSlug(w http.ResponseWriter, r *http.Request) {
	slug, rest, hasSlash := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	if store.ValidateSlug(slug) != nil {
		http.NotFound(w, r)
		return
	}
	a, err := s.store.ArtifactBySlug(slug)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// Check access before redirecting, so the id or current slug of a
	// private artifact is not shown to visitors who are not signed in.
	if !s.pageAuth(w, r, a) {
		return
	}
	if a.Slug != slug {
		http.Redirect(w, r, latestPageURL(a, rest, r.URL.RawQuery), http.StatusFound)
		return
	}
	v, err := s.store.LatestVersion(a.ID)
	if err != nil {
		writeNoVersion(w, err)
		return
	}
	if !hasSlash {
		// A trailing slash, so relative asset paths resolve inside the page.
		target := "/" + slug + "/"
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusFound)
		return
	}
	// Same URL, new content after each push: always revalidate.
	w.Header().Set("Cache-Control", "no-cache")
	artifactPageHeaders(w)
	s.serveVersionFile(w, r, a, v, strings.TrimPrefix(r.URL.Path, "/"+slug+"/"), true)
}
