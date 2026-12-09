package books

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/galsever/school/server-go/internal/core"
	xhtml "golang.org/x/net/html"
)

// ---- HTTP client: one cookie jar for all digi4school hosts ----

// noAdJar drops digi4school's ad cookie, as the open source clients do.
type noAdJar struct{ http.CookieJar }

func (j noAdJar) SetCookies(u *url.URL, cs []*http.Cookie) {
	keep := cs[:0:0]
	for _, c := range cs {
		if c.Name != "ad_session_id" {
			keep = append(keep, c)
		}
	}
	j.CookieJar.SetCookies(u, keep)
}

func (b *Books) newClient() *http.Client {
	jar, _ := cookiejar.New(nil)
	rt := b.transport
	if rt == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.DialContext = (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext
		t.TLSHandshakeTimeout = 15 * time.Second
		t.ResponseHeaderTimeout = 60 * time.Second
		rt = t
	}
	return &http.Client{Transport: rt, Jar: noAdJar{jar}}
}

// resp is a read response; URL is the address after redirects.
type resp struct {
	Status int
	URL    *url.URL
	Header http.Header
	Body   []byte
}

func (r *resp) Text() string { return string(r.Body) }

const maxBody = 64 << 20

// form is ordered form data.
type form [][2]string

func (f form) encode() string {
	parts := make([]string, len(f))
	for i, kv := range f {
		parts[i] = url.QueryEscape(kv[0]) + "=" + url.QueryEscape(kv[1])
	}
	return strings.Join(parts, "&")
}

func (b *Books) fetch(ctx context.Context, c *http.Client, method, u string, data form) (*resp, error) {
	var body io.Reader
	if data != nil {
		body = strings.NewReader(data.encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UA)
	req.Header.Set("Accept-Language", "de-AT,de;q=0.9")
	if data != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	// a stalled body counts like httpx's 60 s read timeout
	ctx2, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	r, err := c.Do(req.WithContext(ctx2))
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		return nil, err
	}
	final := r.Request.URL
	return &resp{Status: r.StatusCode, URL: final, Header: r.Header, Body: raw}, nil
}

func (b *Books) postLogin(ctx context.Context, c *http.Client, l creds) error {
	r, err := b.fetch(ctx, c, "POST", Base+"/br/xhr/login", form{{"email", l.Email}, {"password", l.Password}, {"indefinite", "1"}})
	if err != nil {
		return berr("network", "digi4school login failed: %v", err)
	}
	if r.Status != 200 {
		return berr("network", "digi4school login failed: HTTP %d", r.Status)
	}
	if pyStrip(r.Text()) != "OK" {
		return berr("invalidlogin", "digi4school rejects the login")
	}
	return nil
}

// ---- viewer pages: LTI forms, volumes, labels ----

type htmlForm struct {
	action, method string
	data           form
}

type parsed struct {
	forms []htmlForm
	links []string
	metas map[string]string
}

// parseHTML is Python's HTMLParser pass: forms with their inputs, links, meta name/content.
func parseHTML(s string) parsed {
	p := parsed{metas: map[string]string{}}
	z := xhtml.NewTokenizer(strings.NewReader(s))
	for {
		tt := z.Next()
		if tt == xhtml.ErrorToken {
			return p
		}
		if tt != xhtml.StartTagToken && tt != xhtml.SelfClosingTagToken {
			continue
		}
		t := z.Token()
		a := map[string]string{}
		for _, at := range t.Attr {
			if _, ok := a[at.Key]; !ok {
				a[at.Key] = at.Val
			}
		}
		switch t.Data {
		case "form":
			m := a["method"]
			if m == "" {
				m = "post"
			}
			p.forms = append(p.forms, htmlForm{action: a["action"], method: strings.ToUpper(m)})
		case "input":
			if len(p.forms) > 0 && a["name"] != "" {
				f := &p.forms[len(p.forms)-1]
				set := false
				for i := range f.data {
					if f.data[i][0] == a["name"] {
						f.data[i][1], set = a["value"], true
					}
				}
				if !set {
					f.data = append(f.data, [2]string{a["name"], a["value"]})
				}
			}
		case "a":
			if a["href"] != "" {
				p.links = append(p.links, a["href"])
			}
		case "meta":
			if a["name"] != "" {
				p.metas[a["name"]] = a["content"]
			}
		}
	}
}

// openBook runs the LTI hops: the viewer address (ending in /) and its html. Logs in again once if needed.
func (b *Books) openBook(ctx context.Context, code string) (string, string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		if err := b.login(ctx, attempt == 1); err != nil {
			return "", "", err
		}
		c := b.httpClient()
		r, err := b.fetch(ctx, c, "GET", Base+"/ebook/"+code, nil)
		for i := 0; err == nil && i < 4; i++ {
			forms := parseHTML(r.Text()).forms
			if len(forms) == 0 || forms[0].action == "" {
				break
			}
			f := forms[0]
			ref, perr := url.Parse(f.action)
			if perr != nil {
				break
			}
			data := f.data
			if data == nil {
				data = form{}
			}
			r, err = b.fetch(ctx, c, f.method, r.URL.ResolveReference(ref).String(), data)
		}
		if err != nil {
			if ctx.Err() != nil {
				return "", "", ctx.Err()
			}
			return "", "", berr("network", "digi4school: %v", err)
		}
		u := r.URL
		if r.Status == 200 && u.Hostname() != "digi4school.at" && strings.Contains(u.Path, "/ebook/") {
			path := u.EscapedPath()
			if !strings.HasSuffix(path, "/") {
				path = path[:strings.LastIndex(path, "/")+1]
			}
			return u.Scheme + "://" + u.Host + path, r.Text(), nil
		}
	}
	return "", "", berr("open_failed", "digi4school did not open the book")
}

var reVolume = regexp.MustCompile(`^(?:\./)?([0-9]+)/(?:index\.html)?$`)

// Volumes: a book in volumes shows a list of links (1/, 2/, ...) instead of the viewer.
func Volumes(index string) []string {
	if strings.Contains(index, "IDRViewer") || strings.Contains(index, `name="pageLabels"`) {
		return nil
	}
	var out []string
	for _, href := range parseHTML(index).links {
		m := reVolume.FindStringSubmatch(pyStrip(href))
		if m == nil {
			continue
		}
		v, dup := m[1]+"/", false
		for _, o := range out {
			dup = dup || o == v
		}
		if !dup {
			out = append(out, v)
		}
	}
	return out
}

var reNavBar = regexp.MustCompile(`IDRViewer\.makeNavBar\((\d+)`)

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func pageCount(index string, metas map[string]string, contentPages int) int {
	n := 0
	for _, x := range strings.Split(metas["pageLabels"], ",") {
		if x != "" {
			n++
		}
	}
	if m := reNavBar.FindStringSubmatch(index); m != nil {
		v, _ := strconv.Atoi(m[1])
		n = max(n, v)
	}
	if isDigits(metas["pageCount"]) {
		v, _ := strconv.Atoi(metas["pageCount"])
		n = max(n, v)
	}
	return max(n, contentPages)
}

// Labels are the printed page names: pageLabels when there, else from firstPage (before it U1, U2, ...),
// else the viewer number.
func Labels(metas map[string]string, count int) []string {
	given := strings.Split(metas["pageLabels"], ",")
	filled := 0
	for i := range given {
		given[i] = pyStrip(given[i])
		if given[i] != "" {
			filled++
		}
	}
	if filled >= count {
		return given[:count]
	}
	first := 1
	if fp := metas["firstPage"]; isDigits(strings.TrimLeft(fp, "-")) {
		if v, err := strconv.Atoi(fp); err == nil {
			first = v
		}
	}
	out := make([]string, count)
	for n := 1; n <= count; n++ {
		if n >= first {
			out[n-1] = strconv.Itoa(n - first + 1)
		} else {
			out[n-1] = "U" + strconv.Itoa(n)
		}
	}
	return out
}

var reBookmarks = regexp.MustCompile(`(?s)=\s*(\[.*\])\s*;?\s*$`)

// ParseBookmarks reads bookmarks.js (var bookmarks = [{title, page}]).
func ParseBookmarks(js string) []TocItem {
	m := reBookmarks.FindStringSubmatch(pyStrip(js))
	if m == nil {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(m[1]))
	dec.UseNumber()
	var items []any
	if dec.Decode(&items) != nil {
		return nil
	}
	var out []TocItem
	for _, it := range items {
		d, ok := it.(map[string]any)
		if !ok {
			continue
		}
		p, has := d["page"]
		ps := ""
		if has {
			ps = pyStr(p)
		}
		if !isDigits(ps) {
			continue
		}
		page, err := strconv.Atoi(ps)
		if err != nil {
			continue
		}
		title := ""
		if t, ok := d["title"]; ok {
			title = pyStr(t)
		}
		out = append(out, TocItem{Title: pyStrip(title), Page: page})
	}
	return out
}

// ---- the open book ----

// viewer re-runs the LTI hops when the viewer host no longer accepts our cookie.
type viewer struct {
	b      *Books
	code   string
	part   string      // volume folder ("" for the book itself)
	open_  *sync.Mutex // shared by all volumes of a book
	mu     sync.Mutex
	base   string
	index  string
	opened time.Time
}

func (v *viewer) state() (string, time.Time) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.base, v.opened
}

func (v *viewer) open(ctx context.Context, ifOlder time.Time) error {
	v.open_.Lock()
	defer v.open_.Unlock()
	_, opened := v.state()
	if !opened.IsZero() && opened.After(ifOlder) {
		return nil
	}
	base, index, err := v.b.openBook(ctx, v.code)
	if err != nil {
		return err
	}
	v.mu.Lock()
	// a volume stays in its folder after the book is opened again
	v.base, v.opened = base+v.part, time.Now()
	if v.part == "" {
		v.index = index
	}
	v.mu.Unlock()
	return nil
}

// get is GET <viewer>/<path>; nil when not there (404). Opens the book again once when the viewer moved us away.
func (v *viewer) get(ctx context.Context, path string) (*resp, error) {
	last := 0
	for attempt := 0; attempt < 2; attempt++ {
		base, started := v.state()
		bu, _ := url.Parse(base)
		r, err := v.b.fetch(ctx, v.b.httpClient(), "GET", base+path, nil)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if attempt == 1 {
				return nil, berr("network", "digi4school: %v", err)
			}
			select {
			case <-time.After(v.b.retryWait):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			continue
		}
		moved := bu == nil || r.URL.Host != bu.Host
		if r.Status == 404 && !moved {
			return nil, nil
		}
		if r.Status == 200 && !moved {
			return r, nil
		}
		last = r.Status
		if attempt == 0 {
			if err := v.open(ctx, started); err != nil {
				return nil, err
			}
		}
	}
	return nil, berr("network", "digi4school refused %s (HTTP %d)", path, last)
}

var (
	reSizeHTML = regexp.MustCompile(`width:\s*([\d.]+)px;\s*height:\s*([\d.]+)px`)
	reViewBox  = regexp.MustCompile(`viewBox="\s*[-\d.]+[ ,]+[-\d.]+[ ,]+([\d.]+)[ ,]+([\d.]+)\s*"`)
	reImage    = regexp.MustCompile(`(?s)(<image\b[^>]*?\b(?:xlink:)?href\s*=\s*")([^"]+)(")`)
	reSVGTag   = regexp.MustCompile(`(?s)<svg\b[^>]*>`)
)

func twoFloats(m []string) (float64, float64, bool) {
	if m == nil {
		return 0, 0, false
	}
	w, e1 := strconv.ParseFloat(m[1], 64)
	h, e2 := strconv.ParseFloat(m[2], 64)
	return w, h, e1 == nil && e2 == nil
}

// joinRel is urljoin(svgPath, href) for paths relative to the viewer.
func joinRel(svgPath, href string) string {
	base, _ := url.Parse("http://viewer.invalid/" + svgPath)
	ref, err := url.Parse(href)
	if err != nil || base == nil {
		return href
	}
	if ref.IsAbs() {
		return href
	}
	return strings.TrimPrefix(base.ResolveReference(ref).String(), "http://viewer.invalid/")
}

// inlineImages turns images into data: addresses so the page shows in an <img> (an SVG there loads nothing
// from outside).
func inlineImages(ctx context.Context, v *viewer, svg, svgPath string) (string, error) {
	var out strings.Builder
	last := 0
	for _, m := range reImage.FindAllStringSubmatchIndex(svg, -1) {
		href := html.UnescapeString(svg[m[4]:m[5]])
		if strings.HasPrefix(href, "data:") {
			continue
		}
		r, err := v.get(ctx, joinRel(svgPath, href))
		if err != nil {
			return "", err
		}
		out.WriteString(svg[last:m[0]])
		out.WriteString(svg[m[2]:m[3]])
		if r != nil && len(r.Body) <= MaxImage {
			mime := r.Header.Get("Content-Type")
			if mime == "" {
				mime = "image/png"
			}
			mime = strings.Split(mime, ";")[0]
			out.WriteString("data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(r.Body))
		}
		out.WriteString(svg[m[6]:m[7]])
		last = m[1]
	}
	out.WriteString(svg[last:])
	return out.String(), nil
}

func gfmt(f float64) string { return strconv.FormatFloat(f, 'g', 6, 64) }

// withSize gives old exports without viewBox their size so the browser scales them.
func withSize(svg string, w, h float64) string {
	loc := reSVGTag.FindStringIndex(svg)
	if loc == nil || strings.Contains(svg[loc[0]:loc[1]], "viewBox") {
		return svg
	}
	tag := strings.TrimRight(svg[loc[0]:loc[1]-1], "/")
	tag += fmt.Sprintf(` viewBox="0 0 %s %s" width="%s" height="%s">`, gfmt(w), gfmt(h), gfmt(w), gfmt(h))
	return svg[:loc[0]] + tag + svg[loc[1]:]
}

func pagePath(layout string, n int, ext string) string {
	s := strconv.Itoa(n)
	if layout == "flat" {
		return s + ext
	}
	return s + "/" + s + ext
}

// rawPage is the SVG of viewer page n and its size (nil when missing).
func rawPage(ctx context.Context, v *viewer, layout string, n int, fallback [2]float64) (string, [2]float64, bool, error) {
	r, err := v.get(ctx, pagePath(layout, n, ".svg"))
	if err != nil || r == nil {
		return "", [2]float64{}, false, err
	}
	svg := r.Text()
	tag := ""
	if loc := reSVGTag.FindStringIndex(svg); loc != nil {
		tag = svg[loc[0]:loc[1]]
	}
	if w, h, ok := twoFloats(reViewBox.FindStringSubmatch(tag)); ok {
		return svg, [2]float64{w, h}, true, nil
	}
	hr, err := v.get(ctx, pagePath(layout, n, ".html"))
	if err != nil {
		return "", [2]float64{}, false, err
	}
	if hr != nil {
		if w, h, ok := twoFloats(reSizeHTML.FindStringSubmatch(hr.Text())); ok {
			return svg, [2]float64{w, h}, true, nil
		}
	}
	return svg, fallback, true, nil
}

// ---- download ----

// Ensure starts the download of a book unless it is there or running.
func (b *Books) Ensure(book Remote, force bool) {
	if m := b.Meta(book.ID); m != nil && m.State == "ready" && m.Place != nil && *m.Place == Place && !force {
		return
	}
	b.mu.Lock()
	if j := b.jobs[book.ID]; j != nil && !j.finished() {
		b.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	j := &job{done: make(chan struct{}), cancel: cancel}
	b.jobs[book.ID] = j
	b.mu.Unlock()
	// the first meta is written before Ensure returns (Python: before the open route answers)
	m, old, err := b.startDownload(book)
	if err != nil {
		b.log.Error("books: download not started", "book", book.ID, "err", err)
		cancel()
		close(j.done)
		return
	}
	// a download that cannot start (not connected, blocked login) is an error at once, like Python
	// where the task fails before the open route answers
	if err := b.loginUsable(); err != nil {
		b.failed(book.ID, m, err)
		b.mu.Lock()
		delete(b.progress, book.ID)
		b.mu.Unlock()
		cancel()
		close(j.done)
		return
	}
	core.Go("books download", b.log, func() {
		defer close(j.done)
		defer cancel()
		b.download(ctx, book, m, old)
	})
}

func (b *Books) startDownload(book Remote) (*Meta, *Meta, error) {
	if err := os.MkdirAll(filepath.Join(b.bookDir(book.ID), "p"), 0o755); err != nil {
		return nil, nil, err
	}
	old := b.Meta(book.ID)
	if old == nil {
		old = &Meta{}
	}
	m := &Meta{ID: book.ID, Code: book.Code, Title: book.Title, Publisher: book.Publisher, State: "loading",
		Text: old.Text, Pages: old.Pages, Toc: old.Toc}
	if m.Pages == nil {
		m.Pages = []PageInfo{}
	}
	if m.Toc == nil {
		m.Toc = []TocItem{}
	}
	if err := b.writeMeta(m); err != nil {
		return nil, nil, err
	}
	b.mu.Lock()
	b.progress[book.ID] = &[2]int{0, len(m.Pages)}
	b.mu.Unlock()
	return m, old, nil
}

// WaitText (MCP) starts the download if needed and waits until the text is indexed.
func (b *Books) WaitText(ctx context.Context, book Remote, timeout time.Duration) (*Meta, error) {
	b.Ensure(book, false)
	end := time.Now().Add(timeout)
	for time.Now().Before(end) {
		if m := b.Meta(book.ID); m != nil && m.Text {
			return m, nil
		}
		b.mu.Lock()
		j := b.jobs[book.ID]
		b.mu.Unlock()
		if j != nil && j.finished() {
			msg := "The download failed"
			if m := b.Meta(book.ID); m != nil && m.Error != nil && *m.Error != "" {
				msg = *m.Error
			}
			return nil, berr("open_failed", "%s", msg)
		}
		select {
		case <-time.After(b.pollEvery):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, berr("loading", "The book is still loading, try again in a minute")
}

func (b *Books) step(id int) {
	b.mu.Lock()
	if p := b.progress[id]; p != nil {
		p[0]++
	}
	b.mu.Unlock()
}

type volume struct {
	part    string
	v       *viewer
	layout  string
	count   int
	labels  []string
	content Content
}

type dlPage struct {
	label string
	vol   int
	i     int
	w, h  float64
}

func (b *Books) download(ctx context.Context, book Remote, m *Meta, old *Meta) {
	id := book.ID
	defer func() {
		b.mu.Lock()
		delete(b.progress, id)
		b.mu.Unlock()
	}()
	var err error
	func() {
		// a panic is a failed download with an error meta.json (Python: except Exception), not a dead server
		defer core.CatchPanic(&err)
		err = b.downloadSteps(ctx, book, m, old)
	}()
	if err == nil {
		return
	}
	if ctx.Err() != nil { // removed: nothing more is written
		return
	}
	b.failed(id, m, err)
}

// failed stores the error of a download in its meta.
func (b *Books) failed(id int, m *Meta, err error) {
	var be *Error
	msg := core.Clip(err.Error(), 300)
	if errors.As(err, &be) {
		b.log.Warn("books: download failed", "book", id, "err", be.Msg)
		msg = be.Msg
	} else {
		b.log.Error("books: download failed", "book", id, "err", err)
	}
	m.State, m.Error = "error", &msg
	if err := b.writeMeta(m); err != nil {
		b.log.Error("books: meta", "book", id, "err", err)
	}
}

func (b *Books) downloadSteps(ctx context.Context, book Remote, m *Meta, old *Meta) error {
	id := book.ID
	v := &viewer{b: b, code: book.Code, open_: &sync.Mutex{}}
	if err := v.open(ctx, time.Time{}); err != nil {
		return err
	}
	rootBase, opened := v.state()
	parts := Volumes(v.index)
	if len(parts) == 0 {
		parts = []string{""}
	}
	var plan []volume
	toc := []TocItem{}
	total := 0
	for _, part := range parts {
		pv, index := v, v.index
		if part != "" {
			pv = &viewer{b: b, code: book.Code, part: part, open_: v.open_, base: rootBase + part, opened: opened}
			r, err := pv.get(ctx, "")
			if err != nil {
				return err
			}
			index = ""
			if r != nil {
				index = r.Text()
			}
		}
		metas := parseHTML(index).metas
		content := Content{Pages: map[int]*ContentPage{}}
		cx, err := pv.get(ctx, "assets/content.xml")
		if err != nil {
			return err
		}
		if cx != nil {
			content = ParseContent(cx.Text())
		}
		count := pageCount(index, metas, content.Max())
		layout := "nested"
		if r, err := pv.get(ctx, "1.svg"); err != nil {
			return err
		} else if r != nil {
			layout = "flat"
		}
		bm, err := pv.get(ctx, "bookmarks/bookmarks.js")
		if err != nil {
			return err
		}
		if bm != nil {
			for _, it := range ParseBookmarks(bm.Text()) {
				if 1 <= it.Page && it.Page <= count {
					toc = append(toc, TocItem{Title: it.Title, Page: total + it.Page})
				}
			}
		}
		plan = append(plan, volume{part, pv, layout, count, Labels(metas, count), content})
		total += count
		if !isFile(b.coverFile(id)) {
			th, err := pv.get(ctx, "thumbnails/1.jpg")
			if err != nil {
				return err
			}
			if th != nil {
				if err := os.WriteFile(b.coverFile(id), th.Body, 0o644); err != nil {
					return err
				}
			}
		}
	}
	if total == 0 {
		return berr("open_failed", "The book has no pages")
	}
	b.mu.Lock()
	b.progress[id] = &[2]int{0, total}
	b.mu.Unlock()

	var pages []*dlPage
	for vi, vol := range plan {
		for i := 1; i <= vol.count; i++ {
			label := strconv.Itoa(i)
			if i-1 < len(vol.labels) {
				label = vol.labels[i-1]
			}
			pages = append(pages, &dlPage{label: label, vol: vi, i: i})
		}
	}
	var rawMu sync.Mutex
	raws := map[int]string{}
	var def [2]float64 // size of the first sized page, for pages without one

	fetchPage := func(n int, keepRaw bool) error {
		p := pages[n-1]
		vol := plan[p.vol]
		target := b.pageFile(id, n)
		if isFile(target) && p.w != 0 && !keepRaw {
			b.step(id)
			return nil
		}
		fallback := def
		if fallback[0] == 0 {
			fallback = [2]float64{900, 1270}
			if cp := vol.content.Pages[p.i]; cp != nil {
				fallback = [2]float64{cp.W, cp.H}
			}
		}
		svg, size, ok, err := rawPage(ctx, vol.v, vol.layout, p.i, fallback)
		if err != nil {
			return err
		}
		if !ok {
			b.step(id)
			return nil
		}
		p.w, p.h = size[0], size[1]
		if keepRaw {
			rawMu.Lock()
			raws[n] = svg
			rawMu.Unlock()
		}
		svg, err = inlineImages(ctx, vol.v, svg, pagePath(vol.layout, p.i, ".svg"))
		if err != nil {
			return err
		}
		if err := writeAtomic(target, []byte(withSize(svg, size[0], size[1]))); err != nil {
			return err
		}
		b.step(id)
		return nil
	}
	gather := func(ns []int, keepRaw bool) error {
		sem := make(chan struct{}, Parallel)
		var wg sync.WaitGroup
		var once sync.Once
		var first error
		for _, n := range ns {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				var err error
				func() {
					defer core.CatchPanic(&err)
					err = fetchPage(n, keepRaw)
				}()
				if err != nil {
					once.Do(func() { first = err })
				}
			}()
		}
		wg.Wait()
		return first
	}

	// 1. the first pages of every volume (they place the text), then the text index
	var firstPages []int
	isFirst := map[int]bool{}
	start := 1
	for _, vol := range plan {
		for n := start; n < start+min(FirstPages, vol.count); n++ {
			firstPages = append(firstPages, n)
			isFirst[n] = true
		}
		start += vol.count
	}
	for n, p := range old.Pages { // sizes of pages already on disk from an earlier run
		if n < len(pages) && p.W != 0 {
			pages[n].w, pages[n].h = p.W, p.H
		}
	}
	if err := gather(firstPages, true); err != nil {
		return err
	}
	for _, p := range pages {
		if p.w != 0 {
			def = [2]float64{p.w, p.h}
			break
		}
	}
	textPages := b.placeAll(id, plan, pages, raws, def)
	hasText := false
	for _, tp := range textPages {
		hasText = hasText || len(tp.Runs) > 0
	}
	if err := b.StoreText(ctx, id, textPages); err != nil {
		return err
	}
	infos := func() []PageInfo {
		out := make([]PageInfo, len(pages))
		for i, p := range pages {
			w, h := p.w, p.h
			if w == 0 {
				w = def[0]
			}
			if h == 0 {
				h = def[1]
			}
			out[i] = PageInfo{p.label, w, h}
		}
		return out
	}
	m.Pages, m.Toc, m.Text, m.State = infos(), toc, hasText, "text"
	if err := b.writeMeta(m); err != nil {
		return err
	}

	// 2. every other page
	var rest []int
	for n := 1; n <= len(pages); n++ {
		if !isFirst[n] {
			rest = append(rest, n)
		}
	}
	if err := gather(rest, false); err != nil {
		return err
	}
	missing := 0
	for n := 1; n <= len(pages); n++ {
		if !isFile(b.pageFile(id, n)) {
			missing++
		}
	}

	// 3. every run onto its glyph row, from the pages on disk
	if hasText {
		out := make([]TextPage, 0, len(textPages))
		for _, tp := range textPages {
			if _, snapped := raws[tp.N]; !snapped && len(tp.Runs) > 0 {
				if raw, err := os.ReadFile(b.pageFile(id, tp.N)); err == nil {
					tp.Runs = PlacePage(GlyphPoints(string(raw)), tp.Runs)
				}
			}
			out = append(out, tp)
		}
		if err := b.StoreText(ctx, id, out); err != nil {
			return err
		}
	}
	place := Place
	m.Pages, m.State, m.Place = infos(), "ready", &place
	if missing > 0 {
		e := fmt.Sprintf("%d pages missing", missing)
		m.State, m.Error = "error", &e
	}
	return b.writeMeta(m)
}

// placeAll places the text of every volume on its pages (book offset from the first pages, then per page).
func (b *Books) placeAll(id int, plan []volume, pages []*dlPage, raws map[int]string, def [2]float64) []TextPage {
	var out []TextPage
	points := map[int][]Point{}
	glyphs := func(n int) []Point {
		if p, ok := points[n]; ok {
			return p
		}
		p := GlyphPoints(raws[n])
		points[n] = p
		return p
	}
	start := 1
	for _, vol := range plan {
		var sample []Sample
		for n := start; n < start+min(FirstPages, vol.count); n++ {
			cp := vol.content.Pages[n-start+1]
			if _, ok := raws[n]; ok && cp != nil {
				sample = append(sample, Sample{glyphs(n), cp.Runs})
			}
		}
		cp := vol.content.First()
		scales := []float64{1.0}
		if cp != nil && def[0] != 0 && cp.W != 0 && cp.H != 0 {
			scales = []float64{1.0, def[0] / cp.W, def[1] / cp.H}
		}
		sc, ox, oy, ok := FitOffset(sample, scales...)
		if !ok { // no agreement: centre the media box on the page
			sc, ox, oy = 1.0, 0, 0
			if cp != nil && def[0] != 0 {
				ox = (cp.W - def[0]) / 2
			}
			if cp != nil && def[1] != 0 {
				oy = (cp.H - def[1]) / 2
			}
		}
		b.log.Info("books: text placed", "book", id, "volume", vol.part, "scale", sc, "ox", ox, "oy", oy, "centred", !ok)
		for i := 1; i <= vol.count; i++ {
			var placed []Run
			if cp := vol.content.Pages[i]; cp != nil {
				placed = make([]Run, 0, len(cp.Runs))
				for _, r := range cp.Runs {
					placed = append(placed, Run{round1(r.X*sc - ox), round1(r.Top*sc - oy), round1(r.W * sc), round1(r.H * sc), r.T})
				}
			}
			n := start + i - 1
			if _, has := raws[n]; has {
				placed = PlacePage(glyphs(n), placed)
			}
			out = append(out, TextPage{N: n, Label: pages[n-1].label, Runs: placed})
		}
		start += vol.count
	}
	return out
}
