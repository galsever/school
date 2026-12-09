package teams

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

func TestSameBase(t *testing.T) {
	base := "https://emea.ng.msg.teams.microsoft.com"
	for u, want := range map[string]bool{
		base + "/v1/users/ME/conversations/19:a/messages?startTime=1": true,
		base: true,
		"https://emea.ng.msg.teams.microsoft.com.evil.tld/v1": false,
		"https://emea.ng.msg.teams.microsoft.com@evil.tld/v1": false,
		"https://x@emea.ng.msg.teams.microsoft.com/v1":        false,
		"http://emea.ng.msg.teams.microsoft.com/v1":           false,
		"https://emea.ng.msg.teams.microsoft.com:8443/v1":     false,
		base + "/v1/../../x":                                  false,
	} {
		if sameBase(u, base) != want {
			t.Error(u, !want)
		}
	}
	if !sameBase("https://h/api/chat/v1", "https://h/api/chat") || sameBase("https://h/api/chatx", "https://h/api/chat") {
		t.Fatal("path prefix")
	}
}

func TestForeignCursorGetsNoToken(t *testing.T) {
	var hits atomic.Int32
	c, _ := newClient(t, func(m, p string, _ map[string]any) (int, any) { hits.Add(1); return 200, map[string]any{} })
	c.S.mu.Lock()
	c.S.skype = &skypeTok{"sk", "https://chat.invalid", timeFar}
	c.S.mu.Unlock()
	c.me = &Me{ID: "me"}
	for _, cur := range []string{"https://chat.invalid.evil.invalid/x", "https://chat.invalid@evil.invalid/x", "https://evil.invalid/x"} {
		_, err := c.Messages(context.Background(), "19:a", cur)
		var up *Upstream
		if !errors.As(err, &up) || up.Status != 400 || up.Detail != "foreign url" {
			t.Fatal(cur, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatal("request sent")
	}
}

func TestBadURLIs400(t *testing.T) {
	_, err := newReq(context.Background(), "GET", "https://h/x\x7fy\n", nil)
	var up *Upstream
	if !errors.As(err, &up) || up.Status != 400 {
		t.Fatal(err)
	}
	c, _ := newClient(t, func(m, p string, _ map[string]any) (int, any) { return 200, map[string]any{} })
	c.S.mu.Lock()
	c.S.skype = &skypeTok{"sk", "https://chat.invalid", timeFar}
	c.S.mu.Unlock()
	if _, err := c.Messages(context.Background(), "19:a", "https://chat.invalid/v1/x\n"); !errors.As(err, &up) || up.Status != 400 {
		t.Fatal(err)
	}
}

// tokenServer answers refresh requests with a rotated token after release is closed.
func tokenSession(t *testing.T, release chan struct{}, started chan struct{}) *Session {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if started != nil {
			started <- struct{}{}
		}
		if release != nil {
			<-release
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "refresh_token": "rt2", "expires_in": 3600})
	}))
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(file, []byte(`{"refresh_token": "rt1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return NewSession(file, Endpoints{Authority: srv.URL}, slog.Default())
}

func TestRefreshDuringLogoutSavesNothing(t *testing.T) {
	release, started := make(chan struct{}), make(chan struct{}, 1)
	s := tokenSession(t, release, started)
	done := make(chan error, 1)
	go func() { _, err := s.Token(context.Background(), Spaces); done <- err }()
	<-started
	s.Logout()
	close(release)
	err := <-done
	if _, ok := err.(notConnected); !ok {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.file); !os.IsNotExist(err) {
		t.Fatal("old account's rotated token was saved")
	}
	if s.Connected() || len(s.access) != 0 {
		t.Fatal("old account cached")
	}
}

func TestRefreshDuringNewLoginKeepsNewAccount(t *testing.T) {
	release, started := make(chan struct{}), make(chan struct{}, 1)
	s := tokenSession(t, release, started)
	done := make(chan error, 1)
	go func() { _, err := s.Token(context.Background(), Spaces); done <- err }()
	<-started
	s.mu.Lock() // what pollDevice does on a new login
	s.access = map[string]access{}
	s.skype = nil
	s.account++
	s.save("new")
	s.mu.Unlock()
	close(release)
	<-done
	b, _ := os.ReadFile(s.file)
	if string(b) != `{"refresh_token":"new"}` {
		t.Fatal(string(b))
	}
}

func TestCancelledRequestStillSavesRotatedToken(t *testing.T) {
	release, started := make(chan struct{}), make(chan struct{}, 1)
	s := tokenSession(t, release, started)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := s.Token(ctx, Spaces); done <- err }()
	<-started
	cancel()
	time.Sleep(20 * time.Millisecond)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(s.file)
	st, _ := os.Stat(s.file)
	if string(b) != `{"refresh_token":"rt2"}` || st.Mode().Perm() != 0o600 {
		t.Fatal(string(b), st.Mode())
	}
}

func TestMailListEncodesSpaces(t *testing.T) {
	c, f := newClient(t, func(m, p string, _ map[string]any) (int, any) {
		if strings.Contains(p, " ") {
			return 400, map[string]any{"error": map[string]any{"message": "raw space"}}
		}
		return 200, map[string]any{"value": []any{}}
	})
	for _, unread := range []bool{false, true} {
		if _, err := c.ListMail(context.Background(), "inbox", "", unread, ""); err != nil {
			t.Fatal(err)
		}
	}
	calls := f.list()
	if !strings.Contains(calls[0].Path, "$orderby=receivedDateTime%20desc") || !strings.Contains(calls[1].Path, "$filter=isRead%20eq%20false") {
		t.Fatal(calls)
	}
	// a raw space anywhere is encoded too
	r, err := newReq(context.Background(), "GET", "https://h/x?$orderby=a desc", nil)
	if err != nil || r.URL.RawQuery != "$orderby=a%20desc" {
		t.Fatal(r.URL, err)
	}
}

func TestFullMailAlwaysHasCcAndFiles(t *testing.T) {
	c, _ := newClient(t, func(m, p string, _ map[string]any) (int, any) {
		return 200, map[string]any{"id": "m1", "subject": "s", "isRead": true, "body": map[string]any{"contentType": "html", "content": "<p>x</p>"}}
	})
	m, err := c.GetMail(context.Background(), "m1", false)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	if !strings.Contains(string(b), `"cc":[]`) || !strings.Contains(string(b), `"files":[]`) {
		t.Fatal(string(b))
	}
	s, _ := json.Marshal(summary(M{"id": "x"}))
	if strings.Contains(string(s), "cc") || strings.Contains(string(s), "files") || strings.Contains(string(s), "html") {
		t.Fatal(string(s))
	}
}

func TestAssignmentDetailAlwaysHasResourcesAndFloatPoints(t *testing.T) {
	c, _ := newClient(t, func(m, p string, _ map[string]any) (int, any) {
		switch {
		case strings.HasPrefix(p, "/edu/classes/c1/assignments/a1?"):
			return 200, json.RawMessage(`{"id": "a1", "classId": "c1", "displayName": "T", "grading": {"maxPoints": 10.0}}`)
		case strings.HasPrefix(p, "/edu/"):
			return 200, map[string]any{"value": []any{}}
		}
		return 200, map[string]any{"value": []any{}}
	})
	a, err := c.Assignment(context.Background(), "c1", "a1")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(a)
	if !strings.Contains(string(b), `"resources":[]`) || !strings.Contains(string(b), `"instructions":""`) || !strings.Contains(string(b), `"points":10.0`) {
		t.Fatal(string(b))
	}
	if pyStr(a.Points) != "10.0" {
		t.Fatal(pyStr(a.Points))
	}
	l, _ := json.Marshal(assignment(M{"id": "x"}, nil))
	if strings.Contains(string(l), "resources") {
		t.Fatal(string(l))
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMediaSandboxed(t *testing.T) {
	c, _ := newClient(t, func(m, p string, _ map[string]any) (int, any) { return 200, map[string]any{} })
	c.S.mu.Lock()
	c.S.skype = &skypeTok{"sk", "https://chat.invalid", timeFar}
	c.S.mu.Unlock()
	c.S.HTTP = &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "image/svg+xml")
		rec.WriteString(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
		return rec.Result(), nil
	})}
	a := &Area{C: c, d: core.Deps{Guard: func(h http.Handler) http.Handler { return h }}}
	mux := http.NewServeMux()
	a.Routes(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/media?url="+url.QueryEscape("https://eu-api.asm.skype.com/v1/objects/x/views/imgo"), nil))
	if w.Code != 200 || w.Header().Get("Content-Security-Policy") != MediaCSP || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal(w.Code, w.Header(), w.Body.String())
	}
}

func TestWriteToolsNeedStrings(t *testing.T) {
	c, f := newClient(t, func(m, p string, _ map[string]any) (int, any) { return 200, map[string]any{} })
	a := &Area{C: c, d: core.Deps{Uploads: &core.Uploads{Dir: t.TempDir()}}}
	tools := map[string]core.Tool{}
	for _, tl := range a.Tools() {
		tools[tl.Name] = tl
	}
	for name, args := range map[string]core.Args{
		"send_message":           {"chat_id": "19:a", "text": nil},
		"send_mail":              {"to": "a@b.at", "subject": json.Number("1"), "text": "x"},
		"reply_mail":             {"mail_id": "AAMk", "text": []any{"x"}},
		"turn_in":                {"class_id": nil, "assignment_id": "a"},
		"undo_turn_in":           {"class_id": "c", "assignment_id": json.Number("5")},
		"remove_assignment_file": {"class_id": "c", "assignment_id": "a", "resource_id": nil},
		"add_assignment_file":    {"class_id": "c", "assignment_id": "a", "upload_id": json.Number("1")},
	} {
		_, err := tools[name].Handler(context.Background(), args)
		var bad *core.BadArgs
		if !errors.As(err, &bad) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := len(f.list()); n != 0 {
		t.Fatal("requests sent:", f.list())
	}
}

// invalid_grant logs the account out, with the same-account check and the logout in one lock section; a new
// login that came in during the refresh stays.
func TestInvalidGrantLogsOutOnlyTheSameAccount(t *testing.T) {
	for _, newLogin := range []bool{false, true} {
		started, release := make(chan struct{}, 1), make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started <- struct{}{}
			<-release
			w.WriteHeader(400)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
		}))
		file := filepath.Join(t.TempDir(), "tokens.json")
		_ = os.WriteFile(file, []byte(`{"refresh_token": "rt1"}`), 0o600)
		s := NewSession(file, Endpoints{Authority: srv.URL}, slog.Default())
		done := make(chan error, 1)
		go func() { _, err := s.Token(context.Background(), Spaces); done <- err }()
		<-started
		if newLogin {
			s.mu.Lock()
			s.account++
			s.save("new")
			s.mu.Unlock()
		}
		close(release)
		if _, ok := (<-done).(notConnected); !ok {
			t.Fatal("not notConnected")
		}
		b, _ := os.ReadFile(file)
		if newLogin && (!s.Connected() || string(b) != `{"refresh_token":"new"}`) {
			t.Fatal("new login dropped", string(b))
		}
		if !newLogin && (s.Connected() || len(b) != 0) {
			t.Fatal("still connected", string(b))
		}
		srv.Close()
	}
}
