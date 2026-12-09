package absences

// Minimal WebUntis client (port of untis.py): JSON-RPC for login and master data, the web UI's REST
// endpoints for absences. Schools lock accounts after failed logins, so nothing here retries a login.
// One pull = login, the whole school year, logout (sessions idle out within minutes).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
	_ "time/tzdata" // Europe/Vienna without system zoneinfo

	"github.com/galsever/school/server-go/internal/core"
)

const userAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Safari/537.36"

var vienna = mustZone("Europe/Vienna")

func mustZone(name string) *time.Location {
	l, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return l
}

// UntisError is a failed WebUntis call; Code is the JSON-RPC error code or 404 for an unknown school.
type UntisError struct {
	Msg  string
	Code *int64
}

func (e *UntisError) Error() string { return e.Msg }

func untisErr(msg string, code int64) *UntisError { return &UntisError{Msg: msg, Code: &code} }

// BadCredentials: wrong username or password, never retry automatically.
func (e *UntisError) BadCredentials() bool { return e.Code != nil && *e.Code == -8504 }

// UnknownSchool: the server has no school of that login name (HTTP 404, before any password check).
func (e *UntisError) UnknownSchool() bool { return e.Code != nil && *e.Code == 404 }

func toUntisDate(iso string) int64 {
	var n int64
	fmt.Sscan(strings.ReplaceAll(iso, "-", ""), &n)
	return n
}

func fromUntisDate(n int64) string {
	s := fmt.Sprint(n)
	if len(s) < 8 {
		return s
	}
	return s[:4] + "-" + s[4:6] + "-" + s[6:8]
}

func parseISO(iso string) (time.Time, error) { return time.Parse("2006-01-02", iso) }

func addDays(iso string, days int) string {
	t, err := parseISO(iso)
	if err != nil {
		return iso
	}
	return t.AddDate(0, 0, days).Format("2006-01-02")
}

func utcISO(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// chunks splits [start, end] into pieces of at most days days.
func chunks(start, end string, days int) [][2]string {
	var out [][2]string
	for start <= end {
		last := addDays(start, days-1)
		out = append(out, [2]string{start, min(last, end)})
		start = addDays(start, days)
	}
	return out
}

// webuntis holds where the client goes (tests point it at a fake server).
type webuntis struct {
	base      func(server string) string // "https://<server>/WebUntis"
	searchURL string                     // the public school search
	timeout   time.Duration
}

func defaultWebuntis() webuntis {
	return webuntis{
		base:      func(server string) string { return "https://" + server + "/WebUntis" },
		searchURL: "https://mobile.webuntis.com/ms/schoolquery2",
		timeout:   30 * time.Second,
	}
}

type session struct {
	base       string
	school     string
	cookies    core.O // name -> value, in insertion order like the Python dict
	http       *http.Client
	rpcID      int
	personID   any
	personType int64
	klasseID   any
}

// errName is the closest to httpx's exception class names in Python's "<method>: <ExceptionName>".
func errName(err error) string {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "ReadTimeout"
	}
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Op == "dial" {
		return "ConnectError"
	}
	return "HTTPError"
}

func (w webuntis) newSession(server, school string) *session {
	return &session{
		base:    w.base(server),
		school:  school,
		cookies: core.O{{K: "schoolname", V: "_" + base64.StdEncoding.EncodeToString([]byte(school))}},
		http: &http.Client{
			Timeout:       w.timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (w webuntis) login(ctx context.Context, server, school, user, password string) (*session, error) {
	s := w.newSession(server, school)
	res, err := s.rpc(ctx, "authenticate", core.O{{K: "user", V: user}, {K: "password", V: password}, {K: "client", V: "school"}})
	if err != nil {
		return nil, err
	}
	r, _ := res.(map[string]any)
	sid := r["sessionId"]
	if sid == nil {
		return nil, &UntisError{Msg: "authenticate: no session"}
	}
	s.cookies.Set("JSESSIONID", fmt.Sprint(sid))
	s.personID = orZero(r["personId"])
	s.personType = numInt(r["personType"])
	s.klasseID = orZero(r["klasseId"])
	return s, nil
}

func orZero(v any) any {
	if !truthy(v) {
		return int64(0)
	}
	return v
}

func (s *session) headers(req *http.Request, extra map[string]string) {
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Accept", "application/json")
	parts := make([]string, 0, len(s.cookies))
	for _, kv := range s.cookies {
		parts = append(parts, kv.K+"="+kv.V.(string))
	}
	req.Header.Set("Cookie", strings.Join(parts, "; "))
	for k, v := range extra {
		req.Header.Set(k, v)
	}
}

func (s *session) keepCookies(res *http.Response) {
	for _, c := range res.Cookies() {
		s.cookies.Set(c.Name, c.Value)
	}
}

func decodeJSON(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func (s *session) rpc(ctx context.Context, method string, params any) (any, error) {
	s.rpcID++
	if params == nil {
		params = core.O{}
	}
	body, _ := json.Marshal(core.O{{K: "id", V: fmt.Sprint(s.rpcID)}, {K: "method", V: method}, {K: "params", V: params}, {K: "jsonrpc", V: "2.0"}})
	req, err := http.NewRequestWithContext(ctx, "POST", s.base+"/jsonrpc.do?school="+quote(s.school), bytes.NewReader(body))
	if err != nil {
		return nil, &UntisError{Msg: method + ": InvalidURL"}
	}
	s.headers(req, map[string]string{"Content-Type": "application/json"})
	res, err := s.http.Do(req)
	if err != nil {
		return nil, &UntisError{Msg: method + ": " + errName(err)}
	}
	raw, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		return nil, &UntisError{Msg: method + ": " + errName(err)}
	}
	s.keepCookies(res)
	if res.StatusCode == 404 {
		return nil, untisErr(method+": school not found", 404)
	}
	if res.StatusCode != 200 {
		return nil, &UntisError{Msg: fmt.Sprintf("%s: HTTP %d", method, res.StatusCode)}
	}
	v, err := decodeJSON(raw)
	m, ok := v.(map[string]any)
	if err != nil || !ok {
		return nil, &UntisError{Msg: method + ": no JSON answer (session expired?)"}
	}
	if e, ok := m["error"].(map[string]any); ok && len(e) > 0 {
		msg := "None"
		if x, ok := e["message"]; ok && x != nil {
			msg = fmt.Sprint(x)
		}
		ue := &UntisError{Msg: method + ": " + msg}
		if c, ok := e["code"].(json.Number); ok {
			if n, err := c.Int64(); err == nil {
				ue.Code = &n
			}
		}
		return nil, ue
	}
	return m["result"], nil
}

type bearer struct{ token, tenantID string }

// rest is a GET on the web UI's REST API (cookie session, optional bearer).
func (s *session) rest(ctx context.Context, path string, b *bearer) (map[string]any, error) {
	name, _, _ := strings.Cut(path, "?")
	req, err := http.NewRequestWithContext(ctx, "GET", s.base+path, nil)
	if err != nil {
		return nil, &UntisError{Msg: name + ": InvalidURL"}
	}
	extra := map[string]string{}
	if b != nil {
		extra["Authorization"] = "Bearer " + b.token
		if b.tenantID != "" {
			extra["Tenant-Id"] = b.tenantID
		}
	}
	s.headers(req, extra)
	res, err := s.http.Do(req)
	if err != nil {
		return nil, &UntisError{Msg: name + ": " + errName(err)}
	}
	raw, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil {
		return nil, &UntisError{Msg: name + ": " + errName(err)}
	}
	s.keepCookies(res)
	if res.StatusCode != 200 {
		return nil, &UntisError{Msg: fmt.Sprintf("%s: HTTP %d", name, res.StatusCode)}
	}
	v, err := decodeJSON(raw)
	if err != nil {
		return nil, &UntisError{Msg: name + ": no JSON answer"}
	}
	m, _ := v.(map[string]any)
	return m, nil
}

// token is the short-lived JWT for /api/rest/view/v1/* (plain text answer).
func (s *session) token(ctx context.Context) (*bearer, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", s.base+"/api/token/new", nil)
	if err != nil {
		return nil, &UntisError{Msg: "token/new: InvalidURL"}
	}
	s.headers(req, nil)
	res, err := s.http.Do(req)
	if err != nil {
		return nil, &UntisError{Msg: "token/new: " + errName(err)}
	}
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	s.keepCookies(res)
	if res.StatusCode != 200 {
		return nil, &UntisError{Msg: fmt.Sprintf("token/new: HTTP %d", res.StatusCode)}
	}
	b := &bearer{token: strings.TrimSpace(string(raw))}
	if parts := strings.Split(b.token, "."); len(parts) > 1 {
		if dec, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "=")); err == nil {
			if v, err := decodeJSON(dec); err == nil {
				if m, ok := v.(map[string]any); ok && m["tenant_id"] != nil {
					b.tenantID = pyStr(m["tenant_id"])
				}
			}
		}
	}
	return b, nil
}

func (s *session) logout(ctx context.Context) {
	_, _ = s.rpc(ctx, "logout", nil)
	s.http.CloseIdleConnections()
}

// findSchool is the login name of the one school on this WebUntis host, from the public school search.
func (w webuntis) findSchool(ctx context.Context, server string) string {
	host, _, _ := strings.Cut(server, ".")
	body, _ := json.Marshal(core.O{{K: "id", V: "1"}, {K: "method", V: "searchSchool"},
		{K: "params", V: []any{core.O{{K: "search", V: host}}}}, {K: "jsonrpc", V: "2.0"}})
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", w.searchURL, bytes.NewReader(body))
	if err != nil {
		return ""
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	v, err := decodeJSON(raw)
	if err != nil {
		return ""
	}
	m, _ := v.(map[string]any)
	result, _ := m["result"].(map[string]any)
	schools, _ := result["schools"].([]any)
	var names []string
	for _, x := range schools {
		sc, _ := x.(map[string]any)
		if strings.EqualFold(pyStr(sc["server"]), server) && truthy(sc["loginName"]) {
			names = append(names, pyStr(sc["loginName"]))
		}
	}
	if len(names) == 1 {
		return names[0]
	}
	return ""
}

// checkLogin is one login and logout, to verify credentials before they are stored.
func (w webuntis) checkLogin(ctx context.Context, server, school, user, password string) error {
	s, err := w.login(ctx, server, school, user, password)
	if err != nil {
		return err
	}
	s.logout(ctx)
	return nil
}

// fetchSnapshot is everything the absence pages need, as the raw WebUntis shapes (dates YYYYMMDD, times HHMM).
func (w webuntis) fetchSnapshot(ctx context.Context, server, school, user, password, today string, now time.Time) (core.O, error) {
	s, err := w.login(ctx, server, school, user, password)
	if err != nil {
		return nil, err
	}
	defer s.logout(context.WithoutCancel(ctx))
	schoolyear, err := s.rpc(ctx, "getCurrentSchoolyear", nil)
	if err != nil {
		return nil, err
	}
	holidays, err := s.rpc(ctx, "getHolidays", nil)
	if err != nil {
		return nil, err
	}
	timegrid, err := s.rpc(ctx, "getTimegridUnits", nil)
	if err != nil {
		return nil, err
	}
	sy, _ := schoolyear.(map[string]any)
	start := fromUntisDate(numInt(sy["startDate"]))
	end := min(today, fromUntisDate(numInt(sy["endDate"])))

	// Timetable in 4-week pieces, one after another (Spengergasse resets bursts of requests).
	personType := s.personType
	if personType == 0 {
		personType = 5
	}
	lessons := []any{}
	for _, c := range chunks(start, end, 28) {
		r, err := s.rpc(ctx, "getTimetable", core.O{{K: "options", V: core.O{
			{K: "element", V: core.O{{K: "id", V: s.personID}, {K: "type", V: personType}}},
			{K: "startDate", V: toUntisDate(c[0])},
			{K: "endDate", V: toUntisDate(c[1])},
			{K: "showInfo", V: true},
			{K: "showSubstText", V: true},
			{K: "showLsText", V: true},
			{K: "klasseFields", V: []string{"id", "name", "longname"}},
			{K: "subjectFields", V: []string{"id", "name", "longname"}},
		}}})
		if err != nil {
			return nil, err
		}
		if l, ok := r.([]any); ok {
			lessons = append(lessons, l...)
		}
	}

	span := fmt.Sprintf("startDate=%d&endDate=%d&studentId=%s&excuseStatusId=-1", toUntisDate(start), toUntisDate(end), pyStr(s.personID))
	ab, err := s.rest(ctx, "/api/classreg/absences/students?"+span, nil)
	if err != nil {
		return nil, err
	}
	absences := dig(ab, "data", "absences")
	if !truthy(absences) {
		absences = []any{}
	}

	// Per-lesson view: once without lateness (real absences), once lateness only.
	// Not every school lets students call it; the model then falls back to its own overlap logic.
	var absenceTimes, latenessTimes any
	at := "/api/classreg/absencetimes/student?" + span
	if r, err := s.rest(ctx, at+"&excludeAbsences=false&excludeLateness=true", nil); err == nil {
		absenceTimes = dig(r, "data", "absenceTimes")
		if r, err := s.rest(ctx, at+"&excludeAbsences=true&excludeLateness=false", nil); err == nil {
			latenessTimes = dig(r, "data", "absenceTimes")
		}
	}

	var displayName any
	if tok, err := s.token(ctx); err == nil {
		if app, err := s.rest(ctx, "/api/rest/view/v1/app/data", tok); err == nil {
			displayName = dig(app, "user", "person", "displayName")
		}
	}

	return core.O{
		{K: "fetchedAt", V: utcISO(now)},
		{K: "personId", V: s.personID},
		{K: "klasseId", V: s.klasseID},
		{K: "displayName", V: displayName},
		{K: "schoolyear", V: schoolyear},
		{K: "holidays", V: holidays},
		{K: "timegrid", V: timegrid},
		{K: "lessons", V: lessons},
		{K: "absences", V: absences},
		{K: "absenceTimes", V: absenceTimes},
		{K: "latenessTimes", V: latenessTimes},
	}, nil
}

// dig is Python's ((m.get(a) or {}).get(b) or {}).get(c).
func dig(m map[string]any, keys ...string) any {
	var v any = m
	for _, k := range keys {
		mm, _ := v.(map[string]any)
		v = mm[k]
	}
	return v
}

// ---- small Python-like helpers for decoded JSON ----

// truthy is Python's bool(v) for decoded JSON.
func truthy(v any) bool {
	if m, ok := v.(map[string]any); ok {
		return len(m) > 0
	}
	return core.Args{"x": v}.Bool("x")
}

func numInt(v any) int64 {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		f, _ := x.Float64()
		return int64(f)
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	}
	return 0
}

// pyStr is Python's str(v) for JSON values.
func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	}
	return core.Args{"x": v}.Str("x")
}

// quote is urllib.parse.quote(s, safe="").
func quote(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
