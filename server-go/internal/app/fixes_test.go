package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/galsever/school/server-go/internal/core"
	"github.com/galsever/school/server-go/internal/teams"
)

const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

func mcpDo(s *Server, token, method, body, accept string) *httptest.ResponseRecorder {
	h := map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/json"}
	if accept != "" {
		h["Accept"] = accept
	}
	return do(s.Handler, method, "/api/mcp", body, h)
}

func TestMCPTransportLikePython(t *testing.T) {
	s, cfg := newApp(t, "none")
	tok := cfg.MCPToken
	for _, acc := range []string{"application/json", "", "text/event-stream"} {
		if w := mcpDo(s, tok, "POST", initBody, acc); w.Code != 200 || !strings.Contains(w.Body.String(), `"serverInfo"`) {
			t.Fatalf("accept %q: %d %s", acc, w.Code, w.Body.String())
		}
	}
	if w := mcpDo(s, tok, "DELETE", "", ""); w.Code != 204 {
		t.Fatal("delete", w.Code)
	}
	if w := mcpDo(s, "wrong-token-wrong-token-wrong", "DELETE", "", ""); w.Code != 401 {
		t.Fatal("delete without token", w.Code)
	}
	if w := mcpDo(s, tok, "GET", "", ""); w.Code != 405 {
		t.Fatal("get", w.Code)
	}
	if w := mcpDo(s, tok, "POST", "{bad", ""); w.Code != 400 || w.Body.String() != `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}` {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := mcpDo(s, tok, "POST", `{"jsonrpc":"2.0","id":7,"method":"nope"}`, ""); w.Code != 200 || w.Body.String() != `{"jsonrpc":"2.0","id":7,"error":{"code":-32601,"message":"Method not found"}}` {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := mcpDo(s, tok, "POST", `{"jsonrpc":"2.0","id":"x","method":"tools/call","params":{"name":"nope"}}`, ""); w.Code != 200 || w.Body.String() != `{"jsonrpc":"2.0","id":"x","error":{"code":-32602,"message":"Unknown tool"}}` {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := mcpDo(s, tok, "POST", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, ""); w.Code != 202 {
		t.Fatal(w.Code, w.Body.String())
	}
	// initialize advertises logging (the go-sdk default mcpkit keeps), so logging/setLevel must answer
	if w := mcpDo(s, tok, "POST", initBody, ""); !strings.Contains(w.Body.String(), `"logging":{}`) {
		t.Fatal(w.Body.String())
	}
	if w := mcpDo(s, tok, "POST", `{"jsonrpc":"2.0","id":8,"method":"logging/setLevel","params":{"level":"info"}}`, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"result":{}`) || strings.Contains(w.Body.String(), "error") {
		t.Fatal(w.Code, w.Body.String())
	}
	// no Content-Type: read as JSON like Python
	w := do(s.Handler, "POST", "/api/mcp", initBody, map[string]string{"Authorization": "Bearer " + tok})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"serverInfo"`) {
		t.Fatal("no content type", w.Code, w.Body.String())
	}
}

func TestMCPIssuerDownIs503(t *testing.T) {
	t.Setenv("MCPKIT_ISSUER", "https://127.0.0.1:1") // nothing listens: discovery fails locally
	dir := t.TempDir()
	t.Setenv("DATA_DIR", dir)
	t.Setenv("APP_AUTH", "none")
	cfg, err := core.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg, Options{MS: teams.Endpoints{Authority: "http://127.0.0.1:1", Authz: "http://127.0.0.1:1", Graph: "http://127.0.0.1:1", Edu: "http://127.0.0.1:1"}})
	if err != nil {
		t.Fatal(err)
	}
	w := mcpDo(s, "some.jwt.token", "POST", initBody, "")
	if w.Code != 503 || !strings.Contains(w.Body.String(), "login service") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := mcpDo(s, cfg.MCPToken, "POST", initBody, ""); w.Code != 200 {
		t.Fatal("legacy token", w.Code)
	}
}

func TestMCPGroupsWithoutNameRefused(t *testing.T) {
	for _, g := range []string{",", "", " , "} {
		t.Setenv("MCPKIT_GROUPS", g)
		t.Setenv("DATA_DIR", t.TempDir())
		t.Setenv("APP_AUTH", "none")
		cfg, err := core.LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := New(cfg, Options{MS: teams.Endpoints{}}); err == nil {
			t.Fatalf("MCPKIT_GROUPS=%q accepted", g)
		}
	}
}

func TestToolsListOrderAndAnnotations(t *testing.T) {
	s, cfg := newApp(t, "none")
	raw, _ := os.ReadFile("testdata/python-tools.json")
	var py struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(raw, &py)
	list := rpc(t, s, cfg.MCPToken, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	tools := list["result"].(map[string]any)["tools"].([]any)
	for i, x := range tools {
		m := x.(map[string]any)
		if m["name"] != py.Tools[i].Name {
			t.Fatalf("tool %d is %v, python %s", i, m["name"], py.Tools[i].Name)
		}
		ann := m["annotations"].(map[string]any)
		if _, ok := ann["destructiveHint"]; ok {
			t.Fatal(m["name"], ann)
		}
		if _, ok := ann["openWorldHint"]; ok {
			t.Fatal(m["name"], ann)
		}
		if _, ok := ann["readOnlyHint"].(bool); !ok {
			t.Fatal(m["name"], ann)
		}
	}
}

func TestMissingArgumentsPythonText(t *testing.T) {
	s, cfg := newApp(t, "none")
	for tool, want := range map[string]string{
		"set_reason":    "Bad arguments: set_reason_tool() missing 2 required positional arguments: 'date' and 'reason'",
		"send_mail":     "Bad arguments: send_mail() missing 3 required positional arguments: 'to', 'subject', and 'text'",
		"read_mail":     "Bad arguments: read_mail() missing 1 required positional argument: 'mail_id'",
		"moodle_choose": "Bad arguments: choose_tool() missing 2 required positional arguments: 'cmid' and 'option_ids'",
		"books_read":    "Bad arguments: read_tool() missing 1 required positional argument: 'book_id'",
	} {
		out := rpc(t, s, cfg.MCPToken, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"`+tool+`","arguments":{}}}`)
		text := out["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]
		if text != want {
			t.Errorf("%s: %v", tool, text)
		}
	}
}

func TestConfigRefusesUnknownAuthAndEmptyPassword(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DATA_DIR", dir)
	t.Setenv("APP_AUTH", "pasword")
	if _, err := core.LoadConfig(); err == nil {
		t.Fatal("unknown APP_AUTH accepted")
	}
	t.Setenv("APP_AUTH", "password")
	t.Setenv("APP_PASSWORD", "")
	if err := os.WriteFile(dir+"/app-password", []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := core.LoadConfig(); err == nil {
		t.Fatal("empty password accepted")
	}
}

func TestEmptyPasswordNeverLogsIn(t *testing.T) {
	s, cfg := newApp(t, "password")
	cfg.AppPassword = ""
	if w := do(s.Handler, "POST", "/api/auth/login", `{"password":""}`, nil); w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestHandoff(t *testing.T) {
	s, _ := newApp(t, "none")
	gate := map[string]string{"Cookie": "_oauth2_proxy=gatecookie"}
	with := func(extra map[string]string) map[string]string {
		h := map[string]string{}
		for k, v := range gate {
			h[k] = v
		}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}
	// the app's own Chrome tab: straight to the app
	w := do(s.Handler, "GET", "/api/app/handoff?state=abc", "", with(map[string]string{"Sec-Fetch-Site": "none"}))
	if w.Code != 302 || w.Header().Get("Location") != "com.galsever.school://auth?state=abc&c=gatecookie" {
		t.Fatal(w.Code, w.Header())
	}
	// from another site (or no fetch metadata): confirm page, no cookie in it
	for _, site := range []string{"cross-site", "same-site", ""} {
		w = do(s.Handler, "GET", "/api/app/handoff?state=a%22b", "", with(map[string]string{"Sec-Fetch-Site": site}))
		if w.Code != 200 || strings.Contains(w.Body.String(), "gatecookie") || w.Header().Get("Location") != "" || !strings.Contains(w.Body.String(), `value="a&quot;b"`) ||
			!strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Fatal(site, w.Code, w.Header(), w.Body.String())
		}
	}
	// the confirm page posts same-origin
	post := func(h map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/app/handoff", strings.NewReader("state=abc"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for k, v := range with(h) {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		s.Handler.ServeHTTP(rec, r)
		return rec
	}
	if w := post(map[string]string{"Sec-Fetch-Site": "same-origin"}); w.Code != 302 || !strings.Contains(w.Header().Get("Location"), "c=gatecookie") {
		t.Fatal(w.Code, w.Header())
	}
	if w := post(map[string]string{"Origin": "http://example.com"}); w.Code != 302 {
		t.Fatal("same origin by Origin", w.Code)
	}
	for _, h := range []map[string]string{{"Sec-Fetch-Site": "cross-site"}, {"Origin": "https://evil.example"}, {}} {
		if w := post(h); w.Code != 403 {
			t.Fatal(h, w.Code)
		}
	}
	if w := do(s.Handler, "GET", "/api/app/handoff?state=abc", "", map[string]string{"Sec-Fetch-Site": "none"}); w.Code != 400 {
		t.Fatal("no gate cookie", w.Code)
	}
}

func TestCanonicalAndMethods(t *testing.T) {
	s, _ := newApp(t, "none")
	w := do(s.Handler, "GET", "/a%2Fb?x=1", "", map[string]string{"X-Forwarded-Host": "teams.galsever.com"})
	if w.Code != 308 || w.Header().Get("Location") != "https://school.galsever.com/a%2Fb?x=1" {
		t.Fatal(w.Code, w.Header())
	}
	if w := do(s.Handler, "POST", "/chats", "{}", nil); w.Code != 405 || w.Body.String() != `{"detail":"Method Not Allowed"}` {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := do(s.Handler, "POST", "/api/teams", `{"a":1}`, nil); w.Code != 405 {
		t.Fatal(w.Code)
	}
}

func TestReadBodyRefusesForms(t *testing.T) {
	s, _ := newApp(t, "none")
	r := httptest.NewRequest("PUT", "/api/prefs/19:abc@thread.tacv2", strings.NewReader(`{"name":"x"}`))
	r.Header.Set("Content-Type", "text/plain")
	w := httptest.NewRecorder()
	s.Handler.ServeHTTP(w, r)
	if w.Code != 400 {
		t.Fatal(w.Code)
	}
}

func TestHealthcheckNeedsNoConfig(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	t.Setenv("PORT", port)
	t.Setenv("DATA_DIR", "/proc/no-such-dir/data") // LoadConfig would fail here
	t.Setenv("APP_AUTH", "bogus")
	old := os.Args
	os.Args = []string{"school", "healthcheck"}
	defer func() { os.Args = old }()
	if err := Main(); err != nil {
		t.Fatal(err)
	}
}

type closingArea struct{ closed bool }

func (c *closingArea) Routes(*http.ServeMux) {}
func (c *closingArea) Tools() []core.Tool    { return nil }
func (c *closingArea) Close() error          { c.closed = true; return nil }

func TestCloseClosesAreas(t *testing.T) {
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("APP_AUTH", "none")
	t.Setenv("MCPKIT_ISSUER", "")
	cfg, err := core.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	ca := &closingArea{}
	s, err := New(cfg, Options{MS: teams.Endpoints{}, Areas: func(core.Deps) ([]core.Area, error) { return []core.Area{ca}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	// a request still running after the shutdown timeout: the areas stay open
	release, started := make(chan struct{}), make(chan struct{})
	s.Mux.HandleFunc("GET /api/slow-test", func(w http.ResponseWriter, r *http.Request) { close(started); <-release })
	go do(s.Handler, "GET", "/api/slow-test", "", nil)
	<-started
	if s.CloseWhenIdle(50*time.Millisecond) || ca.closed {
		t.Fatal("closed under a running request")
	}
	close(release)
	if !s.CloseWhenIdle(5*time.Second) || !ca.closed {
		t.Fatal("area not closed")
	}
}
