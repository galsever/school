package app

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/galsever/school/server-go/internal/core"
	"github.com/galsever/school/server-go/internal/teams"
)

// newApp is the app on an empty DATA_DIR, Microsoft pointed at nothing (no test calls a real account).
func newApp(t *testing.T, auth string) (*Server, *core.Config) {
	t.Helper()
	dir := t.TempDir()
	web := filepath.Join(dir, "web")
	_ = os.MkdirAll(filepath.Join(web, "assets"), 0o755)
	_ = os.WriteFile(filepath.Join(web, "index.html"), []byte("<html>app</html>"), 0o644)
	_ = os.WriteFile(filepath.Join(web, "assets", "a.js"), []byte("x"), 0o644)
	t.Setenv("DATA_DIR", filepath.Join(dir, "data"))
	t.Setenv("WEB_DIR", web)
	t.Setenv("APP_AUTH", auth)
	t.Setenv("CANONICAL_HOST", "school.galsever.com")
	t.Setenv("MCPKIT_ISSUER", "")
	cfg, err := core.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(cfg, Options{MS: teams.Endpoints{Authority: "http://127.0.0.1:1", Authz: "http://127.0.0.1:1", Graph: "http://127.0.0.1:1", Edu: "http://127.0.0.1:1"}})
	if err != nil {
		t.Fatal(err)
	}
	return s, cfg
}

func do(h http.Handler, method, path string, body string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func rpc(t *testing.T, s *Server, token string, body string) map[string]any {
	t.Helper()
	w := do(s.Handler, "POST", "/api/mcp", body, map[string]string{
		"Authorization": "Bearer " + token, "Content-Type": "application/json", "Accept": "application/json, text/event-stream",
	})
	if w.Code != 200 {
		t.Fatalf("mcp %d: %s", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%v: %s", err, w.Body.String())
	}
	return out
}

func TestHealthAuthAndPages(t *testing.T) {
	s, _ := newApp(t, "none")
	h := s.Handler
	if w := do(h, "GET", "/healthz", "", nil); w.Body.String() != `{"ok":true}` {
		t.Fatal(w.Body.String())
	}
	if w := do(h, "GET", "/api/auth/me", "", nil); !strings.Contains(w.Body.String(), `"authenticated":true`) {
		t.Fatal(w.Body.String())
	}
	if w := do(h, "GET", "/api/ms/status", "", nil); w.Body.String() != `{"connected":false,"device":null}` {
		t.Fatal(w.Body.String())
	}
	if w := do(h, "GET", "/api/nothing", "", nil); w.Code != 404 || !strings.Contains(w.Body.String(), "not_found") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := do(h, "GET", "/some/page", "", nil); w.Code != 200 || w.Body.String() != "<html>app</html>" || w.Header().Get("Cache-Control") != "no-cache" {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := do(h, "GET", "/assets/a.js", "", nil); w.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatal(w.Header())
	}
	if w := do(h, "GET", "/x", "", map[string]string{"X-Forwarded-Host": "teams.galsever.com"}); w.Code != 308 || w.Header().Get("Location") != "https://school.galsever.com/x" {
		t.Fatal(w.Code, w.Header())
	}
	if w := do(h, "GET", "/api/auth/me", "", map[string]string{"X-Forwarded-Host": "teams.galsever.com"}); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := do(h, "GET", "/api/media?url=https://evil.example/x", "", nil); w.Code != 400 || !strings.Contains(w.Body.String(), "bad_url") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := do(h, "GET", "/api/media", "", nil); w.Code != 400 || !strings.Contains(w.Body.String(), "url: Field required") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := do(h, "GET", "/api/drives/bad%20id/items/x/children", "", nil); w.Code != 400 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := do(h, "GET", "/api/chats", "", nil); w.Code != 409 || !strings.Contains(w.Body.String(), "ms_not_connected") {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestPasswordLogin(t *testing.T) {
	s, cfg := newApp(t, "password")
	h := s.Handler
	if w := do(h, "GET", "/api/teams", "", nil); w.Code != 401 || !strings.Contains(w.Body.String(), "login_required") {
		t.Fatal(w.Code, w.Body.String())
	}
	w := do(h, "POST", "/api/auth/login", `{"password":"`+cfg.AppPassword+`"}`, nil)
	if w.Code != 204 {
		t.Fatal(w.Code, w.Body.String())
	}
	cookie := w.Result().Cookies()[0]
	r := httptest.NewRequest("GET", "/api/auth/me", nil)
	r.AddCookie(cookie)
	w2 := httptest.NewRecorder()
	h.ServeHTTP(w2, r)
	if !strings.Contains(w2.Body.String(), `"authenticated":true`) {
		t.Fatal(w2.Body.String())
	}
}

func TestPrefsWriteLikePython(t *testing.T) {
	s, cfg := newApp(t, "none")
	if w := do(s.Handler, "PUT", "/api/prefs/19:abc@thread.tacv2", `{"name":" Mathe ","hidden":true}`, nil); w.Code != 204 {
		t.Fatal(w.Code, w.Body.String())
	}
	b, _ := os.ReadFile(cfg.Path("prefs.json"))
	if string(b) != "{\n \"names\": {\n  \"19:abc@thread.tacv2\": \"Mathe\"\n },\n \"hidden\": [\n  \"19:abc@thread.tacv2\"\n ]\n}" {
		t.Fatal(string(b))
	}
	if w := do(s.Handler, "PUT", "/api/prefs/x", `{}`, nil); w.Code != 400 {
		t.Fatal(w.Code)
	}
}

func TestMCPNeedsToken(t *testing.T) {
	s, _ := newApp(t, "none")
	w := do(s.Handler, "POST", "/api/mcp", `{}`, nil)
	if w.Code != 401 || !strings.Contains(w.Header().Get("WWW-Authenticate"), "resource_metadata") {
		t.Fatal(w.Code, w.Header())
	}
	if w := do(s.Handler, "GET", "/.well-known/oauth-protected-resource/api/mcp", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "https://school.galsever.com/api/mcp") {
		t.Fatal(w.Code, w.Body.String())
	}
}

// TestToolsMatchPython compares tools/list and the instructions with the Python server's dump
// (testdata/python-tools.json, from school.mcp._tool_list() on an empty DATA_DIR).
func TestToolsMatchPython(t *testing.T) {
	s, cfg := newApp(t, "none")
	raw, err := os.ReadFile("testdata/python-tools.json")
	if err != nil {
		t.Fatal(err)
	}
	var py struct {
		Tools []struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			InputSchema map[string]any `json:"inputSchema"`
			Annotations struct {
				ReadOnly bool `json:"readOnlyHint"`
			} `json:"annotations"`
		} `json:"tools"`
		Instructions string `json:"instructions"`
		ServerInfo   struct {
			Name, Version string
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(raw, &py); err != nil {
		t.Fatal(err)
	}
	init := rpc(t, s, cfg.MCPToken, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	res := init["result"].(map[string]any)
	if res["instructions"] != py.Instructions {
		t.Errorf("instructions differ:\n go %q\n py %q", res["instructions"], py.Instructions)
	}
	info := res["serverInfo"].(map[string]any)
	if info["name"] != py.ServerInfo.Name || info["version"] != py.ServerInfo.Version {
		t.Errorf("serverInfo %v", info)
	}
	list := rpc(t, s, cfg.MCPToken, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	goTools := map[string]map[string]any{}
	for _, x := range list["result"].(map[string]any)["tools"].([]any) {
		m := x.(map[string]any)
		goTools[m["name"].(string)] = m
	}
	if len(goTools) != len(py.Tools) {
		t.Errorf("go has %d tools, python %d", len(goTools), len(py.Tools))
	}
	for _, p := range py.Tools {
		g, ok := goTools[p.Name]
		if !ok {
			t.Errorf("missing tool %s", p.Name)
			continue
		}
		if g["description"] != p.Description {
			t.Errorf("%s description:\n go %q\n py %q", p.Name, g["description"], p.Description)
		}
		if !reflect.DeepEqual(g["inputSchema"], p.InputSchema) {
			gb, _ := json.Marshal(g["inputSchema"])
			pb, _ := json.Marshal(p.InputSchema)
			t.Errorf("%s schema:\n go %s\n py %s", p.Name, gb, pb)
		}
		ro, _ := g["annotations"].(map[string]any)["readOnlyHint"].(bool)
		if ro != p.Annotations.ReadOnly {
			t.Errorf("%s readOnlyHint go %v py %v", p.Name, ro, p.Annotations.ReadOnly)
		}
	}
	// order of the Python TOOLS dict (go-sdk lists them sorted, the order kept here is the registration order)
	for i, p := range py.Tools {
		if i < len(s.Tools) && s.Tools[i].Name != p.Name {
			t.Errorf("tool %d is %s, python has %s", i, s.Tools[i].Name, p.Name)
			break
		}
	}
}

func TestToolErrorsAreResults(t *testing.T) {
	s, cfg := newApp(t, "none")
	out := rpc(t, s, cfg.MCPToken, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_chats","arguments":{}}}`)
	res := out["result"].(map[string]any)
	if res["isError"] != true || !strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), "Sign in to Microsoft first") {
		b, _ := json.Marshal(out)
		t.Fatal(string(b))
	}
	_ = io.Discard
	_ = bytes.MinRead
}

// TestRoutesMatchPython: every FastAPI route (testdata/python-routes.json) has a Go route, not the website fallback.
func TestRoutesMatchPython(t *testing.T) {
	s, _ := newApp(t, "none")
	raw, err := os.ReadFile("testdata/python-routes.json")
	if err != nil {
		t.Fatal(err)
	}
	var routes [][2]string
	if err := json.Unmarshal(raw, &routes); err != nil {
		t.Fatal(err)
	}
	for _, r := range routes {
		path := r[1]
		for _, seg := range []string{"{conv}", "{item_id}", "{team_id}", "{channel_id}", "{drive}", "{item}", "{class_id}", "{aid}", "{rid}", "{mid}", "{day}", "{name}", "{uid}", "{book_id}", "{id}", "{file_id}"} {
			path = strings.ReplaceAll(path, seg, "x1234567890")
		}
		path = strings.NewReplacer("{course_id}", "1", "{cmid}", "1", "{n}", "1", "{n}.svg", "1.svg").Replace(path)
		if strings.Contains(path, "{") {
			t.Errorf("unknown path parameter in %s", r[1])
			continue
		}
		req := httptest.NewRequest(r[0], path, nil)
		_, pattern := s.Mux.Handler(req)
		if pattern == "" || pattern == "/" {
			t.Errorf("no Go route for %s %s", r[0], r[1])
		}
	}
}
