package server

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aloisdeniel/cairn/internal/search"
	"github.com/aloisdeniel/cairn/internal/store"
	"github.com/aloisdeniel/cairn/internal/versiondb"
)

// searchIndex caches the text of each artifact's latest version, the slow
// part of a search; titles and comments are read at each search. Nothing is
// stored: content dirs are immutable, so a new one is the only sign needed,
// and database writes all go through the version DB manager, whose hook calls
// dataChanged.
type searchIndex struct {
	mu      sync.Mutex // held while text is read, which can take a while
	content map[string]contentText
	data    map[string]dataText

	// writes counts the writes per version. Its own lock: the write hook
	// must not wait for mu.
	writesMu sync.Mutex
	writes   map[string]uint64
}

type contentText struct {
	dir    string
	fields []*search.Field
}

type dataText struct {
	writes uint64
	fields []*search.Field
	retry  time.Time // when to read again a database that was only partly read
}

func newSearchIndex() *searchIndex {
	return &searchIndex{content: map[string]contentText{}, data: map[string]dataText{}, writes: map[string]uint64{}}
}

func (x *searchIndex) dataChanged(versionID string) {
	x.writesMu.Lock()
	x.writes[versionID]++
	x.writesMu.Unlock()
}

func (x *searchIndex) writeCount(versionID string) uint64 {
	x.writesMu.Lock()
	defer x.writesMu.Unlock()
	return x.writes[versionID]
}

// What a match is worth, by place.
const (
	weightTitle       = 12
	weightDescription = 8
	weightHeading     = 4
	weightComment     = 3
	weightFile        = 3
	weightAuthor      = 3
	weightPage        = 2.5
	weightData        = 2
	weightCode        = 1.2
)

const (
	searchMaxFile  = 8 << 20 // bytes read of one published file
	searchMaxText  = 4 << 20 // bytes of text kept per version and kind
	searchMaxRows  = 2000    // rows read per table, the last ones added
	searchMaxCell  = 20_000  // characters read per value
	searchMaxNames = 2000    // stored file names per version

	// A database that can't be read whole (busy, too slow) is not read again
	// at each letter typed.
	searchRetryAfter = time.Minute
)

type searchResponse struct {
	// Partial: no artifact has every word, these have some.
	Partial bool            `json:"partial"`
	Results []search.Result `json:"results"`
}

// handleSearch ranks the artifacts for ?q=: titles, the text, database and
// stored file names of the latest version, and comments. Signed-in users
// only, who can all read every artifact.
func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeError(w, http.StatusBadRequest, "q is required")
		return
	}
	docs, err := s.searchDocs(r.Context())
	if err != nil {
		s.writeStoreError(w, err, "artifacts")
		return
	}
	results, partial := search.Search(docs, s.localLink(q, r.Host))
	writeJSON(w, http.StatusOK, searchResponse{Partial: partial, Results: paginate(r, results)})
}

// localLink turns a link to this server into its path, and leaves any other
// query alone.
func (s *Server) localLink(q, host string) string {
	_, base, _ := strings.Cut(strings.TrimRight(s.cfg.BaseURL, "/"), "://")
	link := q
	for _, scheme := range []string{"https://", "http://"} {
		link = strings.TrimPrefix(link, scheme)
	}
	for _, h := range []string{base, host} {
		if h == "" || len(link) <= len(h) || !strings.EqualFold(link[:len(h)], h) {
			continue
		}
		if path := link[len(h):]; path[0] == '/' {
			return path
		}
	}
	return q
}

// warmSearch reads every text once, so that the first search is fast too.
func (s *Server) warmSearch(ctx context.Context) {
	start := time.Now()
	docs, err := s.searchDocs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("search index", "err", err)
		}
		return
	}
	s.log.Info("search index ready", "artifacts", len(docs), "took", time.Since(start).Round(time.Millisecond))
}

// searchDocs is every artifact as the search sees it, most recently updated
// first.
func (s *Server) searchDocs(ctx context.Context) ([]*search.Doc, error) {
	as, err := s.store.ArtifactSummaries("")
	if err != nil {
		return nil, err
	}
	comments, err := s.store.CommentBodies()
	if err != nil {
		return nil, err
	}
	refs, err := s.store.ResourceValues()
	if err != nil {
		return nil, err
	}
	slugs, err := s.store.AllSlugs()
	if err != nil {
		return nil, err
	}
	users, err := s.store.ListUsers()
	if err != nil {
		return nil, err
	}
	authors := map[string]string{}
	for _, u := range users {
		authors[u.ID] = u.Name + " " + u.Email
	}

	x := s.search
	x.mu.Lock()
	defer x.mu.Unlock()
	current := map[string]bool{}
	docs := make([]*search.Doc, 0, len(as))
	for _, a := range as {
		title := search.NewTitle("title", weightTitle, a.Name)
		title.Visible = true
		desc := search.NewTitle("description", weightDescription, a.Description)
		desc.Visible = true
		d := &search.Doc{ID: a.ID, Slugs: slugs[a.ID], Resources: refs[a.ID], Fields: []*search.Field{
			title, desc,
			search.NewTitle("address", weightDescription, strings.Join(append([]string{a.Slug}, refs[a.ID]...), "\n")),
			search.NewField("author", weightAuthor, authors[a.CreatedBy]),
			search.NewField("comment", weightComment, strings.Join(comments[a.ID], "\n")),
		}}
		if v := a.LatestVersion; v != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			current[v.ID] = true
			d.Fields = append(d.Fields, s.contentFields(v)...)
			d.Fields = append(d.Fields, s.dataFields(ctx, v)...)
			d.Fields = append(d.Fields, search.NewField("file", weightFile, s.storedNames(v)))
		}
		docs = append(docs, d)
	}
	// Forget deleted and superseded versions.
	for id := range x.content {
		if !current[id] {
			delete(x.content, id)
		}
	}
	for id := range x.data {
		if !current[id] {
			delete(x.data, id)
		}
	}
	return docs, nil
}

// contentFields is the text of a version's published files (x.mu held).
func (s *Server) contentFields(v *store.Version) []*search.Field {
	x := s.search
	if c, ok := x.content[v.ID]; ok && c.dir == v.ContentDir {
		return c.fields
	}
	var heads, text, code, names strings.Builder
	add := func(b *strings.Builder, t string) {
		// A text too long is searched up to the limit.
		if t = t[:min(len(t), searchMaxText-min(b.Len(), searchMaxText))]; t != "" {
			b.WriteString(t)
			b.WriteByte('\n')
		}
	}
	root := s.layout.ContentDir(v.ArtifactID, v.ContentDir)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		base := strings.ToLower(d.Name())
		ext := path.Ext(base)
		rel, _ := filepath.Rel(root, p)
		switch ext {
		case ".js", ".mjs":
		case ".html", ".htm", ".svg", ".md", ".txt", ".csv", ".json":
			if rel != "index.html" { // every version has one
				add(&names, filepath.ToSlash(rel))
			}
		default:
			add(&names, filepath.ToSlash(rel)) // a photo, a PDF: only its name
			return nil
		}
		if base == "cairn.js" || strings.HasSuffix(base, ".min.js") {
			return nil // libraries
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		b, err := io.ReadAll(io.LimitReader(f, searchMaxFile))
		f.Close()
		if err != nil {
			return err
		}
		if info.Size() > searchMaxFile {
			s.log.Info("search: only the start of a large file is read", "version", v.ID, "file", rel, "size", info.Size())
		}
		switch ext {
		case ".html", ".htm", ".svg":
			page := search.ParseHTML(string(b))
			add(&heads, page.Headings)
			add(&text, page.Text)
			add(&code, page.Code)
		case ".json", ".js", ".mjs":
			add(&code, search.ParseScript(string(b)))
		default:
			add(&text, string(b))
		}
		return nil
	})
	fields := []*search.Field{
		search.NewField("page", weightHeading, heads.String()),
		search.NewField("page", weightPage, text.String()),
		search.NewField("page", weightCode, code.String()),
		search.NewField("file", weightFile, names.String()),
	}
	if err != nil {
		// Most likely replaced meanwhile: search what was read, and read
		// again next time.
		s.log.Warn("search: read content", "version", v.ID, "err", err)
		return fields
	}
	x.content[v.ID] = contentText{dir: v.ContentDir, fields: fields}
	return fields
}

// dataFields is the text in a version's shared database (x.mu held).
func (s *Server) dataFields(ctx context.Context, v *store.Version) []*search.Field {
	x := s.search
	writes := x.writeCount(v.ID) // before reading: a write meanwhile shows next time
	if d, ok := x.data[v.ID]; ok && d.writes == writes && (d.retry.IsZero() || time.Now().Before(d.retry)) {
		return d.fields
	}
	// A search abandoned for the next letter must not leave half a text in
	// the cache.
	text, err := s.databaseText(context.WithoutCancel(ctx), v)
	fields := []*search.Field{search.NewField("data", weightData, text)}
	d := dataText{writes: writes, fields: fields}
	if err != nil {
		s.log.Warn("search: read database", "version", v.ID, "err", err)
		d.retry = time.Now().Add(searchRetryAfter)
	}
	x.data[v.ID] = d
	return fields
}

// databaseText is the text values of every table, a row per line, read on
// the query_only pool. With an error, it is the text that could be read.
func (s *Server) databaseText(ctx context.Context, v *store.Version) (string, error) {
	query := func(sql string, params ...any) (*versiondb.Result, error) {
		return s.dbs.Exec(ctx, v.ArtifactID, v.ID, false, versiondb.Statement{SQL: sql, Params: params})
	}
	quote := func(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
	tables, err := query(`SELECT name, (SELECT wr FROM pragma_table_list(m.name) WHERE schema = 'main') FROM sqlite_master m WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	var skipped error
	for _, t := range tables.Rows {
		name, _ := t[0].(string)
		cols, err := query(`SELECT name FROM pragma_table_info(?)`, name)
		if err != nil {
			return out.String(), err
		}
		var exprs []string
		for _, c := range cols.Rows {
			col, _ := c[0].(string)
			col = quote(col)
			exprs = append(exprs, "CASE typeof("+col+") WHEN 'text' THEN substr("+col+", 1, ?1) END")
		}
		if len(exprs) == 0 {
			continue
		}
		order := " ORDER BY rowid DESC"
		if withoutRowid, _ := t[1].(int64); withoutRowid != 0 {
			order = ""
		}
		rows, err := query("SELECT "+strings.Join(exprs, ", ")+" FROM "+quote(name)+order+" LIMIT ?2", searchMaxCell, searchMaxRows)
		if err != nil {
			// One table can be unreadable (a virtual table whose module is
			// missing): search the others.
			skipped = fmt.Errorf("table %s: %w", name, err)
			continue
		}
		for _, row := range rows.Rows {
			for _, cell := range row {
				text, _ := cell.(string)
				if text == "" || strings.HasPrefix(text, "data:") {
					continue
				}
				if strings.Contains(text, "</") {
					text = search.ParseHTML(text).Text
				}
				if out.Len()+len(text) > searchMaxText {
					return out.String(), skipped
				}
				out.WriteString(text)
				out.WriteByte(' ')
			}
			out.WriteByte('\n')
		}
	}
	return out.String(), skipped
}

// storedNames lists the files in a version's storage, a name per line.
func (s *Server) storedNames(v *store.Version) string {
	root := s.layout.VersionFilesDir(v.ArtifactID, v.ID)
	var names []string
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || len(names) >= searchMaxNames {
			return fs.SkipAll // no storage, most of the time
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			names = append(names, filepath.ToSlash(rel))
		}
		return nil
	})
	return strings.Join(names, "\n")
}
