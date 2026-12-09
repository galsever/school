// Package books is the digi4school.at client (docs/BOOKS.md): login, shelf, opening a book (LTI hops), the download
// into DATA_DIR/books, text placement, the FTS5 index, the /api/books routes and the books_* MCP tools.
// Port of server/school/books.py and books_api.py; files and the index database stay compatible with Python.
//
// A rejected password is stored as blocked and never tried again until the login is changed.
package books

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

const (
	Base         = "https://digi4school.at"
	ShelfSeconds = 300
	Parallel     = 4
	FirstPages   = 12               // pages per volume loaded before the text index (they place the text)
	MaxImage     = 20 * 1024 * 1024 // the container has 512 MB; 4 pages at a time
	UA           = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36"
	Place        = 3 // text placement version: books placed by an older one are downloaded again
)

// Error is Python's BooksError. Code: not_connected, invalidlogin, network, not_found, open_failed, no_text,
// bad_request, loading.
type Error struct {
	Msg  string
	Code string
}

func (e *Error) Error() string    { return e.Msg }
func (e *Error) ToolText() string { return e.Msg }

// NotConnected: no login or a rejected one.
func (e *Error) NotConnected() bool { return e.Code == "not_connected" || e.Code == "invalidlogin" }

// HTTPStatus maps like main.py's books handler.
func (e *Error) HTTPStatus() (int, string, string) {
	if e.NotConnected() {
		return 409, "books_not_connected", e.Msg
	}
	status := map[string]int{"not_found": 404, "bad_request": 400, "no_text": 400, "loading": 409}[e.Code]
	if status == 0 {
		status = 502
	}
	return status, "books", core.Clip(e.Msg, 300)
}

func berr(code, format string, a ...any) *Error {
	return &Error{Msg: fmt.Sprintf(format, a...), Code: code}
}

// loginError is Python's ValueError from set_login (HTTP 400 books_login).
type loginError struct{ msg string }

func (e *loginError) Error() string                     { return e.msg }
func (e *loginError) HTTPStatus() (int, string, string) { return 400, "books_login", e.msg }

// Books is the area: state of the shared digi4school session, the downloads and the index.
type Books struct {
	d         core.Deps
	log       *slog.Logger
	root      string
	loginPath string
	statePath string

	transport  http.RoundTripper // tests: a fake digi4school
	retryWait  time.Duration     // pause before a viewer file is tried again after a network error
	pollEvery  time.Duration     // wait_text polling
	removeWait time.Duration     // Remove waits this long for a running download to stop

	loginMu  sync.Mutex // held while logging in (Python's _login_lock)
	mu       sync.Mutex // everything below
	client   *http.Client
	loggedIn bool
	shelfAt  time.Time
	shelf    []Remote
	hasShelf bool
	jobs     map[int]*job
	progress map[int]*[2]int // book -> pages done, pages

	dbMu sync.Mutex
	db   *sql.DB

	// textMu is held while a book's text is stored and while a book is removed: a download that outlives
	// Remove's wait (its ctx is cancelled before) never writes text for a deleted book.
	textMu sync.Mutex
}

type job struct {
	done   chan struct{}
	cancel context.CancelFunc
}

func (j *job) finished() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

// New builds the area; nothing is contacted until a call needs it.
func New(d core.Deps) (*Books, error) {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	return &Books{
		d:          d,
		log:        log.With("area", "books"),
		root:       d.Cfg.Path("books"),
		loginPath:  d.Cfg.Path("digi4school.json"),
		statePath:  d.Cfg.Path("digi4school-state.json"),
		retryWait:  2 * time.Second,
		pollEvery:  time.Second,
		removeWait: 10 * time.Second,
		jobs:       map[int]*job{},
		progress:   map[int]*[2]int{},
	}, nil
}

// Close stops downloads and closes the index.
func (b *Books) Close() error {
	b.mu.Lock()
	for _, j := range b.jobs {
		j.cancel()
	}
	b.mu.Unlock()
	b.dbMu.Lock()
	defer b.dbMu.Unlock()
	if b.db != nil {
		err := b.db.Close()
		b.db = nil
		return err
	}
	return nil
}

// ---- login ----

type creds struct{ Email, Password string }

// loadLogin is {email, password}; without a stored login the environment counts (D4S_EMAIL, D4S_PASSWORD).
func (b *Books) loadLogin() *creds {
	var c creds
	raw, err := os.ReadFile(b.loginPath)
	var m map[string]any
	if err == nil && json.Unmarshal(raw, &m) == nil && m != nil {
		c.Email, _ = m["email"].(string)
		c.Password, _ = m["password"].(string)
	} else {
		c = creds{os.Getenv("D4S_EMAIL"), os.Getenv("D4S_PASSWORD")}
	}
	if c.Email == "" || c.Password == "" {
		return nil
	}
	return &c
}

func hashLogin(c creds) string {
	s := sha256.Sum256([]byte(c.Email + "|" + c.Password))
	return hex.EncodeToString(s[:])
}

func (b *Books) blockedKey() string {
	raw, err := os.ReadFile(b.statePath)
	if err != nil {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	s, _ := m["blocked"].(string)
	return s
}

func (b *Books) setBlocked(key string) error {
	o := core.O{}
	if key != "" {
		o = core.O{{K: "blocked", V: key}}
	}
	return writePrivate(b.statePath, core.PyJSON(o))
}

func writePrivate(path, body string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_ = f.Chmod(0o600)
	_, err = f.WriteString(body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Status is {configured, user, blocked}.
type Status struct {
	Configured bool   `json:"configured"`
	User       string `json:"user"`
	Blocked    bool   `json:"blocked"`
}

func (b *Books) Status() Status {
	c := b.loadLogin()
	if c == nil {
		return Status{}
	}
	return Status{Configured: true, User: c.Email, Blocked: b.blockedKey() == hashLogin(*c)}
}

func (b *Books) httpClient() *http.Client {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.client == nil {
		b.client = b.newClient()
	}
	return b.client
}

// login logs the shared client in once. force: the session ran out, log in again.
// loginUsable is the part of login that fails without asking digi4school: no login stored, or the
// stored one was rejected before.
func (b *Books) loginUsable() error {
	c := b.loadLogin()
	if c == nil {
		return berr("not_connected", "digi4school is not connected")
	}
	if b.blockedKey() == hashLogin(*c) {
		return berr("invalidlogin", "digi4school rejects the stored login")
	}
	return nil
}

func (b *Books) login(ctx context.Context, force bool) error {
	c := b.loadLogin()
	if c == nil {
		return berr("not_connected", "digi4school is not connected")
	}
	b.loginMu.Lock()
	defer b.loginMu.Unlock()
	if b.blockedKey() == hashLogin(*c) {
		return berr("invalidlogin", "digi4school rejects the stored login")
	}
	b.mu.Lock()
	done := b.loggedIn && !force
	b.mu.Unlock()
	if done {
		return nil
	}
	if err := b.postLogin(ctx, b.httpClient(), *c); err != nil {
		var be *Error
		if errors.As(err, &be) && be.Code == "invalidlogin" {
			if err := b.setBlocked(hashLogin(*c)); err != nil {
				b.log.Error("books: cannot store the blocked login", "err", err)
			}
		}
		return err
	}
	b.mu.Lock()
	b.loggedIn = true
	b.mu.Unlock()
	return nil
}

// SetLogin stores the login after one check at digi4school. An empty password keeps the stored one.
func (b *Books) SetLogin(ctx context.Context, email, password string) error {
	old := b.loadLogin()
	nw := creds{Email: strings.TrimFunc(email, pySpace), Password: password}
	if nw.Password == "" && old != nil {
		nw.Password = old.Password
	}
	if nw.Email == "" || nw.Password == "" {
		return &loginError{"Email and password are needed"}
	}
	if b.blockedKey() == hashLogin(nw) {
		return &loginError{"digi4school already rejected this login"}
	}
	c := b.newClient()
	if err := b.postLogin(ctx, c, nw); err != nil {
		c.CloseIdleConnections()
		var be *Error
		if errors.As(err, &be) && be.Code == "invalidlogin" {
			return &loginError{"Wrong email or password"}
		}
		return &loginError{err.Error()}
	}
	body := core.PyJSON(core.O{{K: "email", V: nw.Email}, {K: "password", V: nw.Password}})
	if err := writePrivate(b.loginPath, body); err != nil {
		return err
	}
	if err := b.setBlocked(""); err != nil {
		return err
	}
	b.mu.Lock()
	oldClient := b.client
	b.client, b.loggedIn = c, true
	b.hasShelf = false
	b.mu.Unlock()
	if oldClient != nil {
		oldClient.CloseIdleConnections()
	}
	return nil
}

// ---- shelf ----

// Remote is one book of the account.
type Remote struct {
	ID        int
	Code      string
	Title     string
	Publisher string
}

func (b *Books) synch(ctx context.Context) (map[string]any, error) {
	if err := b.login(ctx, false); err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		r, err := b.fetch(ctx, b.httpClient(), "GET", Base+"/br/xhr/v2/synch", nil)
		if err != nil {
			return nil, berr("network", "digi4school: %v", err)
		}
		if r.Status == 200 {
			var m map[string]any
			dec := json.NewDecoder(strings.NewReader(string(r.Body)))
			dec.UseNumber()
			if dec.Decode(&m) == nil && m != nil {
				return m, nil
			}
		}
		if attempt == 0 { // 260 or a login page: the session ran out
			if err := b.login(ctx, true); err != nil {
				return nil, err
			}
		}
	}
	return nil, berr("network", "digi4school does not answer the shelf")
}

// RemoteShelf is the books of the account, newest school year first, one entry per book id.
func (b *Books) RemoteShelf(ctx context.Context, refresh bool) ([]Remote, error) {
	b.mu.Lock()
	if b.hasShelf && !refresh && time.Since(b.shelfAt) < ShelfSeconds*time.Second {
		out := b.shelf
		b.mu.Unlock()
		return out, nil
	}
	b.mu.Unlock()
	data, err := b.synch(ctx)
	if err != nil {
		return nil, err
	}
	list, _ := data["books"].([]any)
	books, seen := []Remote{}, map[int]bool{}
	for _, x := range list {
		m, ok := x.(map[string]any)
		if !ok {
			continue
		}
		id, ok := pyInt(m["id"])
		if !ok || seen[id] || !truthy(m["code"]) {
			continue
		}
		seen[id] = true
		books = append(books, Remote{
			ID:        id,
			Code:      pyStr(m["code"]),
			Title:     strings.TrimFunc(orStr(m["title"]), pySpace),
			Publisher: strings.TrimFunc(orStr(m["publisher"]), pySpace),
		})
	}
	b.mu.Lock()
	b.shelf, b.shelfAt, b.hasShelf = books, time.Now(), true
	b.mu.Unlock()
	return books, nil
}

// ShelfBook is a shelf entry joined with the local state.
type ShelfBook struct {
	ID        int     `json:"id"`
	Code      string  `json:"code"`
	Title     string  `json:"title"`
	Publisher string  `json:"publisher"`
	State     string  `json:"state"`
	Pages     int     `json:"pages"`
	Done      int     `json:"done"`
	Error     *string `json:"error"`
	Cover     bool    `json:"cover"`
	Text      bool    `json:"text"`
}

func (s ShelfBook) remote() Remote {
	return Remote{ID: s.ID, Code: s.Code, Title: s.Title, Publisher: s.Publisher}
}

// Shelf is the remote shelf with the local state; without a login only the books already downloaded.
func (b *Books) Shelf(ctx context.Context, refresh bool) ([]ShelfBook, error) {
	books, err := b.RemoteShelf(ctx, refresh)
	if err != nil {
		var be *Error
		if !errors.As(err, &be) || !be.NotConnected() {
			return nil, err
		}
		books = nil
	}
	known := map[int]bool{}
	for _, x := range books {
		known[x.ID] = true
	}
	all := append([]Remote{}, books...)
	files, _ := filepath.Glob(filepath.Join(b.root, "*", "meta.json"))
	sort.Strings(files)
	for _, f := range files {
		m := readMeta(f)
		if m != nil && !known[m.ID] {
			all = append(all, Remote{ID: m.ID, Code: m.Code, Title: m.Title, Publisher: m.Publisher})
		}
	}
	out := make([]ShelfBook, 0, len(all))
	for _, x := range all {
		st := b.LocalState(x.ID)
		out = append(out, ShelfBook{x.ID, x.Code, x.Title, x.Publisher, st.State, st.Pages, st.Done, st.Error, st.Cover, st.Text})
	}
	return out, nil
}

// ---- local files ----

// PageInfo is one page of meta.json.
type PageInfo struct {
	Label string  `json:"label"`
	W     float64 `json:"w"`
	H     float64 `json:"h"`
}

// TocItem is one bookmark; Page is the viewer page (1-based over all volumes).
type TocItem struct {
	Title string `json:"title"`
	Page  int    `json:"page"`
}

// Meta is DATA_DIR/books/<id>/meta.json.
type Meta struct {
	ID        int        `json:"id"`
	Code      string     `json:"code"`
	Title     string     `json:"title"`
	Publisher string     `json:"publisher"`
	State     string     `json:"state"`
	Text      bool       `json:"text"`
	Error     *string    `json:"error"`
	Pages     []PageInfo `json:"pages"`
	Toc       []TocItem  `json:"toc"`
	Place     *int       `json:"place,omitempty"`
}

// metaJSON is json.dumps(meta, ensure_ascii=False) in Python's key order.
func metaJSON(m *Meta) string {
	pages := make([]any, 0, len(m.Pages))
	for _, p := range m.Pages {
		pages = append(pages, core.O{{K: "label", V: p.Label}, {K: "w", V: core.PyFloat(p.W)}, {K: "h", V: core.PyFloat(p.H)}})
	}
	toc := make([]any, 0, len(m.Toc))
	for _, t := range m.Toc {
		toc = append(toc, core.O{{K: "title", V: t.Title}, {K: "page", V: t.Page}})
	}
	var e any
	if m.Error != nil {
		e = *m.Error
	}
	o := core.O{
		{K: "id", V: m.ID}, {K: "code", V: m.Code}, {K: "title", V: m.Title}, {K: "publisher", V: m.Publisher},
		{K: "state", V: m.State}, {K: "text", V: m.Text}, {K: "error", V: e}, {K: "pages", V: pages}, {K: "toc", V: toc},
	}
	if m.Place != nil {
		o = append(o, core.KV{K: "place", V: *m.Place})
	}
	return core.PyJSON(o)
}

func (b *Books) bookDir(id int) string { return filepath.Join(b.root, strconv.Itoa(id)) }

func (b *Books) pageFile(id, n int) string {
	return filepath.Join(b.bookDir(id), "p", strconv.Itoa(n)+".svg")
}

func (b *Books) coverFile(id int) string { return filepath.Join(b.bookDir(id), "cover.jpg") }

func readMeta(path string) *Meta {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var m Meta
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return &m
}

// Meta of a downloaded book, nil when never opened.
func (b *Books) Meta(id int) *Meta { return readMeta(filepath.Join(b.bookDir(id), "meta.json")) }

func (b *Books) writeMeta(m *Meta) error {
	return writeAtomic(filepath.Join(b.bookDir(m.ID), "meta.json"), []byte(metaJSON(m)))
}

// writeAtomic writes path via path with suffix .tmp (Python's with_suffix(".tmp").replace).
func writeAtomic(path string, data []byte) error {
	tmp := strings.TrimSuffix(path, filepath.Ext(path)) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

// State is the local download state of a book.
type State struct {
	State string
	Pages int
	Done  int
	Error *string
	Cover bool
	Text  bool
}

// LocalState: none (never opened), loading (no text yet), text (text and first pages there, rest loading), ready,
// error; partial when a download with text was stopped by a restart.
func (b *Books) LocalState(id int) State {
	m := b.Meta(id)
	if m == nil {
		m = &Meta{State: "none"}
	}
	st := State{State: m.State, Pages: len(m.Pages), Error: m.Error, Cover: isFile(b.coverFile(id)), Text: m.Text}
	if st.State == "" {
		st.State = "none"
	}
	if st.State == "ready" {
		st.Done = st.Pages
	}
	b.mu.Lock()
	p := b.progress[id]
	var prog [2]int
	if p != nil {
		prog = *p
	}
	b.mu.Unlock()
	if p != nil {
		st.Done = prog[0]
		if prog[1] != 0 {
			st.Pages = prog[1]
		}
	} else if st.State == "loading" {
		st.State = "error"
	} else if st.State == "text" {
		st.State = "partial"
	}
	return st
}

// Remove drops a downloaded book (files and text).
func (b *Books) Remove(id int) error {
	b.mu.Lock()
	j := b.jobs[id]
	b.mu.Unlock()
	if j != nil && !j.finished() {
		j.cancel()
		select {
		case <-j.done:
		case <-time.After(b.removeWait):
		}
	}
	b.textMu.Lock()
	defer b.textMu.Unlock()
	_ = os.RemoveAll(b.bookDir(id))
	db, err := b.index()
	if err != nil {
		return err
	}
	return b.deleteText(db, id)
}

// ---- Python value helpers ----

// pyInt accepts a JSON integer (not 1.0, not a bool), like isinstance(x, int).
func pyInt(v any) (int, bool) {
	n, ok := v.(json.Number)
	if !ok || strings.ContainsAny(string(n), ".eE") {
		return 0, false
	}
	i, err := n.Int64()
	return int(i), err == nil
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case bool:
		return x
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// pyStr is str(x) for JSON values.
func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

// orStr is str(x or "").
func orStr(v any) string {
	if !truthy(v) {
		return ""
	}
	return pyStr(v)
}
