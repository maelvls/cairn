package search

import (
	"slices"
	"strings"
	"testing"
)

func doc(id, title, page string) *Doc {
	t := NewTitle("title", 12, title)
	t.Visible = true
	return &Doc{ID: id, Fields: []*Field{t, NewField("page", 2, page)}}
}

func ids(rs []Result) string {
	var out []string
	for _, r := range rs {
		out = append(out, r.ID)
	}
	return strings.Join(out, " ")
}

func TestSearch(t *testing.T) {
	docs := []*Doc{
		doc("page-only", "Notes", "Le portail du garage est en panne depuis l'été."),
		doc("title", "Plan du garage", "Sous-sol"),
		doc("school", "Élèves de 4e", "Conseil de classe, recettes de la kermesse"),
		doc("residence", "Terra Nostra 2", "Factures du syndic"),
		doc("12345678-aaaa", "Other", "assurance"),
	}
	for _, c := range []struct {
		query, want string
		partial     bool
	}{
		{"garage", "title page-only", false}, // a title beats a page
		{"GARAGE ete", "page-only", false},   // every word, no accents
		{"l'été", "page-only", false},
		{"eleves", "school", false},
		{"e\xcc\x81le\xcc\x80ves", "school", false}, // decomposed accents
		{"élève", "school", false},
		{"recette", "school", false},
		{"facture", "residence", false},
		{"terranostra", "residence", false},
		{"nostr", "residence", false},
		{"conseil de classe", "school", false},
		{"assurence", "12345678-aaaa", false}, // typo
		{"garge", "title page-only", false},
		{"rage", "title", false}, // inside words: titles only
		{"garage zzzzqq", "title page-only", true},
		{"zzzzqq", "", false},
		{"https://cairn.example/shared/12345678-aaaa", "12345678-aaaa", false},
		{"...", "", false},
	} {
		got, partial := Search(docs, c.query)
		if ids(got) != c.want || partial != c.partial {
			t.Errorf("%q: got %q (partial %v), want %q (%v)", c.query, ids(got), partial, c.want, c.partial)
		}
	}
}

func TestFold(t *testing.T) {
	for title, query := range map[string]string{"Phở bò": "pho bo", "Ελλάδα": "ελλαδα", "Чёрный": "черныи", "Đường": "duong"} {
		if got, _ := Search([]*Doc{doc("a", title, "")}, query); ids(got) != "a" {
			t.Errorf("%q does not find %q", query, title)
		}
	}
}

func TestSearchRefs(t *testing.T) {
	a := doc("12345678-aaaa", "Photos", "x")
	a.Slugs = []string{"residence-photos", "old-name"}
	a.Resources = []string{"https://git.example/r?id=7", "acme/site", "notes"}
	docs := []*Doc{a, doc("b", "Résidence", "https cairn example shared https://github.example/acme/old-name/pull/3 avis/notes/2025")}
	for query, want := range map[string]string{
		"https://cairn.example/shared/12345678-aaaa#comments": "12345678-aaaa",
		"/old-name/?x=1":                              "12345678-aaaa",
		"/artifacts/old-name/latest/":                 "12345678-aaaa",
		"https://github.example/acme/site/pull/3":     "12345678-aaaa",
		"https://github.example/acme/old-name/pull/3": "b", // another site
		"avis/notes/2025":                             "b",
		"https://git.example/r?id=7":                  "12345678-aaaa",
		"12345678":                                    "12345678-aaaa",
		"residence":                                   "b", // the start of a slug is no reference
	} {
		if got, _ := Search(docs, query); ids(got) != want {
			t.Errorf("%q: got %q, want %q", query, ids(got), want)
		}
	}
	docs = []*Doc{doc("words", "Classe, conseil de", ""), doc("phrase", "Conseil de classe", "")}
	if got, _ := Search(docs, "conseil de classe"); ids(got) != "phrase words" {
		t.Errorf("phrase: %q", ids(got))
	}
}

func TestParseScriptRegexp(t *testing.T) {
	for src, want := range map[string]string{
		`const r=/https?:\/\//;const a='Bonjour monde'`:       "Bonjour monde\n",
		`s.replace(/[&<>"']/g,f);const a="Bonjour monde"`:     "Bonjour monde\n",
		`const n=a/b;const s='Deux mots';const m=c/d // rien`: "Deux mots\n",
	} {
		if got := ParseScript(src); got != want {
			t.Errorf("%s: %q, want %q", src, got, want)
		}
	}
}

func TestQuote(t *testing.T) {
	long := strings.Repeat("rien à voir ici. ", 40)
	d := doc("a", "Résidence", long+"La pompe\nest tombée, hélas ! "+long)
	got, _ := Search([]*Doc{d}, "residence tombee pompe")
	if len(got) != 1 || got[0].Match == nil {
		t.Fatalf("no quote: %+v", got)
	}
	m := got[0].Match
	var all string
	var hits []string
	for _, p := range m.Parts {
		all += p.Text
		if p.Hit {
			hits = append(hits, p.Text)
		}
	}
	if !slices.Equal(hits, []string{"pompe", "tombée"}) || !strings.Contains(all, "La pompe · est tombée, hélas ! rien") {
		t.Errorf("hits %q in %q", hits, all)
	}
	if len(all) > quoteLen+20 || !strings.HasPrefix(all, "… ") || !strings.HasSuffix(all, " …") {
		t.Errorf("snippet: %q", all)
	}
	if got, _ := Search([]*Doc{d}, "residence"); got[0].Match != nil {
		t.Errorf("the title shows it, yet quoted: %+v", got[0].Match)
	}
}

func TestParseHTML(t *testing.T) {
	// @ stands for a backslash, ~ for a backquote.
	src := strings.NewReplacer("@", "\\", "~", "`").Replace(`<!doctype html><title>Mon &amp; titre</title><style>.x{color:red}</style>
<!-- caché --><h2 class="a>b">Deux</h2><p>Un <b>m</b>ot
coupé</p><img src="data:xx" alt="Une photo"><span>v1</span><span>hier</span> 3 < 4
<script>
// don't read this
const a = 'Crème brûlée', b = "click", c = ~<li>Deux œufs</li>~; /* it's */ f('M@u00e9t@u00e9o du jour');
</script><p>fin`)
	p := ParseHTML(src)
	if p.Headings != "Mon & titre\nDeux" {
		t.Errorf("headings: %q", p.Headings)
	}
	if want := "Mon & titre\nDeux\nUn mot coupé\nUne photo\nv1 hier 3 < 4\nfin"; p.Text != want {
		t.Errorf("text: %q, want %q", p.Text, want)
	}
	if want := "Crème brûlée\nDeux œufs\nMétéo du jour"; p.Code != want {
		t.Errorf("code: %q, want %q", p.Code, want)
	}
	for _, broken := range []string{"<", "</", "<!--", "<p", "<p a=", `<p a="`, "<script>'", "<h1>x", "\xff<b"} {
		ParseHTML(broken) // must not panic
	}
}

func TestParseScript(t *testing.T) {
	// @ stands for a backslash, ~ for a backquote.
	js := strings.NewReplacer("@", "\\", "~", "`")
	for src, want := range map[string]string{
		"const a='Cr@xE8me br@xFBl@u{e9}e'":                                          "Crème brûlée\n",
		"const a='@u{1F389} Bravo', b='@ud83c@udf89 Merci'":                          "🎉 Bravo\n🎉 Merci\n",
		"e.innerHTML=~<p>Total du garage : ${n} euros</p>~":                          "Total du garage : euros\n",
		"e.x=~Bonjour ${a ? ~${b} et encore~+'{' : \"}\"}, bienvenue~;f('La suite')": "et encore\nBonjour , bienvenue\nLa suite\n",
		"~<ul>${items.map(i => ~<li>Bonjour le monde ${i}</li>~).join('')}</ul>~":    "Bonjour le monde\n",
		"fetch(~/api/items/${id}/files~)":                                            "",
		"f('Avant');const a=~never closed ${b;g('La suite')":                         "Avant\nLa suite\n",
		"if(a)/['\"]/.test(b);const s='Bonjour monde',t='Deux mots'":                 "Bonjour monde\nDeux mots\n",
		"const a=i++/2;const s='Bonjour monde';const z=b/c;const u='Au revoir'":      "Bonjour monde\nAu revoir\n",
		"const a=(b+c)/2;const s='Bonjour monde';const z=b/c":                        "Bonjour monde\n",
		"function f(){return/\"/.test(a)}const s='Bonjour monde'":                    "Bonjour monde\n",
	} {
		if got := ParseScript(js.Replace(src)); got != want {
			t.Errorf("%s: %q, want %q", src, got, want)
		}
	}
	// Neither deep nor unclosed templates take long.
	ParseScript(js.Replace(strings.Repeat("~${", 1<<20)))
	ParseHTML(strings.Repeat("<script type=text/template>", 1<<16))
}

func TestParseHTMLScriptTypes(t *testing.T) {
	p := ParseHTML("<script type=\"text/markdown\"># Titre du rapport\n\nUne ligne</script>" +
		"<script type=text/template><p>Un modèle</p></script><script type=module>f('Du code')</script>")
	if p.Text != "# Titre du rapport\nUne ligne\nUn modèle" || p.Code != "Du code" {
		t.Errorf("%+v", p)
	}
}
