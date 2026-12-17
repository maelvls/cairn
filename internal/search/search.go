// Package search ranks artifacts against a query typed in the gallery. It is
// an in-memory index: a personal server holds hundreds of artifacts, not
// millions, and their text is derived data that can be rebuilt at any time.
package search

import (
	"math"
	"slices"
	"sort"
	"strings"
	"unicode"
)

// token is a word of a field: its byte range in the text, and its place in
// the field's vocabulary.
type token struct {
	start, end int32
	word       int32
}

// Field is a piece of an artifact's text, immutable once built (so it can be
// cached and searched concurrently).
type Field struct {
	// Where names the field in results: "title", "page", "comment"…
	Where string
	// Visible: the gallery shows this text anyway, so a match in it needs no
	// snippet.
	Visible bool

	weight float64
	loose  bool // short text: also match inside words and across spaces
	text   string
	tokens []token
	vocab  []string // sorted, folded
	count  []int32  // occurrences, parallel to vocab
	joined string   // loose: " word word ", without stopwords
	glued  string   // loose: "wordword"
}

// maxWord drops base64 and hashes, which nobody types.
const maxWord = 64

// NewField indexes a long text: words match when they start like the query.
func NewField(where string, weight float64, text string) *Field {
	f := &Field{Where: where, weight: weight, text: strings.ToValidUTF8(text, " ")}
	ids := map[string]int32{}
	var words []string
	eachWord(f.text, func(start, end int, w string) {
		if len(w) > maxWord {
			return
		}
		id, ok := ids[w]
		if !ok {
			id = int32(len(words))
			ids[w] = id
			words = append(words, w)
		}
		f.tokens = append(f.tokens, token{int32(start), int32(end), id})
	})
	// Renumber the words in alphabetical order, for binary search.
	f.vocab = slices.Clone(words)
	slices.Sort(f.vocab)
	f.count = make([]int32, len(f.vocab))
	place := make([]int32, len(words))
	for i, w := range f.vocab {
		place[ids[w]] = int32(i)
	}
	for i := range f.tokens {
		f.tokens[i].word = place[f.tokens[i].word]
		f.count[f.tokens[i].word]++
	}
	return f
}

// NewTitle indexes a short text, such as a title, which also matches inside
// words ("nostra" in "Terranostra") and across them ("terranostra" in
// "Terra Nostra").
func NewTitle(where string, weight float64, text string) *Field {
	f := NewField(where, weight, text)
	f.loose = true
	ws := make([]string, len(f.tokens))
	var phrase []string // without the words that a query leaves out
	for i, t := range f.tokens {
		ws[i] = f.vocab[t.word]
		if !stopwords[ws[i]] {
			phrase = append(phrase, ws[i])
		}
	}
	f.joined = " " + strings.Join(phrase, " ") + " "
	f.glued = strings.Join(ws, "")
	return f
}

// Doc is an artifact to search. A query that is its id, one of its slugs or
// one of its resource values, or a link to it, finds it first.
type Doc struct {
	ID        string
	Slugs     []string // current and earlier
	Resources []string // values
	Fields    []*Field
}

// Part is a run of a snippet; Hit marks the words that matched.
type Part struct {
	Text string `json:"text"`
	Hit  bool   `json:"hit,omitempty"`
}

// Match quotes the text that made an artifact match.
type Match struct {
	Where string `json:"where"`
	Parts []Part `json:"parts"`
}

// Result is one artifact found, with a quote when what matched isn't in the
// text the gallery shows.
type Result struct {
	ID    string `json:"id"`
	Match *Match `json:"match,omitempty"`
}

// hit is one query term found in one field.
type hit struct {
	field *Field
	words []int32 // matching places in the vocabulary
	score float64
}

// refersScore puts an artifact found by its address above any other.
const refersScore = 1000

type scored struct {
	doc     *Doc
	hits    [][]hit // by term
	matched int
	score   float64
}

// Search returns the docs that have every word of the query, best first; docs
// of equal score keep their order. When none has them all, it returns those
// with at least half of them, and partial is true. A link to this server is
// given as a path ("/slug/"): in a link to another site, a slug is only a word.
func Search(docs []*Doc, query string) (results []Result, partial bool) {
	results = []Result{}
	terms := queryTerms(query)
	found := make([]*scored, 0, len(docs))
	for _, d := range docs {
		s := &scored{doc: d, hits: make([][]hit, len(terms))}
		if d.refersTo(query) {
			s.score = refersScore
		}
		found = append(found, s)
	}
	for ti, term := range terms {
		n := 0
		// A typo is only looked for when nothing matches the word as typed.
		for _, fuzzy := range []bool{false, true} {
			for _, s := range found {
				for _, f := range s.doc.Fields {
					if h, ok := f.find(term, fuzzy); ok {
						s.hits[ti] = append(s.hits[ti], h)
					}
				}
				if len(s.hits[ti]) > 0 {
					n++
				}
			}
			if n > 0 {
				break
			}
		}
		if n == 0 {
			continue
		}
		// Rare words say more than common ones.
		rarity := 0.3 + math.Log(1+float64(len(docs))/float64(n))/math.Log(1+float64(len(docs)))
		for _, s := range found {
			best, sum := 0.0, 0.0
			for _, h := range s.hits[ti] {
				best = max(best, h.score)
				sum += h.score
			}
			if best > 0 {
				s.matched++
				s.score += rarity * (best + 0.2*(sum-best))
			}
		}
	}
	phrase := " " + strings.Join(terms, " ")
	if len(terms) > 1 {
		for _, s := range found {
			for _, f := range s.doc.Fields {
				if f.loose && strings.Contains(f.joined, phrase) {
					s.score *= 1.5
					break
				}
			}
		}
	}

	need := len(terms)
	keep := func() (out []*scored) {
		for _, s := range found {
			if s.score >= refersScore || (need > 0 && s.matched >= need) {
				out = append(out, s)
			}
		}
		return out
	}
	list := keep()
	if len(list) == 0 && len(terms) > 1 {
		need, partial = (len(terms)+1)/2, true
		list = keep()
		partial = len(list) > 0
	}
	sort.SliceStable(list, func(i, j int) bool {
		if partial && list[i].matched != list[j].matched {
			return list[i].matched > list[j].matched
		}
		return list[i].score > list[j].score
	})
	for _, s := range list {
		results = append(results, Result{ID: s.doc.ID, Match: s.quote()})
	}
	return results, partial
}

func (d *Doc) refersTo(query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	// A copied link can end with "#comments" or "?x=1". A resource value can
	// have those too, so the whole query is tried first.
	if d.hasRef(q) {
		return true
	}
	i := strings.IndexAny(q, "?#")
	return i > 0 && strings.Contains(q[:i], "/") && d.hasRef(q[:i])
}

func (d *Doc) hasRef(q string) bool {
	q = strings.TrimRight(q, "/")
	if len(q) < 4 {
		return false
	}
	id := strings.ToLower(d.ID)
	// The start of an id is enough. Not of a slug: that is an ordinary word.
	if len(q) >= 8 && strings.HasPrefix(id, q) || hasSegments(q, id) {
		return true
	}
	// A slug is in the place links give it: /slug/…, /shared/slug, /artifacts/slug/….
	first := q
	if path, ok := strings.CutPrefix(q, "/"); ok {
		path = strings.TrimPrefix(strings.TrimPrefix(path, "shared/"), "artifacts/")
		first, _, _ = strings.Cut(path, "/")
	}
	for _, slug := range d.Slugs {
		if slug != "" && first == strings.ToLower(slug) {
			return true
		}
	}
	for _, v := range d.Resources {
		v = strings.ToLower(strings.TrimRight(v, "/"))
		// A value of one word is in too many links.
		if v != "" && (q == v || strings.Contains(v, "/") && hasSegments(q, v)) {
			return true
		}
	}
	return false
}

// hasSegments tells whether a path or URL has part as whole segments after
// its first slash.
func hasSegments(path, part string) bool {
	return path == part || strings.HasSuffix(path, "/"+part) || strings.Contains(path, "/"+part+"/")
}

// How well a word matches what was typed.
const (
	exactMatch  = 1.0
	pluralMatch = 0.95
	prefixMatch = 0.8
	insideMatch = 0.5
	typoMatch   = 0.4
)

func (f *Field) find(term string, fuzzy bool) (hit, bool) {
	h := hit{field: f}
	best, n := 0.0, 0
	add := func(i int, quality float64) {
		h.words = append(h.words, int32(i))
		best = max(best, quality)
		n += int(f.count[i])
	}
	if fuzzy {
		for i, w := range f.vocab {
			if similar(term, w) {
				add(i, typoMatch)
			}
		}
	} else {
		// One or two letters start too many words of a long text.
		prefix := f.loose || len(term) > 2
		for i := sort.SearchStrings(f.vocab, term); i < len(f.vocab) && strings.HasPrefix(f.vocab[i], term); i++ {
			switch {
			case f.vocab[i] == term:
				add(i, exactMatch)
			case singular(f.vocab[i]) == term:
				add(i, pluralMatch)
			case prefix:
				add(i, prefixMatch)
			}
		}
		if one := singular(term); one != term {
			if i, ok := slices.BinarySearch(f.vocab, one); ok {
				add(i, pluralMatch)
			}
		}
		if n == 0 && f.loose && len(term) > 2 {
			for i, w := range f.vocab {
				if strings.Contains(w, term) {
					add(i, insideMatch)
				}
			}
			if n == 0 && len(term) > 3 && strings.Contains(f.glued, term) {
				best, n = insideMatch, 1
			}
		}
	}
	if n == 0 {
		return h, false
	}
	slices.Sort(h.words)
	h.score = f.weight * best * (1 + 0.15*math.Log(float64(n)))
	return h, true
}

const (
	quoteBefore = 40  // bytes of context before the first hit
	quoteLen    = 170 // bytes of a whole snippet
)

// quote picks the passage with the most words of the query that the title and
// description don't show, or nil when they show them all.
func (s *scored) quote() *Match {
	if s.score >= refersScore {
		return nil // found by its address
	}
	type place struct{ tok, term int }
	places := map[*Field][]place{}
	var fields []*Field
	for ti, hs := range s.hits {
		if slices.ContainsFunc(hs, func(h hit) bool { return h.field.Visible }) {
			continue
		}
		for _, h := range hs {
			if len(h.words) == 0 {
				continue
			}
			if _, ok := places[h.field]; !ok {
				fields = append(fields, h.field)
			}
			for i, t := range h.field.tokens {
				if _, ok := slices.BinarySearch(h.words, t.word); ok {
					places[h.field] = append(places[h.field], place{i, ti})
				}
			}
		}
	}
	var field *Field
	bestFrom, bestTerms := 0, 0
	bestWeight := 0.0
	for _, f := range fields {
		ps := places[f]
		sort.Slice(ps, func(i, j int) bool { return ps[i].tok < ps[j].tok })
		seen := map[int]int{}
		end := 0
		for i, p := range ps {
			for end < len(ps) && f.tokens[ps[end].tok].end-f.tokens[p.tok].start <= quoteLen-quoteBefore {
				seen[ps[end].term]++
				end++
			}
			if n := len(seen); n > bestTerms || (n == bestTerms && n > 0 && f.weight > bestWeight) {
				field, bestFrom, bestTerms, bestWeight = f, p.tok, n, f.weight
			}
			if end <= i { // a single word longer than a snippet
				end = i + 1
				continue
			}
			if seen[p.term]--; seen[p.term] == 0 {
				delete(seen, p.term)
			}
		}
	}
	if field == nil {
		return nil
	}

	// Mark every word of the query, those of the title too.
	marked := map[int32]bool{}
	for _, hs := range s.hits {
		for _, h := range hs {
			if h.field == field {
				for _, w := range h.words {
					marked[w] = true
				}
			}
		}
	}
	toks := field.tokens
	from, to := bestFrom, bestFrom
	for from > 0 && toks[bestFrom].start-toks[from-1].start <= quoteBefore {
		from--
	}
	for to+1 < len(toks) && toks[to+1].end-toks[from].start <= quoteLen {
		to++
	}
	m := &Match{Where: field.Where}
	add := func(text string, hit bool) {
		if text == "" {
			return
		}
		if n := len(m.Parts); n > 0 && m.Parts[n-1].Hit == hit {
			m.Parts[n-1].Text += text
			return
		}
		m.Parts = append(m.Parts, Part{Text: text, Hit: hit})
	}
	if from > 0 {
		add("… ", false)
	}
	for i := from; i <= to; i++ {
		if i > from {
			add(gap(field.text[toks[i-1].end:toks[i].start]), false)
		}
		add(field.text[toks[i].start:toks[i].end], marked[toks[i].word])
	}
	if to+1 < len(toks) {
		add(" …", false)
	}
	return m
}

// gap is the text between two words of a snippet: line breaks (blocks of a
// page) show as a dot, and what is too long to be punctuation is cut (a word
// left out of the index).
func gap(s string) string {
	if len(s) > 20 {
		return " … "
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.Join(strings.Fields(" "+l+" "), " ")
		if i == 0 && strings.HasPrefix(l, " ") || i > 0 {
			lines[i] = " " + lines[i]
		}
		if strings.HasSuffix(l, " ") && strings.TrimSpace(l) != "" {
			lines[i] += " "
		}
	}
	if len(lines) == 1 {
		return lines[0]
	}
	return strings.TrimRight(lines[0], " ") + " · " + strings.TrimLeft(lines[len(lines)-1], " ")
}

// eachWord calls fn for every run of letters and digits, folded.
func eachWord(s string, fn func(start, end int, folded string)) {
	var b strings.Builder
	start := -1
	for i, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || (start >= 0 && unicode.Is(unicode.Mn, r)) {
			if start < 0 {
				start = i
				b.Reset()
			}
			fold(&b, r)
			continue
		}
		if start >= 0 {
			fn(start, i, b.String())
			start = -1
		}
	}
	if start >= 0 {
		fn(start, len(s), b.String())
	}
}

// folds maps the accented letters of European languages to plain ones.
var folds = func() map[rune]string {
	m := map[rune]string{'œ': "oe", 'æ': "ae", 'ß': "ss", 'ø': "o", 'đ': "d", 'ð': "d", 'ł': "l", 'þ': "th", 'ı': "i"}
	for plain, accented := range map[string]string{
		"a": "àáâãäåāăą", "c": "çćĉċč", "d": "ď", "e": "èéêëēĕėęě", "g": "ĝğġģ", "h": "ĥ", "i": "ìíîïĩīĭį",
		"j": "ĵ", "k": "ķ", "l": "ĺļľ", "n": "ñńņň", "o": "òóôõöōŏő", "r": "ŕŗř", "s": "śŝşšș", "t": "ţťț",
		"u": "ùúûüũūŭůűų", "w": "ŵ", "y": "ýÿŷ", "z": "źżž",
	} {
		for _, r := range accented {
			m[r] = plain
		}
	}
	// Vietnamese, Greek and Cyrillic.
	for plain, accented := range map[string]string{
		"a": "ạảấầẩẫậắằẳẵặ", "e": "ẹẻẽếềểễệ", "i": "ỉị", "o": "ọỏốồổỗộơớờởỡợ", "u": "ụủưứừửữự", "y": "ỳỵỷỹ",
		"α": "ά", "ε": "έ", "η": "ή", "ι": "ίϊΐ", "ο": "ό", "υ": "ύϋΰ", "ω": "ώ", "е": "ё", "и": "й", "і": "ї",
	} {
		for _, r := range accented {
			m[r] = plain
		}
	}
	return m
}()

func fold(b *strings.Builder, r rune) {
	if unicode.Is(unicode.Mn, r) {
		return // an accent apart from its letter (decomposed text)
	}
	r = unicode.ToLower(r)
	if r < 128 {
		b.WriteByte(byte(r))
	} else if s, ok := folds[r]; ok {
		b.WriteString(s)
	} else {
		b.WriteRune(r)
	}
}

// stopwords carry no meaning in a query ("liste de courses").
var stopwords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields("a au aux avec ce ces d dans de des du en et l la le les ou par pour qu que qui s sur un une the an of and or for in on to with") {
		m[w] = true
	}
	return m
}()

// maxTerms bounds the work of one search.
const maxTerms = 12

func queryTerms(q string) []string {
	var all, terms []string
	eachWord(q, func(_, _ int, w string) {
		if len(w) > maxWord || slices.Contains(all, w) {
			return
		}
		all = append(all, w)
		if !stopwords[w] {
			terms = append(terms, w)
		}
	})
	if len(terms) == 0 {
		terms = all
	}
	return terms[:min(len(terms), maxTerms)]
}

// singular drops the plural mark of a French or English word.
func singular(w string) string {
	if n := len(w); n > 3 && (w[n-1] == 's' || w[n-1] == 'x') {
		return w[:n-1]
	}
	return w
}

// similar tells a typo: one letter wrong, missing, added or swapped with the
// next, two in a long word. Numbers are never typos of each other.
func similar(a, b string) bool {
	x, y := []rune(a), []rune(b)
	limit := 1
	if len(x) >= 8 {
		limit = 2
	}
	if len(x) < 4 || len(x)-len(y) > limit || len(y)-len(x) > limit {
		return false
	}
	if strings.ContainsAny(a, "0123456789") || strings.ContainsAny(b, "0123456789") {
		return false
	}
	before, prev, cur := make([]int, len(y)+1), make([]int, len(y)+1), make([]int, len(y)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(x); i++ {
		cur[0] = i
		low := i
		for j := 1; j <= len(y); j++ {
			cost := 1
			if x[i-1] == y[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && x[i-1] == y[j-2] && x[i-2] == y[j-1] {
				cur[j] = min(cur[j], before[j-2]+1)
			}
			low = min(low, cur[j])
		}
		if low > limit {
			return false
		}
		before, prev, cur = prev, cur, before
	}
	return prev[len(y)] <= limit
}
