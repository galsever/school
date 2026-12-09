package books

// Books against a fake digi4school (an http.RoundTripper over httptest recorders, no network): login, blocked
// login, shelf, LTI hops, download, text, search, routes, MCP. Port of server/tests/test_books.py; the book
// text is made up.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

const index = `<html><head><meta name="pageLabels" content="U1,1,2"/></head><body><script>IDRViewer.makeNavBar(3,'.svg')</script></body></html>`

// svg: rows of (x, baseline, letters), one <use> per letter, 5 px apart.
func svg(rows [][3]int, image bool) string {
	var uses strings.Builder
	for _, r := range rows {
		for i := 0; i < r[2]; i++ {
			fmt.Fprintf(&uses, `<use xlink:href="#f0_a" transform="matrix(9,0,0,9,%d,%d)"/>`, r[0]+5*i, r[1])
		}
	}
	img := ""
	if image {
		img = `<image x="0" y="0" width="10" height="10" xlink:href="img/a.png" />`
	}
	return `<svg viewBox="0 0 100 140" xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink"><defs><path id="f0_a" d="M0,0"/></defs>` + uses.String() + img + `</svg>`
}

// content.xml sits 5 px right and 7 px down of the SVG (media box vs crop box)
const content = `<?xml version="1.0"?><pdf2xml>
<page number="1" position="absolute" top="0" left="0" height="150" width="110">
<text top="18" left="15" width="40" height="10" font="0">Titelseite</text>
<text top="38" left="15" width="40" height="10" font="0">Schulbuch</text>
</page>
<page number="2" position="absolute" top="0" left="0" height="150" width="110">
<text top="18" left="15" width="45" height="10" font="0"><b>Größenvergleich</b></text>
<text top="38" left="15" width="40" height="10" font="0">Bilanzsumme &amp; Co</text>
</page>
<page number="3" position="absolute" top="0" left="0" height="150" width="110">
<text top="18" left="15" width="40" height="10" font="0">Kostenrechnung</text>
<text top="38" left="15" width="40" height="10" font="0">Deckungsbeitrag</text>
</page>
</pdf2xml>`

var pagesSVG = map[int]string{
	1: svg([][3]int{{10, 21, 10}, {10, 41, 9}}, false),
	2: svg([][3]int{{10, 21, 15}, {10, 41, 14}}, true),
	3: svg([][3]int{{10, 21, 14}, {10, 41, 15}}, false),
}

type fakeD4S struct {
	mu             sync.Mutex
	password       string
	logins         int
	viewerSessions int
	dropViewerOnce bool
	hits           []string
	panicOn        string // a request whose path ends like this panics in the client (D2 tests)
}

func (f *fakeD4S) RoundTrip(r *http.Request) (*http.Response, error) {
	if f.panicOn != "" && strings.HasSuffix(r.URL.Path, f.panicOn) {
		panic("boom in " + f.panicOn)
	}
	rec := httptest.NewRecorder()
	f.serve(rec, r)
	res := rec.Result()
	res.Request = r
	return res, nil
}

func (f *fakeD4S) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	host, path := r.URL.Host, r.URL.Path
	cookies := r.Header.Get("Cookie")
	f.hits = append(f.hits, host+path)
	text := func(status int, s string) {
		w.WriteHeader(status)
		io.WriteString(w, s)
	}
	redirect := func(loc string) {
		w.Header().Set("Location", loc)
		w.WriteHeader(302)
	}
	switch host {
	case "digi4school.at":
		if path == "/br/xhr/login" {
			f.logins++
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "password="+f.password) {
				w.Header().Set("Set-Cookie", "digi4s=s1; Path=/")
				text(200, "OK")
			} else {
				text(200, "KO")
			}
			return
		}
		if !strings.Contains(cookies, "digi4s=s1") {
			text(260, "")
			return
		}
		if path == "/br/xhr/v2/synch" {
			w.Header().Set("Content-Type", "application/json")
			text(200, `{"user": {}, "books": [
				{"id": 14478, "code": "25abc", "title": "Unternehmensrechnung", "publisher": "Trauner"},
				{"id": 14478, "code": "24old", "title": "Unternehmensrechnung", "publisher": "Trauner"},
				{"id": 7585, "code": "24eng", "title": "English", "publisher": "Cambridge"}]}`)
			return
		}
		if path == "/ebook/25abc" {
			text(200, `<form name="ltiLaunchForm" action="https://kat.digi4school.at/lti" method="post" enctype="application/x-www-form-urlencoded">`+
				`<input name="resource_link_id" value="500"/></form>`)
			return
		}
	case "kat.digi4school.at":
		if path == "/lti" {
			text(200, `<form action="https://a.digi4school.at/lti" method="post"><input name="x" value="1"/></form>`)
			return
		}
	case "a.digi4school.at":
		if path == "/lti" {
			f.viewerSessions++
			w.Header().Set("Set-Cookie", fmt.Sprintf("digi4b=v%d; Path=/", f.viewerSessions))
			redirect("/ebook/500/")
			return
		}
		if !strings.Contains(cookies, "digi4b=") || (f.dropViewerOnce && strings.HasSuffix(path, "3.svg")) {
			f.dropViewerOnce = false
			redirect("https://digi4school.at/br/find/500/")
			return
		}
		files := map[string]string{
			"/ebook/500/":                       index,
			"/ebook/500/assets/content.xml":     content,
			"/ebook/500/bookmarks/bookmarks.js": `var bookmarks = [{"title":"1 Kosten","page":2},{"title":"1.1 Teil","page":2},{"title":"2 Ende","page":3}];`,
		}
		if s, ok := files[path]; ok {
			text(200, s)
			return
		}
		if path == "/ebook/500/thumbnails/1.jpg" {
			w.Header().Set("Content-Type", "image/jpeg")
			text(200, "\xff\xd8jpg")
			return
		}
		if path == "/ebook/500/img/a.png" {
			w.Header().Set("Content-Type", "image/png")
			text(200, "PNG")
			return
		}
		for n, body := range pagesSVG {
			if path == fmt.Sprintf("/ebook/500/%d.svg", n) {
				text(200, body)
				return
			}
		}
	}
	text(404, "nope")
}

func newBooks(t *testing.T) (*Books, *fakeD4S) {
	t.Helper()
	t.Setenv("D4S_EMAIL", "")
	t.Setenv("D4S_PASSWORD", "")
	dir := t.TempDir()
	b, err := New(core.Deps{Cfg: &core.Config{DataDir: dir}, Guard: func(h http.Handler) http.Handler { return h }})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeD4S{password: "right"}
	b.transport, b.retryWait, b.pollEvery = f, 0, 5*time.Millisecond
	if err := os.WriteFile(b.loginPath, []byte(`{"email": "me@x.at", "password": "right"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	return b, f
}

func download(t *testing.T, b *Books, id int) {
	t.Helper()
	shelf, err := b.Shelf(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range shelf {
		if s.ID == id {
			b.Ensure(s.remote(), false)
			b.mu.Lock()
			j := b.jobs[id]
			b.mu.Unlock()
			select {
			case <-j.done:
			case <-time.After(20 * time.Second):
				t.Fatal("download hangs")
			}
			return
		}
	}
	t.Fatalf("book %d not on the shelf", id)
}

func TestShelfDedupesAndLogsInOnce(t *testing.T) {
	b, f := newBooks(t)
	books, err := b.Shelf(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(books) != 2 || books[0].ID != 14478 || books[1].ID != 7585 {
		t.Fatalf("shelf %+v", books)
	}
	if books[0].Code != "25abc" || books[0].State != "none" {
		t.Fatalf("first %+v", books[0])
	}
	if f.logins != 1 {
		t.Fatalf("logins %d", f.logins)
	}
}

func TestRejectedLoginIsNeverRetried(t *testing.T) {
	b, f := newBooks(t)
	f.password = "other"
	_, err := b.RemoteShelf(context.Background(), false)
	var be *Error
	if !errors.As(err, &be) || !be.NotConnected() {
		t.Fatalf("err %v", err)
	}
	if !b.Status().Blocked {
		t.Fatal("not blocked")
	}
	b.hasShelf = false
	if _, err := b.RemoteShelf(context.Background(), true); err == nil {
		t.Fatal("no error")
	}
	if f.logins != 1 {
		t.Fatalf("logins %d", f.logins)
	}
	// over HTTP: 409 books_not_connected; the shelf answers the local books only
	if st, code, _ := be.HTTPStatus(); st != 409 || code != "books_not_connected" {
		t.Fatal(st, code)
	}
	if books, err := b.Shelf(context.Background(), true); err != nil || len(books) != 0 {
		t.Fatal(books, err)
	}
}

func TestSetLoginChecksOnce(t *testing.T) {
	b, f := newBooks(t)
	err := b.SetLogin(context.Background(), "me@x.at", "wrong")
	var le *loginError
	if !errors.As(err, &le) || le.msg != "Wrong email or password" {
		t.Fatalf("err %v", err)
	}
	if f.logins != 1 {
		t.Fatalf("logins %d", f.logins)
	}
	if err := b.SetLogin(context.Background(), "me@x.at", "right"); err != nil {
		t.Fatal(err)
	}
	if st := b.Status(); st != (Status{Configured: true, User: "me@x.at", Blocked: false}) {
		t.Fatalf("status %+v", st)
	}
	if err := b.SetLogin(context.Background(), " ", ""); err == nil || err.Error() != "Email and password are needed" {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(b.loginPath); fi.Mode().Perm() != 0o600 {
		t.Fatal(fi.Mode())
	}
}

func TestDownloadPagesTextToc(t *testing.T) {
	b, _ := newBooks(t)
	download(t, b, 14478)
	m := b.Meta(14478)
	if m.State != "ready" || !m.Text {
		t.Fatalf("meta %+v", m)
	}
	var labels []string
	for _, p := range m.Pages {
		labels = append(labels, p.Label)
	}
	if !reflect.DeepEqual(labels, []string{"U1", "1", "2"}) || m.Pages[0].W != 100 || m.Pages[0].H != 140 {
		t.Fatalf("pages %+v", m.Pages)
	}
	if m.Toc[0] != (TocItem{"1 Kosten", 2}) {
		t.Fatalf("toc %+v", m.Toc)
	}
	page2, _ := os.ReadFile(b.pageFile(14478, 2))
	if !strings.Contains(string(page2), "data:image/png;base64,UE5H") || strings.Contains(string(page2), "img/a.png") {
		t.Fatal("image not inlined")
	}
	cover, _ := os.ReadFile(b.coverFile(14478))
	if !bytes.HasPrefix(cover, []byte{0xff, 0xd8}) {
		t.Fatal("cover")
	}
	// text placed on the SVG (content.xml is 5 px right and 7 px down; too few votes here: centred, 2 px off)
	raw, err := b.Runs(14478, 2)
	if err != nil {
		t.Fatal(err)
	}
	var runs [][]any
	if err := json.Unmarshal(raw, &runs); err != nil {
		t.Fatal(err)
	}
	if runs[0][0].(float64) != 10.0 || math.Abs(runs[0][1].(float64)-11.0) > 2 || runs[0][4] != "Größenvergleich" {
		t.Fatalf("runs %v", runs)
	}
	if runs[1][4] != "Bilanzsumme & Co" {
		t.Fatalf("runs %v", runs)
	}
	// files as Python writes them
	meta, _ := os.ReadFile(filepath.Join(b.bookDir(14478), "meta.json"))
	if !strings.HasPrefix(string(meta), `{"id": 14478, "code": "25abc", "title": "Unternehmensrechnung", "publisher": "Trauner", "state": "ready", "text": true, "error": null, "pages": [{"label": "U1", "w": 100.0, "h": 140.0}`) ||
		!strings.HasSuffix(string(meta), `"place": 3}`) {
		t.Fatalf("meta.json %s", meta)
	}
	var stored string
	db, _ := b.index()
	db.QueryRow("SELECT runs FROM page WHERE book=14478 AND n=2").Scan(&stored)
	if !strings.HasPrefix(stored, "[[10.0, ") {
		t.Fatalf("runs column %s", stored)
	}
}

func TestSearchPrefixAndUmlauts(t *testing.T) {
	b, _ := newBooks(t)
	download(t, b, 14478)
	if h := b.Search("grossen", 0, 50); len(h) == 0 || h[0].Page != 2 { // ss finds ß
		t.Fatalf("grossen %+v", h)
	}
	h := b.Search("Größen", 0, 50)
	if len(h) == 0 || h[0].Label != "1" || !strings.Contains(h[0].Snippet, "\x02Größenvergleich\x03") {
		t.Fatalf("Größen %+v", h)
	}
	if h := b.Search("and", 0, 50); len(h) != 0 { // a word, not an operator
		t.Fatalf("and %+v", h)
	}
	if h := b.Search("deckung", 14478, 50); len(h) == 0 || h[0].Label != "2" {
		t.Fatalf("deckung %+v", h)
	}
	if h := b.Search("", 0, 50); len(h) != 0 {
		t.Fatal("empty query")
	}
}

func TestViewerSessionLostReopensBook(t *testing.T) {
	b, f := newBooks(t)
	f.dropViewerOnce = true
	download(t, b, 14478)
	if m := b.Meta(14478); m.State != "ready" {
		t.Fatalf("meta %+v", m)
	}
	if f.viewerSessions != 2 {
		t.Fatalf("sessions %d", f.viewerSessions)
	}
}

func callTool(t *testing.T, b *Books, name string, args core.Args) (string, error) {
	t.Helper()
	for _, tl := range b.Tools() {
		if tl.Name == name {
			// numbers arrive as json.Number like from the MCP
			raw, _ := json.Marshal(args)
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			var a core.Args
			dec.Decode(&a)
			out, err := tl.Handler(context.Background(), a)
			if err != nil {
				return "", err
			}
			return out[0].Text, nil
		}
	}
	t.Fatalf("no tool %s", name)
	return "", nil
}

func mustTool(t *testing.T, b *Books, name string, args core.Args, v any) {
	t.Helper()
	s, err := callTool(t, b, name, args)
	if err != nil {
		t.Fatalf("%s %v: %v", name, args, err)
	}
	if err := json.Unmarshal([]byte(s), v); err != nil {
		t.Fatalf("%s: %v in %s", name, err, s)
	}
}

func TestMCPTools(t *testing.T) {
	b, _ := newBooks(t)
	download(t, b, 14478)
	var listed []map[string]any
	mustTool(t, b, "books_list", core.Args{}, &listed)
	if listed[0]["downloaded"] != true || listed[1]["downloaded"] != false || listed[1]["pages"] != nil {
		t.Fatalf("list %v", listed)
	}
	var toc map[string]any
	mustTool(t, b, "books_list", core.Args{"book_id": 14478}, &toc)
	if first := toc["toc"].([]any)[0].(map[string]any); first["title"] != "1 Kosten" || first["page"] != "1" {
		t.Fatalf("toc %v", toc)
	}
	if toc["printed_pages"] != "U1 … 2" {
		t.Fatalf("toc %v", toc)
	}
	var out map[string]any
	mustTool(t, b, "books_read", core.Args{"book_id": 14478, "pages": "1-2"}, &out)
	if out["pages"] != "1-2" || !strings.Contains(out["text"].(string), "Größenvergleich") || !strings.Contains(out["text"].(string), "Deckungsbeitrag") {
		t.Fatalf("read %v", out)
	}
	out = nil
	mustTool(t, b, "books_read", core.Args{"book_id": 14478, "chapter": "1"}, &out)
	if out["pages"] != "1-1" {
		t.Fatalf("chapter %v", out)
	}
	// a contents entry past the last page answers an error, not "72-"
	m := b.Meta(14478)
	m.Toc = append(m.Toc, TocItem{"Anhang", 72})
	if err := b.writeMeta(m); err != nil {
		t.Fatal(err)
	}
	if _, err := callTool(t, b, "books_read", core.Args{"book_id": 14478, "chapter": "Anhang"}); core.ToolText(err) != "Chapter 'Anhang' starts after the last page (pages run U1 … 2)" {
		t.Fatal(err)
	}
	// the next entry past the last page: the chapter ends at the last page (was a read past the end)
	m.Toc = []TocItem{{"1 Kosten", 3}, {"2 Anhang", 72}}
	if err := b.writeMeta(m); err != nil {
		t.Fatal(err)
	}
	out = nil
	mustTool(t, b, "books_read", core.Args{"book_id": 14478, "chapter": "1"}, &out)
	if out["pages"] != "2-2" || !strings.Contains(out["text"].(string), "--- page 2 ---") || out["capped"] != nil {
		t.Fatalf("chapter past the end %v", out)
	}
	var hits map[string]any
	mustTool(t, b, "books_search", core.Args{"query": "Kosten"}, &hits)
	list := hits["hits"].([]any)
	first := list[0].(map[string]any)
	if first["page"] != "2" || !strings.Contains(hits["not_searched"].(string), "English") {
		t.Fatalf("search %v", hits)
	}
	if !strings.Contains(first["text"].(string), "[Kosten") || strings.Contains(first["text"].(string), "\x02") {
		t.Fatalf("marks %v", first)
	}
	_, err := callTool(t, b, "books_read", core.Args{"book_id": 14478, "pages": "99"})
	var be *Error
	if !errors.As(err, &be) || core.ToolText(err) != "No printed page '99' (pages run U1 … 2)" {
		t.Fatalf("err %v", err)
	}
	var one map[string]any
	mustTool(t, b, "books_search", core.Args{"query": "Kosten", "limit": 1}, &one)
	_, more := one["more"]
	if len(one["hits"].([]any)) != 1 || more != (len(list) > 1) {
		t.Fatalf("limit %v", one)
	}
	for _, bad := range []core.Args{{"pages": "-2"}, {"chapter": "  "}} {
		bad["book_id"] = 14478
		if _, err := callTool(t, b, "books_read", bad); !errors.As(err, &be) {
			t.Fatalf("%v: %v", bad, err)
		}
	}
	out = nil
	mustTool(t, b, "books_read", core.Args{"book_id": 14478, "pages": "1", "offset": -5, "max_chars": 1}, &out)
	if !strings.HasPrefix(out["text"].(string), "--- page 1") {
		t.Fatalf("read %v", out)
	}
	if _, ok := out["capped"]; ok {
		t.Fatal("capped")
	}
	if _, err := callTool(t, b, "books_list", core.Args{"book_id": 1}); err == nil || err.Error() != "No book 1 on the shelf (books_list shows the ids)" {
		t.Fatal(err)
	}
	// required arguments are strict: null is no book 0 and no empty query
	if _, err := callTool(t, b, "books_read", core.Args{"book_id": nil, "pages": "1"}); core.ToolText(err) != "Bad arguments: int() argument must be a string, a bytes-like object or a real number, not 'NoneType'" {
		t.Fatal(core.ToolText(err))
	}
	if _, err := callTool(t, b, "books_search", core.Args{"query": nil}); core.ToolText(err) != "Bad arguments: query must be a string, not 'NoneType'" {
		t.Fatal(core.ToolText(err))
	}
	if _, err := callTool(t, b, "books_search", core.Args{"query": " "}); err == nil || err.Error() != "Give a query" {
		t.Fatal(err)
	}
	tools := b.Tools()
	if len(tools) != 3 || tools[0].Name != "books_list" || tools[2].Required[0] != "book_id" {
		t.Fatal(tools)
	}
	for _, tl := range tools {
		var v map[string]any
		if json.Unmarshal([]byte(tl.Properties), &v) != nil || tl.Kind != core.Read {
			t.Fatal(tl.Name)
		}
	}
}

func TestRoutes(t *testing.T) {
	b, _ := newBooks(t)
	mux := http.NewServeMux()
	b.Routes(mux)
	call := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		mux.ServeHTTP(rec, req)
		return rec
	}
	if r := call("GET", "/api/books/14478", ""); r.Code != 404 || !strings.Contains(r.Body.String(), `"not_found"`) {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := call("POST", "/api/books/999/open", ""); r.Code != 404 {
		t.Fatal(r.Code, r.Body.String())
	}
	r := call("POST", "/api/books/14478/open", "")
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"title":"Unternehmensrechnung"`) {
		t.Fatal(r.Code, r.Body.String())
	}
	b.mu.Lock()
	j := b.jobs[14478]
	b.mu.Unlock()
	<-j.done
	r = call("GET", "/api/books/14478/pages/2.svg", "")
	if r.Code != 200 || r.Header().Get("Content-Security-Policy") != "default-src 'none'; img-src data:; style-src 'unsafe-inline'; sandbox" ||
		r.Header().Get("Cache-Control") != "private, max-age=31536000, immutable" || r.Header().Get("X-Content-Type-Options") != "nosniff" ||
		r.Header().Get("Content-Type") != "image/svg+xml" || !strings.HasPrefix(r.Body.String(), "<svg") {
		t.Fatal(r.Code, r.Header())
	}
	for _, p := range []string{"/api/books/14478/pages/4.svg", "/api/books/14478/pages/0.svg", "/api/books/14478/text/9", "/api/books/1/text/1"} {
		if r := call("GET", p, ""); r.Code != 404 {
			t.Fatal(p, r.Code)
		}
	}
	if r := call("GET", "/api/books/x", ""); r.Code != 400 {
		t.Fatal(r.Code)
	}
	r = call("GET", "/api/books/14478/text/2", "")
	if r.Code != 200 || !strings.HasPrefix(r.Body.String(), "[[10.0,") {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := call("GET", "/api/books/14478/cover.jpg", ""); r.Code != 200 || r.Header().Get("Content-Type") != "image/jpeg" || r.Header().Get("Cache-Control") != "private, max-age=86400" {
		t.Fatal(r.Code, r.Header())
	}
	r = call("GET", "/api/books/search?q=deckung", "")
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"label":"2"`) || !strings.Contains(r.Body.String(), `"title":"Unternehmensrechnung"`) {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := call("GET", "/api/books/search", ""); r.Code != 400 {
		t.Fatal(r.Code)
	}
	r = call("GET", "/api/books", "")
	if r.Code != 200 || !strings.HasPrefix(r.Body.String(), `{"configured":true,"user":"me@x.at","blocked":false,"books":[{"id":14478,"code":"25abc","title":"Unternehmensrechnung","publisher":"Trauner","state":"ready","pages":3,"done":3,"error":null,"cover":true,"text":true}`) {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := call("POST", "/api/books/login", `{"user": "me@x.at", "password": "wrong"}`); r.Code != 400 || !strings.Contains(r.Body.String(), `"error":"books_login"`) {
		t.Fatal(r.Code, r.Body.String())
	}
	if r := call("DELETE", "/api/books/14478", ""); r.Code != 200 {
		t.Fatal(r.Code)
	}
	if b.Meta(14478) != nil || len(b.Search("deckung", 0, 10)) != 0 {
		t.Fatal("not removed")
	}
}

// layout is a page of lines (glyphs 5 apart, baselines 20 apart) and its pdftohtml runs: media box 30 px left and
// 25 px up of the crop box, run top 8 px above the baseline, height 10; content scaled down by scale.
func layout(counts []int, shift [2]float64, scale float64) Sample {
	var s Sample
	for i, n := range counts {
		base := float64(100 + 20*i)
		left := float64(100 + 60*(i%3))
		for k := 0; k < n; k++ {
			s.Points = append(s.Points, Point{left + shift[0] + float64(5*k), base + shift[1]})
		}
		s.Runs = append(s.Runs, Run{(left + 30) / scale, (base - 8 + 25) / scale, float64(5*n) / scale, 10 / scale,
			strings.Repeat("x", n/2) + " " + strings.Repeat("y", n-n/2)})
	}
	return s
}

func checkPlaced(t *testing.T, points []Point, placed []Run) {
	t.Helper()
	rows := map[float64]bool{}
	for _, p := range points {
		rows[round1(p.Y)] = true
	}
	for _, r := range placed {
		onX := false
		for _, p := range points {
			onX = onX || math.Abs(p.X-r.X) < 0.01
		}
		if !rows[round1(r.Top+Baseline*r.H)] || !onX {
			t.Fatalf("run off its glyphs: %v", r)
		}
	}
}

func TestFitOffsetTakesTheRightLine(t *testing.T) {
	// most lines have the same letter count, so the line above and below vote too
	p := layout([]int{12, 12, 13, 12, 12, 14, 12, 12}, [2]float64{}, 1)
	pages := []Sample{p, p, p, p}
	sc, ox, oy, ok := FitOffset(pages)
	if !ok || sc != 1.0 || ox != 30.0 {
		t.Fatal(sc, ox, oy, ok)
	}
	for _, pg := range pages {
		checkPlaced(t, pg.Points, PlacePage(pg.Points, transform(pg.Runs, 1, ox, oy)))
	}
	if _, _, _, ok := FitOffset(nil); ok {
		t.Fatal("empty fits")
	}
}

func TestFitOffsetScaleAndPageShift(t *testing.T) {
	counts := []int{12, 15, 11, 13, 16, 12, 14, 9}
	p := layout(counts, [2]float64{}, 1.05)
	sc, ox, oy, ok := FitOffset([]Sample{p, p, p, p}, 1.0, 1.05)
	if !ok || sc != 1.05 {
		t.Fatal(sc, ox, oy, ok)
	}
	// one page cropped 6 px further right and 9 px lower than the others: PlacePage finds it
	shifted := layout(counts, [2]float64{6, 9}, 1.05)
	checkPlaced(t, shifted.Points, PlacePage(shifted.Points, transform(shifted.Runs, sc, ox, oy)))
}

func TestPageTextJoinsWords(t *testing.T) {
	runs := []Run{{0, 10, 40, 10, "Die Halb-"}, {0, 30, 40, 10, "wertszeit von CO"}, {40.5, 33, 4, 7, "2"}, {0, 50, 30, 10, "Arbeit­nehmer"}}
	if s := PageText(runs); s != "Die Halbwertszeit von CO2\nArbeitnehmer" {
		t.Fatalf("%q", s)
	}
	if s := PageText([]Run{{0, 10, 20, 10, "Nord-"}, {0, 30, 20, 10, "Süd"}}); s != "Nord-\nSüd" {
		t.Fatalf("%q", s)
	}
}

func TestSnapRunsToGlyphRows(t *testing.T) {
	var points []Point
	for i := 0; i < 5; i++ {
		points = append(points, Point{float64(10 + 5*i), 50})
	}
	snapped := snapRuns(points, []Run{{10.5, 39, 30, 10, "Hallo"}, {300, 39, 30, 10, "fern"}}, -1, true)
	if snapped[0].Top != 42.0 { // baseline 50 = top + 0.8 * 10
		t.Fatal(snapped[0])
	}
	if snapped[1].Top != 39 { // no glyph where it starts: unchanged
		t.Fatal(snapped[1])
	}
}

func TestFTSQuery(t *testing.T) {
	if q := FTSQuery("Straße CO2"); q != `("Strasse"* OR "Straße"*) AND "CO2"*` {
		t.Fatal(q)
	}
	if q := FTSQuery("***"); q != "" {
		t.Fatal(q)
	}
}

func TestParsers(t *testing.T) {
	if l := Labels(map[string]string{"firstPage": "3"}, 4); !reflect.DeepEqual(l, []string{"U1", "U2", "1", "2"}) {
		t.Fatal(l)
	}
	if l := Labels(map[string]string{}, 2); !reflect.DeepEqual(l, []string{"1", "2"}) {
		t.Fatal(l)
	}
	if v := Volumes(`<html><a href="1/index.html">Band 1</a><a href="2/">Band 2</a></html>`); !reflect.DeepEqual(v, []string{"1/", "2/"}) {
		t.Fatal(v)
	}
	if v := Volumes(index); len(v) != 0 {
		t.Fatal(v)
	}
	if s := PageText([]Run{{0, 10, 20, 10, "Erste"}, {25, 10, 20, 10, "Zeile"}, {0, 30, 20, 10, "Zweite"}}); s != "Erste Zeile\nZweite" {
		t.Fatal(s)
	}
	broken := `<page number="1" position="absolute" top="0" left="0" height="10" width="10"><text top="1" left="2" width="3" height="4" font="0"><b>a<i>b</b></i></text></page>`
	if runs := ParseContent(broken).Pages[1].Runs; !reflect.DeepEqual(runs, []Run{{2, 1, 3, 4, "ab"}}) {
		t.Fatal(runs)
	}
	if toc := ParseBookmarks(`var bookmarks = [{"title":" A ","page":2},{"title":"B","page":"3"},{"title":"C","page":1.5}];`); !reflect.DeepEqual(toc, []TocItem{{"A", 2}, {"B", 3}}) {
		t.Fatal(toc)
	}
	p := parseHTML(`<form action="/x"><input name="a" value="1"><input name="b"><input name="a" value="2"></form><meta name="m" content="c&amp;d">`)
	if len(p.forms) != 1 || p.forms[0].method != "POST" || !reflect.DeepEqual(p.forms[0].data, form{{"a", "2"}, {"b", ""}}) || p.metas["m"] != "c&d" {
		t.Fatalf("%+v", p)
	}
	if s := withSize(`<svg xmlns="x"/><g/>`, 100, 140.5); s != `<svg xmlns="x" viewBox="0 0 100 140.5" width="100" height="140.5"><g/>` {
		t.Fatal(s)
	}
}

func TestPythonOutputHelpers(t *testing.T) {
	// json.dumps({"a": [1, {"b": "ü"}], "c": [], "d": None}, ensure_ascii=False, indent=1)
	got := pyIndent(core.O{{K: "a", V: []any{1, core.O{{K: "b", V: "ü"}}}}, {K: "c", V: []any{}}, {K: "d", V: nil}})
	if want := "{\n \"a\": [\n  1,\n  {\n   \"b\": \"ü\"\n  }\n ],\n \"c\": [],\n \"d\": null\n}"; got != want {
		t.Fatalf("%q", got)
	}
	if pyRepr("12") != "'12'" || pyRepr("it's") != `"it's"` {
		t.Fatal(pyRepr("it's"))
	}
	if pyRound(2.5) != 2 || pyRound(3.5) != 4 || round1(0.25) != 0.2 || round1(2.675) != 2.7 || round1(0.35) != 0.3 {
		t.Fatal("rounding", round1(0.25), round1(2.675), round1(0.35))
	}
}

// W7: a download that cannot start answers "error" at once on open (Python's task fails before the answer).
func TestOpenFailsAtOnceWhenLoginUnusable(t *testing.T) {
	for _, how := range []string{"blocked", "gone"} {
		b, f := newBooks(t)
		mux := http.NewServeMux()
		b.Routes(mux)
		if _, err := b.Shelf(context.Background(), false); err != nil { // shelf cached
			t.Fatal(err)
		}
		want := "digi4school rejects the stored login"
		if how == "blocked" {
			if err := b.setBlocked(hashLogin(*b.loadLogin())); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.Remove(b.loginPath); err != nil {
				t.Fatal(err)
			}
			want = "digi4school is not connected"
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/books/14478/open", nil))
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"state":"error"`) || !strings.Contains(rec.Body.String(), `"error":"`+want+`"`) {
			t.Fatal(how, rec.Code, rec.Body.String())
		}
		if f.logins != 1 {
			t.Fatal(how, "logins", f.logins)
		}
		// open again starts a new try (the job is finished), still without a login
		rec = httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/books/14478/open", nil))
		if !strings.Contains(rec.Body.String(), `"state":"error"`) || f.logins != 1 {
			t.Fatal(how, rec.Body.String())
		}
	}
}

// D7: a download that outlives Remove (its ctx cancelled) writes no text for the deleted book.
func TestLateStoreTextAfterRemove(t *testing.T) {
	b, _ := newBooks(t)
	pages := []TextPage{{N: 1, Label: "1", Runs: []Run{{10, 10, 50, 10, "Spätzünder"}}}}
	if err := b.StoreText(context.Background(), 77, pages); err != nil || len(b.Search("spätzünder", 0, 10)) != 1 {
		t.Fatal("not stored", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.mu.Lock()
	b.jobs[77] = &job{done: make(chan struct{}), cancel: cancel}
	b.mu.Unlock()
	b.removeWait = 10 * time.Millisecond
	if err := b.Remove(77); err != nil { // cancels the job, the job does not stop in time, the book is deleted
		t.Fatal(err)
	}
	if len(b.Search("spätzünder", 0, 10)) != 0 {
		t.Fatal("text left")
	}
	if err := b.StoreText(ctx, 77, pages); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(b.Search("spätzünder", 0, 10)) != 0 {
		t.Fatal("late text written for a removed book")
	}
}

// D3: digi4school.json and the state file are replaced (temp file + rename), never rewritten in place.
func TestSecretFilesReplaced(t *testing.T) {
	b, _ := newBooks(t)
	if err := b.setBlocked("k1"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{b.loginPath, b.statePath} {
		if err := os.Link(p, p+".old"); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.SetLogin(context.Background(), "other@x.at", "right"); err != nil { // writes the login and clears the block
		t.Fatal(err)
	}
	for _, p := range []string{b.loginPath, b.statePath} {
		old, _ := os.ReadFile(p + ".old")
		now, _ := os.ReadFile(p)
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
			t.Fatal(p, fi.Mode())
		}
		if p == b.statePath && (string(old) != `{"blocked": "k1"}` || string(now) != `{}`) {
			t.Fatal("state rewritten in place", string(old), string(now))
		}
		if p == b.loginPath && (!strings.Contains(string(old), "me@x.at") || !strings.Contains(string(now), "other@x.at")) {
			t.Fatal("login", string(old), string(now))
		}
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(b.loginPath), ".*.tmp*")); len(left) != 0 {
		t.Fatal(left)
	}
}

// D2: a panic in the download (here in the transport, in a page fetch and in the first hop) is a failed download
// with an error meta.json like Python's except Exception, and the server lives on.
func TestDownloadPanicIsAnError(t *testing.T) {
	for _, at := range []string{"/2.svg", "/ebook/25abc"} {
		b, f := newBooks(t)
		f.panicOn = at
		download(t, b, 14478)
		m := b.Meta(14478)
		if m == nil || m.State != "error" || m.Error == nil || !strings.Contains(*m.Error, "boom in "+at) {
			t.Fatalf("%s: %+v", at, m)
		}
		f.panicOn = ""
		download(t, b, 14478) // a new try works
		if m := b.Meta(14478); m.State != "ready" {
			t.Fatalf("%s: %+v", at, m)
		}
	}
}
