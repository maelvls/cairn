package server

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/aloisdeniel/cairn/internal/store"
)

func setSlugReq(c *testClient, aid string, slug string) (*http.Response, store.Artifact) {
	var a store.Artifact
	resp := c.do("PATCH", "/api/artifacts/"+aid, map[string]any{"slug": slug}, &a)
	return resp, a
}

// A slug gives an artifact a short address, served in place. Addresses by
// id and earlier slugs redirect to the current slug.
func TestSlugShortAddress(t *testing.T) {
	_, ts := testServer(t)
	admin, aid, vid := setupArtifact(t, ts.URL, true)

	resp, a := setSlugReq(admin, aid, "plan-garage")
	if resp.StatusCode != http.StatusOK || a.Slug != "plan-garage" {
		t.Fatalf("set slug: %d %+v", resp.StatusCode, a)
	}
	// Other fields are left alone by a slug-only PATCH.
	if a.Name != "site" || !a.Public {
		t.Errorf("slug PATCH changed other fields: %+v", a)
	}

	wantLoc := func(path, loc string) {
		t.Helper()
		resp := get(t, ts.URL+path, "", "text/html")
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != loc {
			t.Errorf("GET %s: %d %q, want 302 %q", path, resp.StatusCode, resp.Header.Get("Location"), loc)
		}
	}
	wantPage := func(path, contains string) {
		t.Helper()
		resp := get(t, ts.URL+path, "", "text/html")
		b := body(t, resp)
		if resp.StatusCode != http.StatusOK || !strings.Contains(b, contains) {
			t.Errorf("GET %s: %d, want 200 with %q, got %.200q", path, resp.StatusCode, contains, b)
		}
	}

	// The current slug serves the latest version in place, tagged so
	// cairn.js knows the artifact; assets, sub pages and SPA routes too.
	meta := `<meta name="cairn:artifact" content="` + aid + `"><meta name="cairn:version" content="` + vid + `">`
	wantPage("/plan-garage/", meta+"<h1>hello v1</h1>")
	wantPage("/plan-garage/sub/", "sub page")
	wantPage("/plan-garage/some/route", "hello v1")
	wantPage("/plan-garage/app.js", "console.log('app')")
	wantPage("/plan-garage/cairn.js", "cairn:artifact")
	resp = get(t, ts.URL+"/plan-garage/", "", "text/html")
	resp.Body.Close()
	if cc := resp.Header.Get("Cache-Control"); cc != "no-cache" || resp.Header.Get("ETag") == "" {
		t.Errorf("slug page headers: Cache-Control %q ETag %q", cc, resp.Header.Get("ETag"))
	}
	resp = get(t, ts.URL+"/plan-garage?x=1", "", "text/html")
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/plan-garage/?x=1" {
		t.Errorf("slug without slash: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Addresses by id move to the slug; pinned versions stay put.
	wantLoc("/artifacts/"+aid, "/plan-garage/")
	wantLoc("/artifacts/"+aid+"/latest/", "/plan-garage/")
	wantLoc("/artifacts/"+aid+"/latest/sub/?x=1", "/plan-garage/sub/?x=1")
	wantPage("/artifacts/"+aid+"/"+vid+"/", "hello v1")

	// Rename: the old slug and the id addresses lead to the new slug.
	resp, a = setSlugReq(admin, aid, "garage")
	if resp.StatusCode != http.StatusOK || a.Slug != "garage" {
		t.Fatalf("rename slug: %d %+v", resp.StatusCode, a)
	}
	wantPage("/garage/", "hello v1")
	wantLoc("/plan-garage/", "/garage/")
	wantLoc("/plan-garage", "/garage/")
	wantLoc("/plan-garage/sub/?x=1", "/garage/sub/?x=1")
	wantLoc("/artifacts/"+aid+"/latest/", "/garage/")
	wantLoc("/artifacts/plan-garage/latest/", "/garage/")

	// Slugs work as {id} references in the API.
	var got store.Artifact
	admin.mustDo("GET", "/api/artifacts/plan-garage", nil, &got, http.StatusOK)
	if got.ID != aid || got.Slug != "garage" || strings.Join(got.Slugs, ",") != "plan-garage,garage" {
		t.Errorf("artifact by old slug: %+v", got)
	}

	// Going back to an earlier slug of the same artifact is fine.
	if resp, a = setSlugReq(admin, aid, "plan-garage"); resp.StatusCode != http.StatusOK || a.Slug != "plan-garage" {
		t.Errorf("reuse own slug: %d %+v", resp.StatusCode, a)
	}
	wantLoc("/garage/", "/plan-garage/")

	// Without a current slug, earlier ones lead back to the id address,
	// which is served in place again.
	if resp, a = setSlugReq(admin, aid, ""); resp.StatusCode != http.StatusOK || a.Slug != "" {
		t.Errorf("clear slug: %d %+v", resp.StatusCode, a)
	}
	wantLoc("/garage/sub/", "/artifacts/"+aid+"/latest/sub/")
	wantPage("/artifacts/"+aid+"/latest/", "hello v1")
	wantLoc("/artifacts/"+aid, "/artifacts/"+aid+"/latest/")

	// Unknown slugs and non-slug paths are 404s.
	for _, p := range []string{"/nope", "/favicon.ico", "/Plan-Garage"} {
		resp := get(t, ts.URL+p, "", "text/html")
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", p, resp.StatusCode)
		}
	}
}

func TestInjectPageMeta(t *testing.T) {
	tag := `<meta name="cairn:artifact" content="A"><meta name="cairn:version" content="V">`
	for in, want := range map[string]string{
		"<!DOCTYPE html><html lang=fr><head><title>x</title>": "<!DOCTYPE html><html lang=fr><head>" + tag + "<title>x</title>",
		"<!doctype html><header>no head</header>":             "<!doctype html>" + tag + "<header>no head</header>",
		"<HTML><body>":  "<HTML>" + tag + "<body>",
		"<h1>bare</h1>": tag + "<h1>bare</h1>",
		"<html><script src=cairn.js></script><head>": "<html>" + tag + "<script src=cairn.js></script><head>",
		// Comments, attribute values and raw text are not tags.
		`<!-- Example: <script src="cairn.js"></script> --><head><script src=cairn.js></script>`: `<!-- Example: <script src="cairn.js"></script> --><head>` + tag + `<script src=cairn.js></script>`,
		`<!doctype html><!-- <head> --><html data-x="<head>"><head>`:                             `<!doctype html><!-- <head> --><html data-x="<head>"><head>` + tag,
		`<html><title><head></title><HEAD class='a>b'><script>`:                                  `<html><title><head></title><HEAD class='a>b'>` + tag + `<script>`,
		`<!DOCTYPE html><body><p>x</p>`:                                                          `<!DOCTYPE html>` + tag + `<body><p>x</p>`,
		"<!-- unclosed <head>":                                                                   tag + "<!-- unclosed <head>",
	} {
		if got := string(injectPageMeta([]byte(in), "A", "V")); got != want {
			t.Errorf("inject %q:\n got %q\nwant %q", in, got, want)
		}
	}
}

// A slug, current or past, belongs to its artifact: another artifact cannot
// take it, and bad shapes are refused.
func TestSlugConflictsAndValidation(t *testing.T) {
	_, ts := testServer(t)
	admin, aid, _ := setupArtifact(t, ts.URL, true)
	other := createArtifact(t, admin, "other", true)

	admin.mustDo("PATCH", "/api/artifacts/"+aid, map[string]any{"slug": "first"}, nil, http.StatusOK)
	admin.mustDo("PATCH", "/api/artifacts/"+aid, map[string]any{"slug": "second"}, nil, http.StatusOK)
	for _, sl := range []string{"first", "second"} {
		if resp, _ := setSlugReq(admin, other, sl); resp.StatusCode != http.StatusConflict {
			t.Errorf("take %q from another artifact: %d, want 409", sl, resp.StatusCode)
		}
	}
	admin.mustDo("POST", "/api/artifacts", map[string]any{"name": "third", "slug": "first"}, nil, http.StatusConflict)

	// A PATCH whose slug is refused changes nothing else either.
	admin.mustDo("PATCH", "/api/artifacts/"+other, map[string]any{"name": "renamed", "public": false, "slug": "first"}, nil, http.StatusConflict)
	var still store.Artifact
	admin.mustDo("GET", "/api/artifacts/"+other, nil, &still, http.StatusOK)
	if still.Name != "other" || !still.Public || still.Slug != "" {
		t.Errorf("refused PATCH changed the artifact: %+v", still)
	}

	for _, sl := range []string{"Plan", "-a", "a-", "a_b", "api", "artifacts", "latest", "a/b", strings.Repeat("a", 65), "697ba01e-ac60-4494-b35d-3b8ef34b4b66"} {
		if resp, _ := setSlugReq(admin, other, sl); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("slug %q: %d, want 400", sl, resp.StatusCode)
		}
	}

	// Create with a slug.
	var created store.Artifact
	admin.mustDo("POST", "/api/artifacts", map[string]any{"name": "fourth", "slug": "fourth"}, &created, http.StatusCreated)
	if created.Slug != "fourth" {
		t.Errorf("create with slug: %+v", created)
	}

	// Deleting the artifact frees its slugs.
	admin.mustDo("DELETE", "/api/artifacts/"+aid, nil, nil, http.StatusOK)
	if resp, _ := setSlugReq(admin, other, "first"); resp.StatusCode != http.StatusOK {
		t.Errorf("slug of a deleted artifact: %d, want 200", resp.StatusCode)
	}
}

// The short address of a private artifact sends anonymous visitors to the
// login page without revealing the artifact's id, and the id address does
// not reveal the slug.
func TestSlugPrivateArtifact(t *testing.T) {
	_, ts := testServer(t)
	admin, aid, _ := setupArtifact(t, ts.URL, false)
	admin.mustDo("PATCH", "/api/artifacts/"+aid, map[string]any{"slug": "secret"}, nil, http.StatusOK)

	resp := get(t, ts.URL+"/secret", "", "text/html")
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "/login") || strings.Contains(loc, aid) {
		t.Errorf("anonymous private slug: %d %q", resp.StatusCode, loc)
	}
	resp = get(t, ts.URL+"/secret/", admin.token, "text/html")
	if b := body(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(b, "hello v1") {
		t.Errorf("signed-in private slug: %d", resp.StatusCode)
	}
	// Anonymous visitors of the id address are not told the slug either.
	resp = get(t, ts.URL+"/artifacts/"+aid+"/latest/", "", "text/html")
	resp.Body.Close()
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, "/login") || strings.Contains(loc, "secret") {
		t.Errorf("anonymous private id address: %d %q", resp.StatusCode, loc)
	}
}

// Cairn's own cairn.js is never taken for one from before slugs.
func TestIsOldCairnJS(t *testing.T) {
	b, err := os.ReadFile("web/cairn.js")
	if err != nil {
		t.Fatal(err)
	}
	if isOldCairnJS(b) {
		t.Error("web/cairn.js taken for an old copy")
	}
}

// A version that bundles a cairn.js from before slugs (it reads the
// artifact from the path only) stays at /artifacts/{id}/latest/: the slug
// redirects there instead of serving it. A copy at the root does not count,
// since Cairn serves its own ./cairn.js under a slug.
func TestSlugOldCairnJS(t *testing.T) {
	_, ts := testServer(t)
	admin, aid, _ := setupArtifact(t, ts.URL, true)
	admin.mustDo("PATCH", "/api/artifacts/"+aid, map[string]any{"slug": "old-lib"}, nil, http.StatusOK)
	admin.mustDo("PATCH", "/api/artifacts/"+aid, map[string]any{"slug": "vieux"}, nil, http.StatusOK)

	oldLib := "var artifactId = isRemote ? match[1] : 'debug-artifact';"
	push := func(files map[string]string) {
		t.Helper()
		resp := admin.upload("POST", "/api/artifacts/"+aid+"/versions", zipFrom(t, files), map[string]string{"name": "v"})
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("push: %d", resp.StatusCode)
		}
	}
	loc := func(path string) string {
		t.Helper()
		resp := get(t, ts.URL+path, "", "text/html")
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			return fmt.Sprint(resp.StatusCode)
		}
		return resp.Header.Get("Location")
	}
	idURL := "/artifacts/" + aid + "/latest/"

	for name, files := range map[string]map[string]string{
		"old copy in lib/": {"index.html": "<h1>v2</h1><script src=lib/cairn.js></script>", "lib/cairn.js": oldLib},
		"old copy inlined": {"index.html": "<h1>v2</h1><script>" + oldLib + "</script>"},
	} {
		push(files)
		if got := loc("/vieux/sub/?x=1"); got != idURL+"sub/?x=1" {
			t.Errorf("%s: slug: %q, want %q", name, got, idURL+"sub/?x=1")
		}
		if got := loc("/old-lib/"); got != idURL {
			t.Errorf("%s: earlier slug: %q, want %q", name, got, idURL)
		}
		if got := loc("/artifacts/" + aid); got != idURL {
			t.Errorf("%s: id: %q, want %q", name, got, idURL)
		}
		resp := get(t, ts.URL+idURL, "", "text/html")
		if b := body(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(b, "v2") {
			t.Errorf("%s: %s: %d %.100q", name, idURL, resp.StatusCode, b)
		}
	}

	// A current cairn.js, or an old one at the root: the slug serves it.
	for name, files := range map[string]map[string]string{
		"current copy":     {"index.html": "<h1>v3</h1>", "lib/cairn.js": oldLib + `document.querySelector('meta[name="cairn:' + n + '"]')`},
		"old copy at root": {"index.html": "<h1>v3</h1><script src=cairn.js></script>", "cairn.js": oldLib},
	} {
		push(files)
		if got := loc(idURL); got != "/vieux/" {
			t.Errorf("%s: %s: %q, want /vieux/", name, idURL, got)
		}
		resp := get(t, ts.URL+"/vieux/", "", "text/html")
		if b := body(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(b, "v3") {
			t.Errorf("%s: /vieux/: %d %.100q", name, resp.StatusCode, b)
		}
	}
}
