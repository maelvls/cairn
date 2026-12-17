package search

import (
	"html"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// Page is the searchable text of an HTML page. Blocks are separated by line
// breaks.
type Page struct {
	Headings string // title, h1 to h3
	Text     string // everything a reader sees, headings included
	Code     string // texts found in its scripts, which often build the page
}

// tags that don't end a word, and those that do without ending a block.
var (
	joinTags  = tagSet("b i em strong u s mark sub sup font wbr")
	spaceTags = tagSet("span a label small code kbd abbr time q cite img input button")
	headTags  = tagSet("title h1 h2 h3")
)

func tagSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, t := range strings.Fields(s) {
		m[t] = true
	}
	return m
}

// ParseHTML extracts a page's text. It is a lenient scan, not a parser: at
// worst a broken page is searched with some markup in it.
func ParseHTML(src string) Page { return parseHTML(src, true) }

// parseHTML reads the HTML templates kept in script tags if templates is
// true: one level, as a template has none of its own.
func parseHTML(src string, templates bool) Page {
	var text, heads, code strings.Builder
	lower := asciiLower(src)
	headStart := -1
	flow := func(s string) {
		// In the source a line break is only a space.
		text.WriteString(strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return ' '
			}
			return r
		}, html.UnescapeString(s)))
	}
	for i := 0; i < len(src); {
		lt := strings.IndexByte(src[i:], '<')
		if lt < 0 {
			flow(src[i:])
			break
		}
		flow(src[i : i+lt])
		i += lt
		rest := src[i:]
		if strings.HasPrefix(rest, "<!--") {
			end := strings.Index(rest[4:], "-->")
			if end < 0 {
				break
			}
			i += 4 + end + 3
			continue
		}
		n := 1
		closing := n < len(rest) && rest[n] == '/'
		if closing {
			n++
		}
		if n >= len(rest) || !(isASCIILetter(rest[n]) || rest[n] == '!' || rest[n] == '?') {
			text.WriteByte('<')
			i++
			continue
		}
		nameEnd := n
		for nameEnd < len(rest) && !strings.ContainsRune(" \t\r\n/>", rune(rest[nameEnd])) {
			nameEnd++
		}
		name := lower[i+n : i+nameEnd]
		end := tagEnd(rest, nameEnd)
		attrs := rest[nameEnd:end]
		i += end

		switch {
		case joinTags[name]:
		case spaceTags[name]:
			text.WriteByte(' ')
		default:
			text.WriteByte('\n')
		}
		if headTags[name] {
			if closing && headStart >= 0 {
				heads.WriteString(text.String()[headStart:])
				headStart = -1
			} else if !closing {
				headStart = text.Len()
			}
		}
		if closing {
			continue
		}
		for _, a := range []string{"alt", "title", "placeholder", "aria-label"} {
			if v := attr(attrs, a); v != "" {
				text.WriteByte('\n')
				flow(v)
				text.WriteByte('\n')
			}
		}
		if name == "script" || name == "style" {
			stop := strings.Index(lower[i:], "</"+name)
			if stop < 0 {
				stop = len(src) - i
			}
			if name == "script" {
				body := src[i : i+stop]
				switch scriptKind(attrs) {
				case "text":
					text.WriteString("\n" + body + "\n")
				case "template":
					if templates {
						text.WriteString("\n" + parseHTML(body, false).Text + "\n")
					}
				default:
					code.WriteString(ParseScript(body))
					code.WriteByte('\n')
				}
			}
			i += stop
		}
	}
	return Page{Headings: tidy(heads.String()), Text: tidy(text.String()), Code: tidy(code.String())}
}

// scriptKind tells the script tags that hold a text ("text") or HTML
// ("template") for the page's code to show from those that hold code or JSON.
func scriptKind(attrs string) string {
	typ := strings.ToLower(attr(attrs, "type"))
	for _, k := range [][2]string{
		{"markdown", "text"}, {"plain", "text"}, {"csv", "text"}, {"yaml", "text"},
		{"template", "template"}, {"html", "template"}, {"handlebars", "template"}, {"mustache", "template"}, {"tmpl", "template"},
	} {
		if strings.Contains(typ, k[0]) {
			return k[1]
		}
	}
	return "code"
}

func isASCIILetter(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }

// asciiLower keeps byte offsets, unlike strings.ToLower.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// tagEnd is the offset after the tag's ">", skipping quoted values.
func tagEnd(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case '>':
			return i + 1
		case '=':
			j := i + 1
			for j < len(s) && (s[j] == ' ' || s[j] == '\n') {
				j++
			}
			if j < len(s) && (s[j] == '"' || s[j] == '\'') {
				if q := strings.IndexByte(s[j+1:], s[j]); q >= 0 {
					i = j + 1 + q
				}
			}
		}
		i++
	}
	return len(s)
}

// attr is the value of an attribute in a tag's source.
func attr(tag, name string) string {
	for from := 0; ; {
		i := strings.Index(tag[from:], name+"=")
		if i < 0 {
			return ""
		}
		i += from
		from = i + len(name) + 1
		if i == 0 || !strings.ContainsRune(" \t\r\n", rune(tag[i-1])) || from >= len(tag) {
			continue
		}
		if q := tag[from]; q == '"' || q == '\'' {
			if end := strings.IndexByte(tag[from+1:], q); end >= 0 {
				return tag[from+1 : from+1+end]
			}
		} else if end := strings.IndexAny(tag[from:], " \t\r\n>"); end > 0 {
			return tag[from : from+end]
		}
	}
}

// ParseScript returns the texts in JavaScript or JSON source, one per line:
// the string literals that read like words rather than code.
func ParseScript(src string) string {
	s := scriptScanner{src: src}
	s.code(0, 0)
	return string(s.out)
}

// scriptScanner finds the string literals of a script. It is not a parser:
// it only tells apart strings, templates, comments and regular expressions.
type scriptScanner struct {
	src string
	out []byte
	// noTemplates is set after a backquote that nothing closes: the others
	// are then skipped, so that the source is read again at most once.
	noTemplates bool
}

// maxNesting bounds the templates inside the placeholders of other templates.
const maxNesting = 50

// hole stands for a placeholder, "${…}", in the text of a template.
const hole = "\x00"

// code reads from src[i]. Inside a template (depth > 0) it stops at the "}"
// that ends the placeholder and returns the offset after it; ok is false when
// there is none.
func (s *scriptScanner) code(i, depth int) (end int, ok bool) {
	src := s.src
	var (
		start  = i
		last   = -1    // offset of the last character that is no space or comment
		braces = 0     // open ones
		parens []bool  // for each open one: is it the condition of an if, a while…
		cond   = false // whether the last ")" closed such a condition
	)
	for ; i < len(src); i++ {
		switch c := src[i]; c {
		case ' ', '\t', '\r', '\n':
			continue
		case '{':
			braces++
		case '}':
			if depth > 0 && braces == 0 {
				return i + 1, true
			}
			braces--
		case '(':
			parens = append(parens, last >= start && endsWithWord(src[start:last+1], "if", "while", "for", "with"))
		case ')':
			cond = false
			if n := len(parens); n > 0 {
				cond, parens = parens[n-1], parens[:n-1]
			}
		case '/':
			// "://" is a URL in a string we lost track of.
			if strings.HasPrefix(src[i:], "//") && (i == 0 || src[i-1] != ':') {
				end := strings.IndexByte(src[i:], '\n')
				if end < 0 {
					return 0, false
				}
				i += end
				continue
			}
			if strings.HasPrefix(src[i:], "/*") {
				end := strings.Index(src[i+2:], "*/")
				if end < 0 {
					return 0, false
				}
				i += 2 + end + 1
				continue
			}
			if last < start || startsRegexp(src[start:last+1], cond) {
				if end, ok := regexpEnd(src, i); ok {
					i = end // its quotes and slashes start no string or comment
				}
			}
		case '"', '\'':
			if lit, end, ok := quoted(src, i); ok {
				s.add(lit)
				i = end
			} // else an apostrophe in JSX text
		case '`':
			if s.noTemplates {
				break
			}
			mark := len(s.out)
			if lit, end, ok := s.template(i, depth+1); ok {
				s.add(lit)
				i = end
			} else if s.noTemplates = true; depth > 0 {
				return 0, false // the outermost template reads the source again
			} else {
				s.out = s.out[:mark]
			}
		}
		last = i
	}
	return 0, false
}

// template reads the template literal starting at src[i]; end is its closing
// backquote. The literals inside its placeholders go to out.
func (s *scriptScanner) template(i, depth int) (lit string, end int, ok bool) {
	if depth > maxNesting {
		return "", 0, false
	}
	src := s.src
	var b strings.Builder
	for j := i + 1; j < len(src); {
		switch {
		case src[j] == '`':
			return b.String(), j, true
		case src[j] == '\\':
			j = unescape(&b, src, j)
		case strings.HasPrefix(src[j:], "${"):
			b.WriteString(hole)
			if j, ok = s.code(j+2, depth); !ok {
				return "", 0, false
			}
		default:
			b.WriteByte(src[j])
			j++
		}
	}
	return "", 0, false
}

// add keeps a literal if it is a text.
func (s *scriptScanner) add(lit string) {
	if strings.Contains(lit, "</") || strings.Contains(lit, "/>") {
		lit = ParseHTML(lit).Text
	}
	// "/api/${id}/files" is as much a path as "/api/files".
	if isProse(strings.ReplaceAll(lit, hole, "")) {
		s.out = append(s.out, tidy(strings.ReplaceAll(lit, hole, " "))...)
		s.out = append(s.out, '\n')
	}
}

// startsRegexp tells whether a "/" after this code starts a regular
// expression rather than divides; cond is whether a final ")" closes the
// condition of an if or a loop.
func startsRegexp(before string, cond bool) bool {
	switch c := before[len(before)-1]; {
	case strings.HasSuffix(before, "++"), strings.HasSuffix(before, "--"):
		return false
	case c == ')':
		return cond
	case strings.IndexByte("(,=:[!&|?{};+->~^%*", c) >= 0:
		return true
	}
	return endsWithWord(before, "return", "typeof", "case", "in", "of", "delete", "void", "throw", "else", "do", "await", "yield")
}

// endsWithWord tells whether code ends with one of these keywords.
func endsWithWord(code string, words ...string) bool {
	i := len(code)
	for i > 0 && (isASCIILetter(code[i-1]) || code[i-1] >= '0' && code[i-1] <= '9' || strings.IndexByte("_$.", code[i-1]) >= 0 || code[i-1] >= utf8.RuneSelf) {
		i--
		if len(code)-i > 8 {
			return false // longer than any of them
		}
	}
	return slices.Contains(words, code[i:])
}

// regexpEnd is the offset of the slash that closes the regular expression
// starting at src[i].
func regexpEnd(src string, i int) (end int, ok bool) {
	class := false
	for j := i + 1; j < len(src) && src[j] != '\n'; j++ {
		switch src[j] {
		case '\\':
			j++
		case '[':
			class = true
		case ']':
			class = false
		case '/':
			if !class {
				return j, true
			}
		}
	}
	return 0, false
}

// quoted reads the string starting at the quote src[i]; end is its closing
// quote.
func quoted(src string, i int) (lit string, end int, ok bool) {
	var b strings.Builder
	for j := i + 1; j < len(src); {
		switch src[j] {
		case src[i]:
			return b.String(), j, true
		case '\n':
			return "", 0, false
		case '\\':
			j = unescape(&b, src, j)
		default:
			b.WriteByte(src[j])
			j++
		}
	}
	return "", 0, false
}

// unescape writes what the escape sequence at src[i] stands for and returns
// the offset after it.
func unescape(b *strings.Builder, src string, i int) int {
	if i+1 >= len(src) {
		return len(src)
	}
	switch c := src[i+1]; c {
	case 'n', 'r', 't', '\n':
		b.WriteByte(' ')
	case 'x', 'u':
		if r, end, ok := escapedRune(src, i); ok {
			// A character beyond U+FFFF can be written as two halves.
			if utf16.IsSurrogate(r) {
				if low, lowEnd, ok := escapedRune(src, end); ok && utf16.DecodeRune(r, low) != unicode.ReplacementChar {
					r, end = utf16.DecodeRune(r, low), lowEnd
				}
			}
			b.WriteRune(r)
			return end
		}
		b.WriteByte(c)
	default:
		b.WriteByte(c)
	}
	return i + 2
}

// escapedRune reads \xHH, \uHHHH or \u{H…} at src[i].
func escapedRune(src string, i int) (r rune, end int, ok bool) {
	rest := src[i:]
	var digits string
	switch {
	case strings.HasPrefix(rest, "\\x") && len(rest) >= 4:
		digits, end = rest[2:4], i+4
	case strings.HasPrefix(rest, "\\u{"):
		n := strings.IndexByte(rest[:min(len(rest), 12)], '}')
		if n < 0 {
			return 0, 0, false
		}
		digits, end = rest[3:n], i+n+1
	case strings.HasPrefix(rest, "\\u") && len(rest) >= 6:
		digits, end = rest[2:6], i+6
	}
	v, err := strconv.ParseUint(digits, 16, 32)
	if err != nil || v > unicode.MaxRune {
		return 0, 0, false
	}
	return rune(v), end, true
}

// isProse tells a text from a selector, a class list or a path: letters with
// an accent, a capital or a space, and no code punctuation.
func isProse(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 3 || strings.HasPrefix(s, "data:") || strings.HasPrefix(s, "use ") {
		return false
	}
	if !strings.ContainsFunc(s, unicode.IsLetter) {
		return false
	}
	if strings.ContainsFunc(s, unicode.IsSpace) {
		return !strings.ContainsAny(s[:min(len(s), 200)], "{}") || len(s) > 200
	}
	first, _ := utf8.DecodeRuneInString(s)
	if strings.ContainsAny(s, "{}<>=;_/#.()[]$") {
		return false
	}
	return unicode.IsUpper(first) || strings.ContainsFunc(s, func(r rune) bool { return r > 127 })
}

// tidy collapses spaces and drops empty lines.
func tidy(s string) string {
	var out []string
	for l := range strings.SplitSeq(s, "\n") {
		if l = strings.Join(strings.Fields(l), " "); l != "" {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}
