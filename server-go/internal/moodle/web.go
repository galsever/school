package moodle

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ---- web pages (plugins without an app API, e.g. publication) -----------------------------

var loginTokenRe = regexp.MustCompile(`name="logintoken" value="([^"]+)"`)

// webLogin opens a browser-like session on the Moodle website, logged in with the stored password (memory only).
func (m *Moodle) webLogin(ctx context.Context, l *Login) (*http.Client, error) {
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Transport: idleTimeout{m.client.Transport, m.webTimeout}, Jar: jar}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	get := func(method, u string, form url.Values) (*http.Response, []byte, error) {
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req, err := http.NewRequestWithContext(ctx, method, u, body)
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("User-Agent", "school-hub")
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		resp, err := c.Do(req)
		if err != nil {
			return nil, nil, err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return resp, b, err
	}
	_, page, err := get("GET", l.URL+"/login/index.php", nil)
	if err != nil {
		return nil, merr("network", "Moodle does not answer: %s", netErr(err))
	}
	tok := ""
	if g := loginTokenRe.FindSubmatch(page); g != nil {
		tok = string(g[1])
	}
	resp, _, err := get("POST", l.URL+"/login/index.php", url.Values{"username": {l.User}, "password": {l.Password}, "logintoken": {tok}})
	if err != nil {
		return nil, merr("network", "Moodle does not answer: %s", netErr(err))
	}
	if strings.Contains(resp.Request.URL.Path, "/login/") {
		// the token login works with the same password, so this is Moodle refusing the website login: never retry in a loop
		return nil, &Error{"Moodle refuses the website login", "web_login"}
	}
	return c, nil
}

// idleTimeout gives up a website request when the answer or the next body bytes take longer than d,
// like httpx's timeout=60 in Python (a total limit would cut long file streams).
type idleTimeout struct {
	rt http.RoundTripper
	d  time.Duration
}

func (t idleTimeout) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	timer := time.AfterFunc(t.d, cancel)
	resp, err := t.rt.RoundTrip(req.WithContext(ctx))
	if err != nil {
		timer.Stop()
		cancel()
		return nil, err
	}
	timer.Reset(t.d)
	resp.Body = &idleBody{ReadCloser: resp.Body, timer: timer, cancel: cancel, d: t.d}
	return resp, nil
}

type idleBody struct {
	io.ReadCloser
	timer  *time.Timer
	cancel context.CancelFunc
	d      time.Duration
}

func (b *idleBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.timer.Reset(b.d)
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.timer.Stop()
	b.cancel()
	return b.ReadCloser.Close()
}

// webPage is an answer of the website; Body must be closed.
type webPage struct {
	*http.Response
}

func (p webPage) text() string {
	b, _ := io.ReadAll(p.Body)
	p.Body.Close()
	return decodeReplace(b)
}

// web GETs (or with data POSTs) a page of the Moodle website with the session; logs in again once when it ran out.
// data keeps its order (Python dict).
func (m *Moodle) web(ctx context.Context, path string, data []qpair) (webPage, error) {
	l := m.loadLogin()
	if l == nil {
		return webPage{}, &Error{"Moodle is not connected", "not_connected"}
	}
	for range 2 {
		m.webMu.Lock()
		if m.webc == nil {
			c, err := m.webLogin(ctx, l)
			if err != nil {
				m.webMu.Unlock()
				return webPage{}, err
			}
			m.webc = c
		}
		c := m.webc
		m.webMu.Unlock()
		method, body := "GET", io.Reader(nil)
		if data != nil {
			method, body = "POST", strings.NewReader(urlencode(data))
		}
		req, err := http.NewRequestWithContext(ctx, method, l.URL+path, body)
		if err != nil {
			return webPage{}, merr("network", "Moodle does not answer: %s", netErr(err))
		}
		req.Header.Set("User-Agent", "school-hub")
		if data != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		resp, err := c.Do(req)
		if err != nil {
			return webPage{}, merr("network", "Moodle does not answer: %s", netErr(err))
		}
		if !strings.Contains(resp.Request.URL.Path, "/login/") {
			return webPage{resp}, nil
		}
		resp.Body.Close()
		m.webMu.Lock()
		if m.webc == c {
			m.webc = nil
		}
		m.webMu.Unlock()
	}
	return webPage{}, &Error{"Moodle website session lost", "web_login"}
}

var (
	tagRe      = regexp.MustCompile(`<[^>]+>`)
	fileLinkRe = regexp.MustCompile(`(?s)<a href="[^"]*?download=(\d+)"[^>]*>(.*?)<span class="visually-hidden">`)
	stateRe    = regexp.MustCompile(`title="([^"]+)" role="img"`)
	rowRe      = regexp.MustCompile(`(?s)<tr[^>]*>(.*?)</tr>`)
	cellRe     = regexp.MustCompile(`(?s)<td[^>]*>(.*?)</td>`)
	initialsRe = regexp.MustCompile(`^[A-Z]{2} `)
)

func cell(part string) string {
	return strings.Join(strings.Fields(plain(tagRe.ReplaceAllString(part, " "))), " ")
}

type OwnFile struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
}

type PubFile struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Modified string `json:"modified"`
	By       string `json:"by"`
}

type Publication struct {
	CMID      int64     `json:"cmid"`
	Own       []OwnFile `json:"own"`
	Files     []PubFile `json:"files"`
	CanUpload bool      `json:"canUpload"`
}

// Publication is a publication (student files folder): own files and everybody's published files, all pages.
func (m *Moodle) Publication(ctx context.Context, cmid int64) (*Publication, error) {
	out := &Publication{CMID: cmid, Own: []OwnFile{}, Files: []PubFile{}}
	for page := 0; page < 20; page++ {
		r, err := m.web(ctx, fmt.Sprintf("/mod/publication/view.php?id=%d&page=%d", cmid, page), nil)
		if err != nil {
			return nil, err
		}
		h := r.text()
		if page == 0 {
			box := pySlice(h, strings.Index(h, `id="id_myfilescontainer"`), len(h))
			box = pySlice(box, 0, strings.Index(box, "</table>"))
			parts := strings.Split(box, "<a href=")
			for _, part := range parts[1:] {
				if g := fileLinkRe.FindStringSubmatch("<a href=" + part); g != nil {
					id, _ := strconv.ParseInt(g[1], 10, 64)
					state := ""
					if s := stateRe.FindStringSubmatch(part); s != nil {
						state = plain(s[1])
					}
					out.Own = append(out.Own, OwnFile{ID: id, Name: cell(g[2]), State: state})
				}
			}
			out.CanUpload = strings.Contains(h, `value="Edit/upload files"`) || strings.Contains(h, "Edit/upload")
		}
		table := pySlice(h, strings.Index(h, `class="flexible table table-striped table-hover publications"`), len(h))
		table = pySlice(table, 0, strings.Index(table, "</table>"))
		rows := rowRe.FindAllStringSubmatch(table, -1)
		for i, row := range rows {
			if i == 0 {
				continue
			}
			cells := cellRe.FindAllStringSubmatch(row[1], -1)
			link := fileLinkRe.FindStringSubmatch(row[1])
			if link == nil || len(cells) < 4 {
				continue
			}
			id, _ := strconv.ParseInt(link[1], 10, 64)
			out.Files = append(out.Files, PubFile{ID: id, Name: cell(link[2]), Modified: cell(cells[2][1]), By: initialsRe.ReplaceAllString(cell(cells[3][1]), "")})
		}
		if !strings.Contains(h, fmt.Sprintf("&amp;page=%d", page+1)) {
			break
		}
	}
	return out, nil
}

var (
	hiddenRe   = regexp.MustCompile(`<input name="([^"]+)" type="hidden" value="([^"]*)"`)
	itemRe     = regexp.MustCompile(`value="(\d+)" name="attachment_filemanager"`)
	maxFilesRe = regexp.MustCompile(`maxfiles=(-?\d+)`)
	maxBytesRe = regexp.MustCompile(`maxbytes=(-?\d+)`)
	draftRe    = regexp.MustCompile(`"filename":"((?:[^"\\]|\\.)*)","filepath":"\\/"`)
)

// hidden is dict(_HIDDEN.findall(...)): later names win, first position kept.
func hidden(s string) []qpair {
	var out []qpair
	for _, g := range hiddenRe.FindAllStringSubmatch(s, -1) {
		out = setPair(out, g[1], g[2])
	}
	return out
}

func setPair(q []qpair, k, v string) []qpair {
	for i := range q {
		if q[i].k == k {
			q[i].v = v
			return q
		}
	}
	return append(q, qpair{k, v})
}

func getPair(q []qpair, k string) string {
	for _, p := range q {
		if p.k == k {
			return p.v
		}
	}
	return ""
}

type uploadForm struct {
	ItemID   int64
	MaxFiles int64
	MaxBytes int64
	Files    []string
}

// uploadFormOf opens the publication's own Edit/upload form: its fields and limits.
func (m *Moodle) uploadFormOf(ctx context.Context, cmid int64) ([]qpair, *uploadForm, error) {
	r, err := m.web(ctx, fmt.Sprintf("/mod/publication/view.php?id=%d", cmid), nil)
	if err != nil {
		return nil, nil, err
	}
	h := r.text()
	at := strings.Index(h, `name="gotoupload"`)
	if at < 0 {
		return nil, nil, &Error{"You cannot upload here (closed or not allowed)", "locked"}
	}
	fields := hidden(pySlice(h, rfind(h, "<form", at), at))
	fields = setPair(fields, "gotoupload", "Edit/upload files")
	r, err = m.web(ctx, "/mod/publication/view.php", fields)
	if err != nil {
		return nil, nil, err
	}
	page := r.text()
	start := strings.Index(page, `name="_qf__mod_publication_upload_form"`)
	if start < 0 {
		return nil, nil, &Error{"Moodle did not open the upload form", "http"}
	}
	form := pySlice(page, rfind(page, "<form", start), find(page, "</form>", start))
	fields = hidden(form)
	item := itemRe.FindStringSubmatch(form)
	if item == nil {
		return nil, nil, &Error{"Moodle did not open the upload form", "http"}
	}
	fields = setPair(fields, "attachment_filemanager", item[1])
	init := pySlice(page, strings.Index(page, "M.form_filemanager.init"), len(page))
	limits := &uploadForm{MaxFiles: -1, MaxBytes: -1, Files: []string{}}
	limits.ItemID, _ = strconv.ParseInt(item[1], 10, 64)
	if g := maxFilesRe.FindStringSubmatch(page); g != nil {
		limits.MaxFiles, _ = strconv.ParseInt(g[1], 10, 64)
	}
	if g := maxBytesRe.FindStringSubmatch(page); g != nil {
		limits.MaxBytes, _ = strconv.ParseInt(g[1], 10, 64)
	}
	for _, g := range draftRe.FindAllStringSubmatch(pySlice(init, 0, strings.Index(init, "});")), -1) {
		var name string
		if json.Unmarshal([]byte(`"`+g[1]+`"`), &name) != nil {
			name = g[1]
		}
		limits.Files = append(limits.Files, name)
	}
	return fields, limits, nil
}

var formErrRe = regexp.MustCompile(`(?s)class="[^"]*(?:invalid-feedback|alert-danger|error)[^"]*"[^>]*>(.*?)</`)

// ChangePublication changes the own files of a publication through Moodle's own form: removes by name, adds
// (a new file with a taken name replaces the old one), saves. Files there are visible to everyone in the course.
func (m *Moodle) ChangePublication(ctx context.Context, cmid int64, add []source, remove map[string]bool) error {
	fields, form, err := m.uploadFormOf(ctx, cmid)
	if err != nil {
		return err
	}
	names := map[string]bool{}
	for _, a := range add {
		names[a.Name] = true
	}
	var gone []string
	for _, f := range form.Files {
		if (remove[f] || names[f]) && !contains(gone, f) {
			gone = append(gone, f)
		}
	}
	left := int64(len(form.Files) - len(gone) + len(add))
	if form.MaxFiles > 0 && left > form.MaxFiles {
		return merr("bad_request", "At most %d files", form.MaxFiles)
	}
	if form.MaxBytes > 0 {
		for _, a := range add {
			if a.size() > form.MaxBytes {
				return merr("bad_request", "%s is larger than %d MB", a.Name, form.MaxBytes>>20)
			}
		}
	}
	for _, name := range gone {
		r, err := m.web(ctx, "/repository/draftfiles_ajax.php?action=delete", []qpair{
			{"sesskey", getPair(fields, "sesskey")}, {"itemid", strconv.FormatInt(form.ItemID, 10)}, {"filepath", "/"}, {"filename", name}})
		if err != nil {
			return err
		}
		var ok any
		if decode([]byte(r.text()), &ok) != nil {
			ok = nil
		}
		if !truthy(ok) || truthy(mp(ok)["error"]) {
			return merr("http", "Could not remove %s", name)
		}
	}
	for _, a := range add {
		if _, err := m.upload(ctx, form.ItemID, a); err != nil {
			return err
		}
	}
	r, err := m.web(ctx, "/mod/publication/upload.php", setPair(append([]qpair{}, fields...), "submitbutton", "Save changes"))
	if err != nil {
		return err
	}
	text := r.text()
	if strings.Contains(r.Request.URL.Path, "/mod/publication/upload.php") {
		if g := formErrRe.FindStringSubmatch(text); g != nil && cell(g[1]) != "" {
			return &Error{cell(g[1]), "warning"}
		}
		return &Error{"Moodle did not save the files", "warning"}
	}
	return nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// PublicationZip is all published files as one zip (Moodle builds it).
func (m *Moodle) PublicationZip(ctx context.Context, cmid int64) (*Stream, error) {
	r, err := m.web(ctx, fmt.Sprintf("/mod/publication/view.php?id=%d&action=zip&allfilespage=0", cmid), nil)
	if err != nil {
		return nil, err
	}
	mime := mediaType(r.Header, "")
	if r.StatusCode != 200 || mime == "text/html" {
		r.Body.Close()
		return nil, &Error{"No files to download", "not_found"}
	}
	name := dispositionName(r.Header.Get("Content-Disposition"))
	if name == "" {
		name = "files.zip"
	}
	if mime == "" {
		mime = "application/zip"
	}
	return &Stream{Name: name, Mime: mime, Body: r.Body}, nil
}

// PublicationFile is one file of a publication.
func (m *Moodle) PublicationFile(ctx context.Context, cmid, fileID int64) (*Stream, error) {
	r, err := m.web(ctx, fmt.Sprintf("/mod/publication/view.php?id=%d&download=%d", cmid, fileID), nil)
	if err != nil {
		return nil, err
	}
	mime := mediaType(r.Header, "application/octet-stream")
	if r.StatusCode != 200 || mime == "text/html" {
		r.Body.Close()
		return nil, &Error{"File not available", "not_found"}
	}
	name := dispositionName(r.Header.Get("Content-Disposition"))
	if name == "" {
		name = "file"
	}
	return &Stream{Name: name, Mime: mime, Size: plainSize(r.Response), Body: r.Body}, nil
}
