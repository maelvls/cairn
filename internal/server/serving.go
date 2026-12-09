package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"html"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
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
	v, err := s.store.LatestVersion(a.ID)
	if err != nil {
		writeNoVersion(w, err)
		return
	}
	http.Redirect(w, r, s.latestURL(a, v, "", r.URL.RawQuery), http.StatusFound)
}

// latestURL is latestPageURL for an artifact whose latest version is v (nil
// when unknown): a version that bundles a cairn.js from before slugs stays
// at /artifacts/{id}/latest/, the only address that copy understands.
func (s *Server) latestURL(a *store.Artifact, v *store.Version, rest, rawQuery string) string {
	if a.Slug != "" && v != nil && s.bundlesOldCairnJS(a, v) {
		bare := *a
		bare.Slug = ""
		a = &bare
	}
	return latestPageURL(a, rest, rawQuery)
}

// bundlesOldCairnJS reports whether a version carries its own copy of
// cairn.js written before slugs, in a .js file or inlined in a page. Such a
// copy finds the artifact in the path only (/artifacts/{id}/{vid}/): under
// /{slug}/ it would ignore <meta name="cairn:artifact"> and fall back to its
// local debug backend. The copy at the root, ./cairn.js, does not count:
// under a slug Cairn serves its own in its place. The answer is cached by
// content dir, which never changes once written.
func (s *Server) bundlesOldCairnJS(a *store.Artifact, v *store.Version) bool {
	root := s.layout.ContentDir(a.ID, v.ContentDir)
	if old, ok := s.oldCairnJS.Load(root); ok {
		return old.(bool)
	}
	old := false
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || old {
			return nil
		}
		if rel, _ := filepath.Rel(root, p); rel == "cairn.js" {
			return nil
		}
		switch strings.ToLower(filepath.Ext(p)) {
		case ".js", ".mjs", ".html", ".htm":
		default:
			return nil
		}
		if info, err := d.Info(); err != nil || info.Size() > 8<<20 {
			return nil
		}
		b, err := os.ReadFile(p)
		if err == nil && isOldCairnJS(b) {
			old = true
			return fs.SkipAll
		}
		return nil
	})
	s.oldCairnJS.Store(root, old)
	return old
}

// isOldCairnJS tells a cairn.js from before slugs: it has the debug
// fallback ('debug-artifact') but never looks for the cairn: meta tags. Both
// strings are literals, so they survive minification.
func isOldCairnJS(b []byte) bool {
	return bytes.Contains(b, []byte("'debug-artifact'")) && !bytes.Contains(b, []byte(`name="cairn:`))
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
	v, err := s.versionByRef(a.ID, ref)
	if err != nil {
		if ref == latestVersionAlias {
			writeNoVersion(w, err)
			return
		}
		http.NotFound(w, r)
		return
	}
	if ref == latestVersionAlias && a.Slug != "" && !s.bundlesOldCairnJS(a, v) {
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

// injectPageMeta puts <meta name="cairn:artifact"> and <meta
// name="cairn:version"> at the top of an HTML page, ahead of any script:
// right after <head>, else after <html>, else after the doctype, else first,
// and in any case before the first <script>.
// The version is the one actually served, so cairn.js talks to the version
// the page came from even if a push lands before it would have pinned one.
func injectPageMeta(page []byte, artifactID, versionID string) []byte {
	tag := []byte(`<meta name="cairn:artifact" content="` + html.EscapeString(artifactID) +
		`"><meta name="cairn:version" content="` + html.EscapeString(versionID) + `">`)
	at := metaInsertPoint(page)
	out := make([]byte, 0, len(page)+len(tag))
	out = append(out, page[:at]...)
	out = append(out, tag...)
	return append(out, page[at:]...)
}

// metaInsertPoint is where injectPageMeta puts its tags. It reads tags the
// way a browser would, enough to skip what is not a tag: comments (an
// example <script> or <head> in one must not swallow the meta tags),
// quoted attribute values, and the text of raw-text elements (<script>,
// <style>, <textarea>, <title>…). It stops at <head> or at the first
// <script>, whichever comes first.
func metaInsertPoint(page []byte) int {
	htmlEnd, doctype := -1, -1
	i := 0
	for i < len(page) {
		lt := bytes.IndexByte(page[i:], '<')
		if lt < 0 {
			break
		}
		i += lt
		rest := page[i:]
		switch {
		case bytes.HasPrefix(rest, []byte("<!--")):
			end := bytes.Index(rest[4:], []byte("-->"))
			if end < 0 {
				i = len(page)
			} else {
				i += 4 + end + 3
			}
			continue
		case len(rest) > 1 && (rest[1] == '!' || rest[1] == '?'):
			// Doctype or another declaration: up to the next '>'.
			end := bytes.IndexByte(rest, '>')
			if end < 0 {
				i = len(page)
				continue
			}
			if doctype < 0 && len(rest) >= 9 && strings.EqualFold(string(rest[2:9]), "doctype") {
				doctype = i + end + 1
			}
			i += end + 1
			continue
		case len(rest) > 1 && rest[1] == '/':
			end := bytes.IndexByte(rest, '>')
			if end < 0 {
				i = len(page)
				continue
			}
			i += end + 1
			continue
		case len(rest) < 2 || !isASCIILetter(rest[1]):
			i++ // a lone '<' in text
			continue
		}
		name, end := scanStartTag(rest)
		switch name {
		case "script":
			// The tags must exist before the first script runs.
			if htmlEnd >= 0 {
				return htmlEnd
			}
			if doctype >= 0 {
				return doctype
			}
			return 0
		case "head":
			// Right after <head>: a later script comes after the tags.
			return i + end
		case "html":
			if htmlEnd < 0 {
				htmlEnd = i + end
			}
		}
		i += end
		if rawTextElements[name] {
			closer := []byte("</" + name)
			j := indexFold(page[i:], closer)
			if j < 0 {
				break
			}
			i += j
		}
	}
	switch {
	case htmlEnd >= 0:
		return htmlEnd
	case doctype >= 0:
		return doctype
	}
	return 0
}

// rawTextElements hold text, not tags, up to their closing tag.
var rawTextElements = map[string]bool{
	"script": true, "style": true, "textarea": true, "title": true,
	"xmp": true, "iframe": true, "noembed": true, "noframes": true, "plaintext": true,
}

// scanStartTag reads the start tag at the beginning of b ("<name ...>"),
// quoted attribute values included, and returns its lowercased name and its
// length (all of b when it is not closed).
func scanStartTag(b []byte) (name string, n int) {
	j := 1
	for j < len(b) && !isTagNameEnd(b[j]) {
		j++
	}
	name = strings.ToLower(string(b[1:j]))
	var quote byte
	for ; j < len(b); j++ {
		c := b[j]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			// A quote only opens a value right after '=' (spaces allowed).
			k := j - 1
			for k > 0 && isHTMLSpace(b[k]) {
				k--
			}
			if b[k] == '=' {
				quote = c
			}
		case c == '>':
			return name, j + 1
		}
	}
	return name, len(b)
}

func isASCIILetter(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }
func isHTMLSpace(c byte) bool   { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }
func isTagNameEnd(c byte) bool  { return isHTMLSpace(c) || c == '>' || c == '/' }

// indexFold is bytes.Index, ASCII case-insensitive.
func indexFold(s, sep []byte) int {
	for i := 0; i+len(sep) <= len(s); i++ {
		if bytes.EqualFold(s[i:i+len(sep)], sep) {
			return i
		}
	}
	return -1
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
	v, err := s.store.LatestVersion(a.ID)
	if a.Slug != slug {
		// An earlier slug, versions or not.
		if err != nil {
			v = nil
		}
		http.Redirect(w, r, s.latestURL(a, v, rest, r.URL.RawQuery), http.StatusFound)
		return
	}
	if err != nil {
		writeNoVersion(w, err)
		return
	}
	if s.bundlesOldCairnJS(a, v) {
		// Its own cairn.js only understands /artifacts/{id}/latest/.
		http.Redirect(w, r, s.latestURL(a, v, rest, r.URL.RawQuery), http.StatusFound)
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
