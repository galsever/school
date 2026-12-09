package moodle

import (
	"github.com/galsever/school/server-go/internal/core"

	"html"
	"regexp"
	"strings"
	"unicode"

	xhtml "golang.org/x/net/html"
)

var (
	blocks = map[string]bool{"p": true, "div": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "table": true, "ul": true, "ol": true}
	skips  = map[string]bool{"script": true, "style": true, "head": true}
)

// textParser is moodle.py's _Text (an HTMLParser).
type textParser struct {
	out   []string
	skip  int
	links []string
}

func (p *textParser) last() string {
	if len(p.out) == 0 {
		return ""
	}
	return p.out[len(p.out)-1]
}

func endsSpace(s string) bool { return strings.HasSuffix(s, " ") || strings.HasSuffix(s, "\n") }

func (p *textParser) start(tag string, attrs map[string]string) {
	switch {
	case skips[tag]:
		p.skip++
	case tag == "br":
		p.out = append(p.out, "\n")
	case tag == "li":
		p.out = append(p.out, "\n- ")
	case blocks[tag] || tag == "tr":
		p.out = append(p.out, "\n")
	case tag == "td" || tag == "th":
		p.out = append(p.out, " | ")
	case tag == "a":
		p.links = append(p.links, attrs["href"])
	case tag == "img" && attrs["alt"] != "":
		p.out = append(p.out, "[image: "+attrs["alt"]+"]")
	}
}

func (p *textParser) end(tag string) {
	switch {
	case skips[tag]:
		if p.skip > 0 {
			p.skip--
		}
	case blocks[tag]:
		p.out = append(p.out, "\n")
	case tag == "a" && len(p.links) > 0:
		href := p.links[len(p.links)-1]
		p.links = p.links[:len(p.links)-1]
		tail := p.out
		if len(tail) > 3 {
			tail = tail[len(tail)-3:]
		}
		if href != "" && !strings.HasPrefix(href, "#") && !strings.Contains(strings.Join(tail, ""), href) {
			p.out = append(p.out, " ("+href+")")
		}
	}
}

func (p *textParser) data(d string) {
	if p.skip > 0 || strings.TrimSpace(d) == "" {
		if p.skip == 0 && d != "" && len(p.out) > 0 && !endsSpace(p.last()) {
			p.out = append(p.out, " ")
		}
		return
	}
	r := []rune(d)
	lead := ""
	if unicode.IsSpace(r[0]) && len(p.out) > 0 && !endsSpace(p.last()) {
		lead = " "
	}
	trail := ""
	if unicode.IsSpace(r[len(r)-1]) {
		trail = " "
	}
	p.out = append(p.out, lead+strings.Join(strings.Fields(d), " ")+trail)
}

var manyNewlines = regexp.MustCompile(`\n{3,}`)

// htmlText is Moodle HTML (intros, summaries, feedback) as readable plain text.
func htmlText(s string) string {
	if !strings.Contains(s, "<") && !strings.Contains(s, "&") {
		return strings.TrimSpace(s)
	}
	p := &textParser{}
	z := xhtml.NewTokenizer(strings.NewReader(s))
	for {
		tt := z.Next()
		if tt == xhtml.ErrorToken {
			break
		}
		t := z.Token()
		switch tt {
		case xhtml.TextToken:
			p.data(t.Data)
		case xhtml.StartTagToken, xhtml.SelfClosingTagToken:
			attrs := map[string]string{}
			for _, a := range t.Attr {
				attrs[a.Key] = a.Val
			}
			p.start(t.Data, attrs)
			if tt == xhtml.SelfClosingTagToken {
				p.end(t.Data)
			}
		case xhtml.EndTagToken:
			p.end(t.Data)
		}
	}
	lines := strings.Split(strings.Join(p.out, ""), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSpace(l)
	}
	return strings.TrimSpace(manyNewlines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

// viewURL is the hub address that streams a Moodle file to the browser.
func viewURL(fileURL string) string {
	return "/api/moodle/file?url=" + core.Quote(fileURL, "")
}

// embedRe is moodle.py's _EMBED without the backreference: one branch per quote.
var embedRe = regexp.MustCompile(`(?i)\b(src|href)=(?:"(https?://[^"']+?/(?:webservice/)?pluginfile\.php/[^"']*)"|'(https?://[^"']+?/(?:webservice/)?pluginfile\.php/[^"']*)')`)

// localHTML is Moodle HTML for the website: embedded files and images point at the hub (they need the key).
func localHTML(s string) string {
	return embedRe.ReplaceAllStringFunc(s, func(match string) string {
		g := embedRe.FindStringSubmatch(match)
		u := g[2]
		if u == "" {
			u = g[3]
		}
		return g[1] + `="` + viewURL(html.UnescapeString(u)) + `"`
	})
}
