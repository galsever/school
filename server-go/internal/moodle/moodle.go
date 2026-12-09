// Package moodle is the school Moodle through the mobile app web service (moodle_mobile_app): login, calls,
// cache, files, the API shapes, the website session for plugins without an app API, the routes under
// /api/moodle and the moodle_* MCP tools. Port of server/school/moodle.py and moodle_api.py.
//
// Every read goes through a short cache (cacheSeconds); DropCache is the reload button. A rejected password is
// stored as blocked and never tried again until the login is changed, so a typo cannot lock the account.
// Never log a Moodle file address: with the key added it opens the account.
package moodle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/galsever/school/server-go/internal/core"
)

const (
	service      = "moodle_mobile_app"
	defaultURL   = "https://moodle.spengergasse.at"
	maxDownload  = 60 * 1024 * 1024 // files read into memory (text for the model, files kept in a submission)
	cacheSeconds = 60
	linkSeconds  = 15 * 60
)

var tz = mustZone("Europe/Vienna")

func mustZone(name string) *time.Location {
	l, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return l
}

// Error is an error Moodle answered, or our own (code not_connected, invalidlogin, bad_url, ...).
type Error struct {
	Msg  string
	Code string
}

func (e *Error) Error() string    { return e.Msg }
func (e *Error) ToolText() string { return e.Msg }

// NotConnected is true for a missing or rejected login.
func (e *Error) NotConnected() bool { return e.Code == "not_connected" || e.Code == "invalidlogin" }

// HTTPStatus is main.py's MoodleError handler.
func (e *Error) HTTPStatus() (int, string, string) {
	if e.NotConnected() {
		return 409, "moodle_not_connected", e.Msg
	}
	status := map[string]int{"not_found": 404, "web_login": 502, "bad_url": 400, "bad_request": 400, "locked": 400, "warning": 400}[e.Code]
	if status == 0 {
		status = 502
	}
	return status, "moodle", core.Clip(e.Msg, 300)
}

func merr(code, format string, a ...any) *Error {
	return &Error{Msg: fmt.Sprintf(format, a...), Code: code}
}

// Moodle is the client with its cache and sessions.
type Moodle struct {
	d      core.Deps
	log    *slog.Logger
	client *http.Client // web service: no redirects (the key must not follow one)
	login  string       // DATA_DIR/moodle.json
	stateP string       // DATA_DIR/moodle-token.json

	tokenMu sync.Mutex // one login at a time
	mu      sync.Mutex // state, site, cache, flying
	state   map[string]any
	site    map[string]any
	cache   map[string]cacheHit
	flying  map[string]*flight

	webMu      sync.Mutex
	webc       *http.Client  // website session (cookies in memory only)
	webTimeout time.Duration // website: longest wait for an answer or the next body bytes (Python: 60 s)
}

type cacheHit struct {
	at    time.Time
	value any
}

type flight struct {
	done  chan struct{}
	value any
	err   error
}

// New builds the Moodle area.
func New(d core.Deps) (*Moodle, error) {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	m := &Moodle{
		d:      d,
		log:    log,
		login:  d.Cfg.Path("moodle.json"),
		stateP: d.Cfg.Path("moodle-token.json"),
		cache:  map[string]cacheHit{},
		flying: map[string]*flight{},

		webTimeout: 60 * time.Second,
	}
	m.SetTransport(http.DefaultTransport)
	return m, nil
}

// SetTransport swaps the HTTP transport (tests use a fake Moodle).
func (m *Moodle) SetTransport(t http.RoundTripper) {
	m.client = &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	m.webMu.Lock()
	m.webc = nil
	m.webMu.Unlock()
}

// ---- login and token -----------------------------------------------------------------

// Login is the stored login {url, user, password}.
type Login struct{ URL, User, Password string }

// loadLogin reads DATA_DIR/moodle.json; without it the environment counts (development).
func (m *Moodle) loadLogin() *Login {
	var c map[string]any
	b, err := os.ReadFile(m.login)
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil || c == nil {
		c = map[string]any{"user": os.Getenv("MOODLE_USERNAME"), "password": os.Getenv("MOODLE_PASSWORD")}
	}
	u := str(c["url"])
	if u == "" {
		u = os.Getenv("MOODLE_URL")
	}
	if u == "" {
		u = defaultURL
	}
	l := &Login{URL: strings.TrimRight(u, "/"), User: str(c["user"]), Password: str(c["password"])}
	if l.User == "" || l.Password == "" {
		return nil
	}
	return l
}

func loginHash(l *Login) string {
	h := sha256.Sum256([]byte(l.URL + "|" + l.User + "|" + l.Password))
	return hex.EncodeToString(h[:])
}

func (m *Moodle) readState() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state == nil {
		var s map[string]any
		if b, err := os.ReadFile(m.stateP); err == nil {
			_ = json.Unmarshal(b, &s)
		}
		if s == nil {
			s = map[string]any{}
		}
		m.state = s
	}
	return m.state
}

// writePrivate writes a 0600 file like Python's touch(0o600), chmod, write_text.
func writePrivate(path, text string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_ = f.Chmod(0o600)
	_, err = f.WriteString(text)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func (m *Moodle) writeState(state core.O) error {
	s := map[string]any{}
	for _, kv := range state {
		s[kv.K] = kv.V
	}
	m.mu.Lock()
	m.state, m.site = s, nil
	m.mu.Unlock()
	return writePrivate(m.stateP, core.PyJSON(state))
}

// fetchToken is one login at Moodle; code invalidlogin = wrong user or password.
func (m *Moodle) fetchToken(ctx context.Context, l *Login) (string, error) {
	form := url.Values{"username": {l.User}, "password": {l.Password}, "service": {service}}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var out map[string]any
	body, _, err := m.post(ctx, l.URL+"/login/token.php", form)
	if err == nil {
		err = decode(body, &out)
	}
	if err != nil {
		return "", merr("network", "Moodle login failed: %s", netErr(err))
	}
	if tok := str(out["token"]); tok != "" {
		return tok, nil
	}
	msg := firstStr(out["error"], out["message"], "Moodle login failed")
	return "", &Error{Msg: msg, Code: str(out["errorcode"])}
}

func (m *Moodle) token(ctx context.Context, rejected string) (string, error) {
	l := m.loadLogin()
	if l == nil {
		return "", &Error{"Moodle is not connected", "not_connected"}
	}
	key := loginHash(l)
	m.tokenMu.Lock()
	defer m.tokenMu.Unlock()
	state := m.readState()
	if str(state["blocked"]) == key {
		return "", &Error{"Moodle rejects the stored login", "invalidlogin"}
	}
	if tok := str(state["token"]); str(state["key"]) == key && tok != "" && tok != rejected {
		return tok, nil
	}
	tok, err := m.fetchToken(ctx, l)
	if err != nil {
		var e *Error
		if errors.As(err, &e) && e.Code == "invalidlogin" {
			_ = m.writeState(core.O{{K: "blocked", V: key}})
		}
		return "", err
	}
	if err := m.writeState(core.O{{K: "key", V: key}, {K: "token", V: tok}}); err != nil {
		return "", err
	}
	return tok, nil
}

// Status is GET /api/moodle/login.
type Status struct {
	Configured bool   `json:"configured"`
	URL        string `json:"url"`
	User       string `json:"user"`
	Blocked    bool   `json:"blocked"`
}

func (m *Moodle) Status() Status {
	l := m.loadLogin()
	if l == nil {
		return Status{URL: defaultURL}
	}
	return Status{Configured: true, URL: l.URL, User: l.User, Blocked: str(m.readState()["blocked"]) == loginHash(l)}
}

var httpsURL = regexp.MustCompile(`^https://[^/\s]+(/[^\s]*)?$`)

// SetLogin stores the login after one check at Moodle; an empty password keeps the stored one.
// Errors are *core.BadArgs (Python ValueError).
func (m *Moodle) SetLogin(ctx context.Context, rawURL, user, password string) error {
	old := m.loadLogin()
	if old == nil {
		old = &Login{}
	}
	u := strings.TrimSpace(rawURL)
	if u == "" {
		u = old.URL
	}
	if u == "" {
		u = defaultURL
	}
	if password == "" {
		password = old.Password
	}
	n := &Login{URL: strings.TrimRight(u, "/"), User: strings.TrimSpace(user), Password: password}
	if !httpsURL.MatchString(n.URL) {
		return &core.BadArgs{Msg: "The Moodle address must start with https://"}
	}
	if n.User == "" || n.Password == "" {
		return &core.BadArgs{Msg: "User and password are needed"}
	}
	if str(m.readState()["blocked"]) == loginHash(n) {
		return &core.BadArgs{Msg: "Moodle already rejected this login"}
	}
	tok, err := m.fetchToken(ctx, n)
	if err != nil {
		var e *Error
		if errors.As(err, &e) && e.Code == "invalidlogin" {
			return &core.BadArgs{Msg: "Wrong user or password"}
		}
		return &core.BadArgs{Msg: err.Error()}
	}
	if err := writePrivate(m.login, core.PyJSON(core.O{{K: "url", V: n.URL}, {K: "user", V: n.User}, {K: "password", V: n.Password}})); err != nil {
		return err
	}
	if err := m.writeState(core.O{{K: "key", V: loginHash(n)}, {K: "token", V: tok}}); err != nil {
		return err
	}
	m.DropCache()
	return nil
}

// ---- web service calls ---------------------------------------------------------------

// flatten writes nested params the way Moodle expects them: a[0][b]=c (map keys sorted).
func flatten(prefix string, value any, out url.Values) {
	switch v := value.(type) {
	case nil:
	case map[string]any:
		for _, k := range sortedKeys(v) {
			p := k
			if prefix != "" {
				p = prefix + "[" + k + "]"
			}
			flatten(p, v[k], out)
		}
	case []any:
		for i, x := range v {
			flatten(fmt.Sprintf("%s[%d]", prefix, i), x, out)
		}
	case []int:
		for i, x := range v {
			flatten(fmt.Sprintf("%s[%d]", prefix, i), x, out)
		}
	case []int64:
		for i, x := range v {
			flatten(fmt.Sprintf("%s[%d]", prefix, i), x, out)
		}
	case bool:
		if v {
			out.Set(prefix, "1")
		} else {
			out.Set(prefix, "0")
		}
	default:
		out.Set(prefix, str(v))
	}
}

func raiseIfError(body any) error {
	b, ok := body.(map[string]any)
	if ok && (truthy(b["exception"]) || truthy(b["errorcode"])) {
		return &Error{Msg: firstStr(b["message"], b["error"], "Moodle error"), Code: str(b["errorcode"])}
	}
	return nil
}

// withToken runs run(token); a token Moodle no longer accepts is replaced once.
func withToken[T any](ctx context.Context, m *Moodle, run func(token string) (T, error)) (T, error) {
	tok, err := m.token(ctx, "")
	if err != nil {
		var zero T
		return zero, err
	}
	v, err := run(tok)
	var e *Error
	if err == nil || !errors.As(err, &e) || e.Code != "invalidtoken" {
		return v, err
	}
	if tok, err = m.token(ctx, tok); err != nil {
		var zero T
		return zero, err
	}
	return run(tok)
}

// post sends a form and returns the body (no redirects followed).
func (m *Moodle) post(ctx context.Context, u string, form url.Values) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", u, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return b, resp.StatusCode, err
}

// Call runs a web service function.
func (m *Moodle) Call(ctx context.Context, fn string, params map[string]any) (any, error) {
	return withToken(ctx, m, func(token string) (any, error) {
		form := url.Values{}
		flatten("", params, form)
		form.Set("wstoken", token)
		form.Set("wsfunction", fn)
		form.Set("moodlewsrestformat", "json")
		l := m.loadLogin()
		if l == nil {
			return nil, &Error{"Moodle is not connected", "not_connected"}
		}
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		body, status, err := m.post(cctx, l.URL+"/webservice/rest/server.php", form)
		if err != nil {
			return nil, merr("network", "Moodle does not answer: %s", netErr(err))
		}
		if status != 200 {
			return nil, merr("http", "%s: HTTP %d", fn, status)
		}
		var out any
		if decode(body, &out) != nil {
			return nil, merr("http", "%s: no JSON answer", fn)
		}
		if err := raiseIfError(out); err != nil {
			return nil, err
		}
		return out, nil
	})
}

// Cached is Call with a cache of cacheSeconds; the same call running twice at once is sent once.
// Cached values are shared: never change them.
func (m *Moodle) Cached(ctx context.Context, fn string, params map[string]any) (any, error) {
	if params == nil {
		params = map[string]any{}
	}
	key := fn + core.PyJSON(params)
	m.mu.Lock()
	if hit, ok := m.cache[key]; ok && time.Since(hit.at) < cacheSeconds*time.Second {
		m.mu.Unlock()
		return hit.value, nil
	}
	f := m.flying[key]
	if f == nil {
		f = &flight{done: make(chan struct{})}
		m.flying[key] = f
		go func() {
			// like asyncio.shield: a caller that goes away does not cancel the shared call
			f.value, f.err = m.Call(context.WithoutCancel(ctx), fn, params)
			m.mu.Lock()
			if f.err == nil {
				m.cache[key] = cacheHit{time.Now(), f.value}
			}
			delete(m.flying, key)
			m.mu.Unlock()
			close(f.done)
		}()
	}
	m.mu.Unlock()
	select {
	case <-f.done:
		return f.value, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// DropCache empties the cache (the reload button).
func (m *Moodle) DropCache() {
	m.mu.Lock()
	m.cache = map[string]cacheHit{}
	m.mu.Unlock()
}

func (m *Moodle) siteInfo(ctx context.Context) (map[string]any, error) {
	m.mu.Lock()
	s := m.site
	m.mu.Unlock()
	if s != nil {
		return s, nil
	}
	v, err := m.Call(ctx, "core_webservice_get_site_info", nil)
	if err != nil {
		return nil, err
	}
	s = mp(v)
	m.mu.Lock()
	m.site = s
	m.mu.Unlock()
	return s, nil
}

func (m *Moodle) userID(ctx context.Context) (any, error) {
	s, err := m.siteInfo(ctx)
	if err != nil {
		return nil, err
	}
	return s["userid"], nil
}

// ---- small helpers for Moodle's JSON -----------------------------------------------------

func decode(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("extra data")
	}
	return nil
}

// netErr is the text of a network error without the address (a file address carries the key).
func netErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	s := tokenRe.ReplaceAllString(err.Error(), "token=***")
	if s == "" {
		return fmt.Sprintf("%T", err)
	}
	return s
}

var tokenRe = regexp.MustCompile(`token=[^&\s"]+`)
