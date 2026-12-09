package books

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

// svgHeaders: page SVGs come from digi4school, never let one run script on our origin when opened directly.
var svgHeaders = map[string]string{
	"Content-Security-Policy": "default-src 'none'; img-src data:; style-src 'unsafe-inline'; sandbox",
	"Cache-Control":           "private, max-age=31536000, immutable",
	"X-Content-Type-Options":  "nosniff",
}

func notFound(detail string) error { return core.Errf(404, "not_found", detail) }

func pathInt(r *http.Request, name, field string) (int, error) {
	n, err := strconv.Atoi(r.PathValue(name))
	if err != nil {
		return 0, core.Errf(400, "bad_request", field+": Input should be a valid integer, unable to parse string as an integer")
	}
	return n, nil
}

// logged logs a books error like main.py's handler before it is answered.
func (b *Books) logged(r *http.Request, err error) error {
	var be *Error
	if errors.As(err, &be) && !be.NotConnected() {
		b.log.Warn("books request failed", "path", r.URL.Path, "code", be.Code, "err", be.Msg)
	}
	return err
}

func (b *Books) jsonRoute(f func(r *http.Request) (any, error)) http.Handler {
	return b.d.Guard(core.JSONH(func(r *http.Request) (any, error) {
		v, err := f(r)
		if err != nil {
			return nil, b.logged(r, err)
		}
		return v, nil
	}))
}

func (b *Books) fileRoute(f func(w http.ResponseWriter, r *http.Request) error) http.Handler {
	return b.d.Guard(core.H(func(w http.ResponseWriter, r *http.Request) error {
		if err := f(w, r); err != nil {
			return b.logged(r, err)
		}
		return nil
	}))
}

// Routes registers /api/books (all behind the app login).
func (b *Books) Routes(mux *http.ServeMux) {
	mux.Handle("GET /api/books", b.jsonRoute(b.routeShelf))
	mux.Handle("GET /api/books/login", b.jsonRoute(func(*http.Request) (any, error) { return b.Status(), nil }))
	mux.Handle("POST /api/books/login", b.jsonRoute(b.routeSetLogin))
	mux.Handle("GET /api/books/search", b.jsonRoute(b.routeSearch))
	mux.Handle("POST /api/books/{id}/open", b.jsonRoute(b.routeOpen))
	mux.Handle("GET /api/books/{id}", b.jsonRoute(b.routeBook))
	mux.Handle("DELETE /api/books/{id}", b.jsonRoute(b.routeRemove))
	mux.Handle("GET /api/books/{id}/pages/{file}", b.fileRoute(b.routePage))
	mux.Handle("GET /api/books/{id}/text/{n}", b.jsonRoute(b.routeText))
	mux.Handle("GET /api/books/{id}/cover.jpg", b.fileRoute(b.routeCover))
}

func (b *Books) routeShelf(r *http.Request) (any, error) {
	refresh, err := core.QueryBool(r, "refresh")
	if err != nil {
		return nil, err
	}
	books, err := b.Shelf(r.Context(), refresh)
	if err != nil {
		return nil, err
	}
	st := b.Status()
	return core.O{{K: "configured", V: st.Configured}, {K: "user", V: st.User}, {K: "blocked", V: st.Blocked}, {K: "books", V: books}}, nil
}

func (b *Books) routeSetLogin(r *http.Request) (any, error) {
	body, err := core.ReadBody(r)
	if err != nil {
		return nil, err
	}
	a := core.Args(body)
	str := func(k string) string {
		if !a.Bool(k) {
			return ""
		}
		return a.Str(k)
	}
	if err := b.SetLogin(r.Context(), str("user"), str("password")); err != nil {
		return nil, err
	}
	return core.O{{K: "ok", V: true}}, nil
}

type searchHit struct {
	Hit
	Title string `json:"title"`
}

func (b *Books) routeSearch(r *http.Request) (any, error) {
	q, err := core.Query(r, "q")
	if err != nil {
		return nil, err
	}
	book, err := core.QueryInt(r, "book", 0)
	if err != nil {
		return nil, err
	}
	hits := b.Search(q, int(book), 200)
	titles := map[int]string{}
	if book == 0 {
		shelf, err := b.Shelf(r.Context(), false)
		if err != nil {
			return nil, err
		}
		for _, s := range shelf {
			if _, ok := titles[s.ID]; !ok {
				titles[s.ID] = s.Title
			}
		}
	}
	out := make([]searchHit, len(hits))
	for i, h := range hits {
		out[i] = searchHit{h, titles[h.Book]}
	}
	return out, nil
}

// bookShape is the answer of open and book.
func bookShape(m *Meta, st State) core.O {
	pages := make([]PageInfo, 0, len(m.Pages))
	pages = append(pages, m.Pages...)
	toc := m.Toc
	if toc == nil {
		toc = []TocItem{}
	}
	return core.O{
		{K: "id", V: m.ID}, {K: "title", V: m.Title}, {K: "publisher", V: m.Publisher},
		{K: "pages", V: pages}, {K: "toc", V: toc},
		{K: "state", V: st.State}, {K: "done", V: st.Done}, {K: "error", V: st.Error}, {K: "text", V: st.Text},
	}
}

func (b *Books) shelfBook(ctx context.Context, id int) (*ShelfBook, error) {
	shelf, err := b.Shelf(ctx, false)
	if err != nil {
		return nil, err
	}
	for i := range shelf {
		if shelf[i].ID == id {
			return &shelf[i], nil
		}
	}
	return nil, nil
}

func (b *Books) routeOpen(r *http.Request) (any, error) {
	id, err := pathInt(r, "id", "book_id")
	if err != nil {
		return nil, err
	}
	sb, err := b.shelfBook(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if sb == nil {
		return nil, notFound("No such book on the shelf")
	}
	b.Ensure(sb.remote(), false)
	m := b.Meta(id)
	if m == nil {
		m = &Meta{ID: id, Title: sb.Title, Publisher: sb.Publisher}
	}
	return bookShape(m, b.LocalState(id)), nil
}

func (b *Books) routeBook(r *http.Request) (any, error) {
	id, err := pathInt(r, "id", "book_id")
	if err != nil {
		return nil, err
	}
	m := b.Meta(id)
	if m == nil {
		return nil, notFound("Book not downloaded")
	}
	return bookShape(m, b.LocalState(id)), nil
}

func (b *Books) routeRemove(r *http.Request) (any, error) {
	id, err := pathInt(r, "id", "book_id")
	if err != nil {
		return nil, err
	}
	if err := b.Remove(id); err != nil {
		return nil, err
	}
	return core.O{{K: "ok", V: true}}, nil
}

// known checks that page n of a downloaded book exists.
func (b *Books) known(id, n int) error {
	m := b.Meta(id)
	if m == nil {
		return notFound("Book not downloaded")
	}
	if n < 1 || n > len(m.Pages) {
		return notFound("No such page")
	}
	return nil
}

func serveFile(w http.ResponseWriter, r *http.Request, path, mime string, headers map[string]string, missing string) error {
	f, err := os.Open(path)
	if err != nil {
		return notFound(missing)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return notFound(missing)
	}
	w.Header().Set("Content-Type", mime)
	for k, v := range headers {
		w.Header().Set(k, v)
	}
	http.ServeContent(w, r, "", st.ModTime(), f)
	return nil
}

func (b *Books) routePage(w http.ResponseWriter, r *http.Request) error {
	file := r.PathValue("file")
	if !strings.HasSuffix(file, ".svg") {
		return notFound("Not found")
	}
	id, err := pathInt(r, "id", "book_id")
	if err != nil {
		return err
	}
	n, err := strconv.Atoi(strings.TrimSuffix(file, ".svg"))
	if err != nil {
		return notFound("Not found")
	}
	if err := b.known(id, n); err != nil {
		return err
	}
	return serveFile(w, r, b.pageFile(id, n), "image/svg+xml", svgHeaders, "Page not downloaded yet")
}

func (b *Books) routeText(r *http.Request) (any, error) {
	id, err := pathInt(r, "id", "book_id")
	if err != nil {
		return nil, err
	}
	n, err := pathInt(r, "n", "n")
	if err != nil {
		return nil, err
	}
	if err := b.known(id, n); err != nil {
		return nil, err
	}
	return b.Runs(id, n)
}

func (b *Books) routeCover(w http.ResponseWriter, r *http.Request) error {
	id, err := pathInt(r, "id", "book_id")
	if err != nil {
		return err
	}
	return serveFile(w, r, b.coverFile(id), "image/jpeg", map[string]string{"Cache-Control": "private, max-age=86400"}, "No cover")
}

// ---- MCP tools ----

func marks(s string) string { return strings.NewReplacer(MarkOn, "[", MarkOff, "]").Replace(s) }

func (b *Books) find(ctx context.Context, id int) (*ShelfBook, error) {
	sb, err := b.shelfBook(ctx, id)
	if err != nil {
		return nil, err
	}
	if sb == nil {
		return nil, berr("not_found", "No book %d on the shelf (books_list shows the ids)", id)
	}
	return sb, nil
}

const waitTimeout = 120 * time.Second

func (b *Books) listTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	id, err := a.Int("book_id", 0)
	if err != nil {
		return nil, err
	}
	if id != 0 {
		sb, err := b.find(ctx, id)
		if err != nil {
			return nil, err
		}
		m, err := b.WaitText(ctx, sb.remote(), waitTimeout)
		if err != nil {
			return nil, err
		}
		labels := make([]string, len(m.Pages))
		for i, p := range m.Pages {
			labels[i] = p.Label
		}
		printed := ""
		if len(labels) > 0 {
			printed = labels[0] + " … " + labels[len(labels)-1]
		}
		toc := []any{}
		for _, t := range m.Toc {
			if t.Page <= len(labels) && t.Page >= 1 {
				toc = append(toc, core.O{{K: "title", V: t.Title}, {K: "page", V: labels[t.Page-1]}})
			}
		}
		return core.TextResult(pyIndent(core.O{
			{K: "id", V: sb.ID}, {K: "title", V: sb.Title}, {K: "pages", V: len(labels)},
			{K: "printed_pages", V: printed}, {K: "has_text", V: m.Text}, {K: "toc", V: toc},
		})), nil
	}
	shelf, err := b.Shelf(ctx, false)
	if err != nil {
		return nil, err
	}
	out := []any{}
	for _, s := range shelf {
		var pages any
		if s.Pages != 0 {
			pages = s.Pages
		}
		downloaded := s.State == "ready" || s.State == "text" || s.State == "partial"
		out = append(out, core.O{{K: "id", V: s.ID}, {K: "title", V: s.Title}, {K: "publisher", V: s.Publisher},
			{K: "downloaded", V: downloaded}, {K: "pages", V: pages}})
	}
	return core.TextResult(pyIndent(out)), nil
}

func (b *Books) searchTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	query, err := a.MustStr("query")
	if err != nil {
		return nil, err
	}
	id, err := a.Int("book_id", 0)
	if err != nil {
		return nil, err
	}
	limit, err := a.Int("limit", 20)
	if err != nil {
		return nil, err
	}
	if id != 0 {
		sb, err := b.find(ctx, id)
		if err != nil {
			return nil, err
		}
		if _, err := b.WaitText(ctx, sb.remote(), waitTimeout); err != nil {
			return nil, err
		}
	}
	if pyStrip(query) == "" {
		return nil, berr("bad_request", "Give a query")
	}
	if limit == 0 {
		limit = 20
	}
	limit = max(1, min(limit, 100))
	hits := b.Search(query, id, limit+1)
	shelf, err := b.Shelf(ctx, false)
	if err != nil {
		return nil, err
	}
	titles := map[int]string{}
	for _, s := range shelf {
		titles[s.ID] = s.Title
	}
	list := []any{}
	for i, h := range hits {
		if i >= limit {
			break
		}
		list = append(list, core.O{{K: "book_id", V: h.Book}, {K: "book", V: titles[h.Book]}, {K: "page", V: h.Label}, {K: "text", V: marks(h.Snippet)}})
	}
	out := core.O{{K: "hits", V: list}}
	if len(hits) > limit {
		out = append(out, core.KV{K: "more", V: fmt.Sprintf("more than %d hits: narrow the query, give book_id or raise limit (up to 100)", limit)})
	}
	if id == 0 {
		var missing []string
		for _, s := range shelf {
			if !s.Text {
				missing = append(missing, s.Title)
			}
		}
		if len(missing) > 0 {
			shown := missing[:min(12, len(missing))]
			out = append(out, core.KV{K: "not_searched", V: fmt.Sprintf("%d books never opened (no text yet); give book_id to load one: ", len(missing)) + strings.Join(shown, "; ")})
		}
	}
	return core.TextResult(pyIndent(out)), nil
}

// pageIndex is the viewer page (1-based) of a printed label.
func pageIndex(labels []string, want string) (int, error) {
	want = pyStrip(want)
	for i, l := range labels {
		if l == want {
			return i + 1, nil
		}
	}
	low := strings.ToLower(want)
	for i, l := range labels {
		if strings.ToLower(l) == low {
			return i + 1, nil
		}
	}
	return 0, berr("not_found", "No printed page %s (pages run %s … %s)", pyRepr(want), label(labels, 1), label(labels, 0))
}

var reLevel = regexp.MustCompile(`^\s*(\d+(?:\.\d+)*)`)

func level(title string) int {
	m := reLevel.FindStringSubmatch(title)
	if m == nil {
		return 0
	}
	return strings.Count(m[1], ".")
}

func (b *Books) readTool(ctx context.Context, a core.Args) ([]core.Content, error) {
	id, err := a.MustInt("book_id")
	if err != nil {
		return nil, err
	}
	offset, err := a.Int("offset", 0)
	if err != nil {
		return nil, err
	}
	maxChars, err := a.Int("max_chars", 30000)
	if err != nil {
		return nil, err
	}
	sb, err := b.find(ctx, id)
	if err != nil {
		return nil, err
	}
	m, err := b.WaitText(ctx, sb.remote(), waitTimeout)
	if err != nil {
		return nil, err
	}
	labels := make([]string, len(m.Pages))
	for i, p := range m.Pages {
		labels[i] = p.Label
	}
	if !m.Text {
		return nil, berr("no_text", "This book has no text layer")
	}
	chapter, pages := pyStrip(a.Str("chapter")), pyStrip(a.Str("pages"))
	offset = max(0, offset)
	var first, last int
	switch {
	case chapter != "":
		toc, low := m.Toc, strings.ToLower(chapter)
		hit := -1
		for i, t := range toc {
			if strings.HasPrefix(strings.ToLower(t.Title), low) {
				hit = i
				break
			}
		}
		if hit < 0 {
			for i, t := range toc {
				if strings.Contains(strings.ToLower(t.Title), low) {
					hit = i
					break
				}
			}
		}
		if hit < 0 {
			return nil, berr("not_found", "No chapter %s in the table of contents (books_list with book_id shows it)", pyRepr(chapter))
		}
		first = toc[hit].Page
		if first > len(labels) { // a contents entry past the last page: nothing to read (was "72-")
			return nil, berr("not_found", "Chapter %s starts after the last page (pages run %s … %s)", pyRepr(toc[hit].Title), label(labels, 1), label(labels, 0))
		}
		first = max(first, 1)
		lvl := level(toc[hit].Title)
		next := len(labels) + 1
		for _, t := range toc[hit+1:] {
			if level(t.Title) <= lvl && t.Page > first {
				next = t.Page
				break
			}
		}
		last = min(max(first, next-1), len(labels)) // the next entry may lie past the last page
	case pages != "":
		x, y, _ := strings.Cut(pages, "-")
		if pyStrip(x) == "" {
			return nil, berr("bad_request", "pages is a printed page or a range like 12-15")
		}
		if first, err = pageIndex(labels, x); err != nil {
			return nil, err
		}
		last = first
		if pyStrip(y) != "" {
			if last, err = pageIndex(labels, y); err != nil {
				return nil, err
			}
		}
		if last < first {
			first, last = last, first
		}
	default:
		return nil, berr("bad_request", "Give pages (printed, like 12 or 12-15) or chapter")
	}
	capped := last > first+59
	last = min(last, first+59)
	rows, err := b.Texts(id, first, last)
	if err != nil {
		return nil, err
	}
	parts := make([]string, len(rows))
	for i, p := range rows {
		parts[i] = "--- page " + p.Label + " ---\n" + p.Text
	}
	body := []rune(strings.Join(parts, "\n\n"))
	if maxChars == 0 {
		maxChars = 30000
	}
	maxChars = max(200, min(maxChars, 100000))
	lo, hi := min(offset, len(body)), min(offset+maxChars, len(body))
	out := core.O{{K: "book", V: m.Title}, {K: "pages", V: label(labels, first) + "-" + label(labels, last)}, {K: "text", V: string(body[lo:hi])}}
	if capped {
		out = append(out, core.KV{K: "capped", V: "only 60 pages per call: read on from page " + label(labels, last+1)})
	}
	if offset+maxChars < len(body) {
		out = append(out, core.KV{K: "next_offset", V: offset + maxChars})
	}
	return core.TextResult(pyIndent(out)), nil
}

// label is labels[n-1] (Python index; n beyond the end only happens for an empty book).
func label(labels []string, n int) string {
	if n >= 1 && n <= len(labels) {
		return labels[n-1]
	}
	if n == 0 && len(labels) > 0 { // labels[-1]
		return labels[len(labels)-1]
	}
	return ""
}

// Tools are books_list, books_search, books_read (all read only).
func (b *Books) Tools() []core.Tool {
	return []core.Tool{
		{
			Name: "books_list",
			Description: "School books (digi4school): without book_id every book on the shelf with id and whether it is downloaded; with book_id " +
				"that book's table of contents with printed page numbers (loads the book first if needed, up to two minutes).",
			Properties: `{"book_id": {"type": "integer"}}`,
			Required:   []string{},
			Kind:       core.Read,
			Handler:    b.listTool,
		},
		{
			Name: "books_search",
			Description: "School books: full text search (word prefixes, umlauts optional). Hits with book, printed page and a snippet, [marked]. " +
				"Without book_id it searches every downloaded book; with book_id that book (loaded first if needed).",
			Properties: `{"query": {"type": "string"}, "book_id": {"type": "integer"}, "limit": {"type": "integer"}}`,
			Required:   []string{"query"},
			Kind:       core.Read,
			Handler:    b.searchTool,
		},
		{
			Name: "books_read",
			Description: "School books: text of printed pages (pages '12' or '12-15', as printed in the book, up to 60 pages) or of a chapter " +
				"from the table of contents (chapter '1.2' or a title). Long text is paged with offset (next_offset of the call before). " +
				"Text only: figures and layout are not in it.",
			Properties: `{"book_id": {"type": "integer"}, "pages": {"type": "string"}, "chapter": {"type": "string"}, "offset": {"type": "integer"}, "max_chars": {"type": "integer"}}`,
			Required:   []string{"book_id"},
			Kind:       core.Read,
			Handler:    b.readTool,
		},
	}
}

// ---- Python output helpers ----

// pyIndent is json.dumps(v, ensure_ascii=False, indent=1) for core.O, []any and leaves.
func pyIndent(v any) string {
	var sb strings.Builder
	indentTo(&sb, v, 0)
	return sb.String()
}

func indentTo(sb *strings.Builder, v any, depth int) {
	pad := func(d int) { sb.WriteString("\n" + strings.Repeat(" ", d)) }
	switch x := v.(type) {
	case core.O:
		if len(x) == 0 {
			sb.WriteString("{}")
			return
		}
		sb.WriteByte('{')
		for i, kv := range x {
			if i > 0 {
				sb.WriteByte(',')
			}
			pad(depth + 1)
			sb.WriteString(core.PyJSON(kv.K) + ": ")
			indentTo(sb, kv.V, depth+1)
		}
		pad(depth)
		sb.WriteByte('}')
	case []any:
		if len(x) == 0 {
			sb.WriteString("[]")
			return
		}
		sb.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				sb.WriteByte(',')
			}
			pad(depth + 1)
			indentTo(sb, e, depth+1)
		}
		pad(depth)
		sb.WriteByte(']')
	default:
		sb.WriteString(core.PyJSON(x))
	}
}

// pyRepr is repr(s) for a str.
func pyRepr(s string) string {
	q := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = `"`
	}
	var sb strings.Builder
	sb.WriteString(q)
	for _, r := range s {
		switch {
		case r == '\\':
			sb.WriteString(`\\`)
		case string(r) == q:
			sb.WriteString(`\` + q)
		case r == '\n':
			sb.WriteString(`\n`)
		case r == '\r':
			sb.WriteString(`\r`)
		case r == '\t':
			sb.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&sb, `\x%02x`, r)
		default:
			sb.WriteRune(r)
		}
	}
	sb.WriteString(q)
	return sb.String()
}
