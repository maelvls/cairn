package server

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Published files are found by name, those whose text is read too.
func TestSearchFileNames(t *testing.T) {
	s, ts := testServer(t)
	admin, aid, _ := setupArtifact(t, ts.URL, true)
	v, err := s.store.LatestVersion(aid)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"budgets.csv", "vacances.pdf"} {
		if err := os.WriteFile(filepath.Join(s.layout.ContentDir(aid, v.ContentDir), name), []byte("a,b"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{"budgets", "vacances"} {
		var out searchResponse
		admin.mustDo("GET", "/api/search?q="+q, nil, &out, http.StatusOK)
		if len(out.Results) != 1 || out.Results[0].Match == nil || out.Results[0].Match.Where != "file" {
			t.Errorf("%q: %+v", q, out)
		}
	}
}

func TestSearch(t *testing.T) {
	_, ts := testServer(t)
	admin, aid, vid := setupArtifact(t, ts.URL, true)
	find := func(q string) (where, text string) {
		t.Helper()
		var out searchResponse
		admin.mustDo("GET", "/api/search?q="+url.QueryEscape(q), nil, &out, http.StatusOK)
		if len(out.Results) == 0 {
			return "", ""
		}
		if len(out.Results) != 1 || out.Results[0].ID != aid {
			t.Fatalf("%q: %+v", q, out)
		}
		if m := out.Results[0].Match; m != nil {
			for _, p := range m.Parts {
				text += p.Text
			}
			return m.Where, text
		}
		return "title", ""
	}
	expect := func(q, where string) {
		t.Helper()
		if got, _ := find(q); got != where {
			t.Errorf("%q found in %q, want %q", q, got, where)
		}
	}
	version := "/api/artifacts/" + aid + "/versions/" + vid

	// The database, and its later writes.
	expect("framboises", "")
	admin.mustDo("POST", version+"/db/query", map[string]any{"sql": `CREATE TABLE "my ""list""" (id INTEGER, item TEXT, pic BLOB)`}, nil, http.StatusOK)
	expect("framboises", "")
	admin.mustDo("POST", version+"/db/query", map[string]any{"sql": `INSERT INTO "my ""list""" VALUES (1, 'des framboises', x'00ff')`}, nil, http.StatusOK)
	expect("framboise", "data")

	// The last rows of a long table, and a table without rowid.
	for _, sql := range []string{
		"CREATE TABLE log (msg TEXT)",
		fmt.Sprintf("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < %d) INSERT INTO log SELECT 'ligne' FROM n", searchMaxRows+10),
		"INSERT INTO log VALUES ('une girouette')",
		"CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT) WITHOUT ROWID",
		"INSERT INTO kv VALUES ('a', 'un hippocampe')",
	} {
		admin.mustDo("POST", version+"/db/query", map[string]any{"sql": sql}, nil, http.StatusOK)
	}
	expect("girouette", "data")
	expect("hippocampe", "data")

	// Comments.
	admin.mustDo("POST", "/api/artifacts/"+aid+"/comments", map[string]any{"body": "the header is crooked"}, nil, http.StatusCreated)
	expect("crooked", "comment")

	// The same over MCP.
	var viaMCP struct {
		Artifacts []struct {
			Match struct{ Where, Text string } `json:"match"`
		} `json:"artifacts"`
	}
	callTool(t, admin, "search_artifacts", map[string]any{"query": "framboises"}, &viaMCP, false)
	if len(viaMCP.Artifacts) != 1 || viaMCP.Artifacts[0].Match.Where != "data" {
		t.Errorf("MCP: %+v", viaMCP)
	}

	// Links shared before a rename, and parts of a resource's value.
	admin.mustDo("PATCH", "/api/artifacts/"+aid, map[string]any{"slug": "first-name"}, nil, http.StatusOK)
	admin.mustDo("PATCH", "/api/artifacts/"+aid, map[string]any{"slug": "second"}, nil, http.StatusOK)
	expect(ts.URL+"/first-name/", "title")
	expect("https://other.example/first-name/", "")
	admin.mustDo("POST", "/api/artifacts/"+aid+"/resources", map[string]any{"type": "repo", "value": "git.example/maelstrom/pull/12"}, nil, http.StatusCreated)
	expect("maelstrom", "address")

	// The latest version's page replaces the previous one's.
	resp := uploadFile(t, admin, "/api/artifacts/"+aid+"/versions", "a.html", "<h1>Hello</h1><p>Zèbres à rayures</p>")
	resp.Body.Close()
	if where, text := find("zebre"); where != "page" || !strings.Contains(text, "Zèbres") {
		t.Errorf("page: %q %q", where, text)
	}
	expect("framboise", "") // the new version has its own, empty database

	// A text over the limit is searched up to it.
	resp = uploadFile(t, admin, "/api/artifacts/"+aid+"/versions", "a.html", "<p>Girafes</p>"+strings.Repeat("mot ", searchMaxText/4+1))
	resp.Body.Close()
	expect("girafe", "page")
	// So is a large file.
	resp = uploadFile(t, admin, "/api/artifacts/"+aid+"/versions", "a.html", "<p>Loutres</p><img src='data:"+strings.Repeat("A", searchMaxFile)+"'>")
	resp.Body.Close()
	expect("loutre", "page")
	resp = uploadFile(t, admin, "/api/artifacts/"+aid+"/versions", "a.html", "<p>Zèbres</p>")
	resp.Body.Close()

	admin.mustDo("GET", "/api/search?q=", nil, nil, http.StatusBadRequest)
	// Public or not, what is inside artifacts is not searchable anonymously.
	anon := &testClient{t: t, base: ts.URL}
	anon.mustDo("GET", "/api/search?q=hello", nil, nil, http.StatusUnauthorized)

	admin.mustDo("DELETE", "/api/artifacts/"+aid, nil, nil, http.StatusOK)
	expect("zebre", "")
}

// A database that could only be read in part is read again later, not at
// each search.
func TestSearchDataRetry(t *testing.T) {
	s, ts := testServer(t)
	admin, aid, vid := setupArtifact(t, ts.URL, true)
	admin.mustDo("POST", "/api/artifacts/"+aid+"/versions/"+vid+"/db/query", map[string]any{"sql": "CREATE TABLE t AS SELECT 'des framboises' AS x"}, nil, http.StatusOK)
	count := func() int {
		var out searchResponse
		admin.mustDo("GET", "/api/search?q=framboises", nil, &out, http.StatusOK)
		return len(out.Results)
	}
	partly := func(retry time.Time) {
		s.search.mu.Lock()
		defer s.search.mu.Unlock()
		s.search.data[vid] = dataText{writes: s.search.writeCount(vid), retry: retry}
	}
	partly(time.Now().Add(time.Hour))
	if n := count(); n != 0 {
		t.Errorf("read again at once: %d results", n)
	}
	partly(time.Now().Add(-time.Second))
	if n := count(); n != 1 {
		t.Errorf("not read again: %d results", n)
	}
}
