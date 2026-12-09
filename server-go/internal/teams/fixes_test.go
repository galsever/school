package teams

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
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
