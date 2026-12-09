package teams

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

// Microsoft sign-in: device code flow with the Teams public client, one refresh token for everything.
// The refresh token (DATA_DIR/tokens.json) is exchanged per resource:
// spaces -> authsvc -> skype token for the chat service; graph -> Graph and the Assignments backend.
const (
	ClientID = "1fec8e78-bce4-4aaf-ab1b-5451cc387264" // Microsoft Teams public client
	Spaces   = "https://api.spaces.skype.com/.default"
	Graph    = "https://graph.microsoft.com/.default"
)

// Endpoints can be pointed at fakes in tests.
type Endpoints struct {
	Authority string // https://login.microsoftonline.com/organizations/oauth2/v2.0
	Authz     string // https://teams.microsoft.com/api/authsvc/v1.0/authz
	Graph     string // https://graph.microsoft.com/v1.0
	Edu       string // https://assignments.onenote.com/api/v1.0/edu
}

var Live = Endpoints{
	Authority: "https://login.microsoftonline.com/organizations/oauth2/v2.0",
	Authz:     "https://teams.microsoft.com/api/authsvc/v1.0/authz",
	Graph:     "https://graph.microsoft.com/v1.0",
	Edu:       "https://assignments.onenote.com/api/v1.0/edu",
}

// notConnected: sign in at /connect first (409 ms_not_connected).
type notConnected struct{}

func (notConnected) Error() string { return "Sign in to Microsoft first" }
func (notConnected) HTTPStatus() (int, string, string) {
	return 409, "ms_not_connected", "Sign in to Microsoft first"
}
func (notConnected) ToolText() string { return "Sign in to Microsoft first" }

type access struct {
	token string
	exp   time.Time
}

// Session holds the refresh token, access tokens per scope and the skype token.
type Session struct {
	HTTP *http.Client
	EP   Endpoints
	file string
	log  *slog.Logger

	mu      sync.Mutex // guards the fields below
	refresh string
	access  map[string]access
	skype   *skypeTok
	device  map[string]any // running device login, for the UI
	account int            // bumped on logout and on a new device login: a running refresh must not save into another account

	tokMu sync.Mutex // one token refresh at a time
}

type skypeTok struct {
	token, base string
	exp         time.Time
}

func NewSession(file string, ep Endpoints, log *slog.Logger) *Session {
	s := &Session{HTTP: &http.Client{Timeout: 30 * time.Second}, EP: ep, file: file, log: log, access: map[string]access{}}
	if b, err := os.ReadFile(file); err == nil {
		var d struct {
			RefreshToken string `json:"refresh_token"`
		}
		if json.Unmarshal(b, &d) == nil {
			s.refresh = d.RefreshToken
		}
	}
	return s
}

func (s *Session) Connected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refresh != ""
}

// Device is the running device login state (nil when none).
func (s *Session) Device() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.device == nil {
		return nil
	}
	out := map[string]any{}
	for k, v := range s.device {
		out[k] = v
	}
	return out
}

func (s *Session) save(refresh string) {
	s.refresh = refresh
	b, _ := json.Marshal(map[string]string{"refresh_token": refresh})
	if err := core.WritePrivate(s.file, b); err != nil {
		s.log.Warn("save tokens", "err", err)
	}
}

func (s *Session) Logout() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logoutLocked()
}

// logoutLocked is Logout with s.mu held.
func (s *Session) logoutLocked() {
	s.refresh = ""
	s.access = map[string]access{}
	s.skype = nil
	s.account++
	_ = os.Remove(s.file)
}

func (s *Session) postForm(ctx context.Context, u string, form url.Values) (map[string]any, int, error) {
	req, _ := http.NewRequestWithContext(ctx, "POST", u, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := s.HTTP.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close()
	var body map[string]any
	dec := json.NewDecoder(io.LimitReader(res.Body, 1<<20))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil {
		return nil, res.StatusCode, fmt.Errorf("token endpoint: HTTP %d", res.StatusCode)
	}
	return body, res.StatusCode, nil
}

func num(v any) float64 {
	switch x := v.(type) {
	case json.Number:
		f, _ := x.Float64()
		return f
	case float64:
		return x
	case string:
		var f float64
		fmt.Sscan(x, &f)
		return f
	}
	return 0
}

// StartDeviceLogin asks for a device code and polls in the background.
func (s *Session) StartDeviceLogin(ctx context.Context) (map[string]any, error) {
	d, status, err := s.postForm(ctx, s.EP.Authority+"/devicecode", url.Values{
		"client_id": {ClientID}, "scope": {Spaces + " offline_access openid profile"},
	})
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, &Upstream{Status: status, Detail: "device code request failed"}
	}
	interval := num(d["interval"])
	if interval == 0 {
		interval = 5
	}
	expires := float64(time.Now().UnixNano())/1e9 + num(d["expires_in"])
	state := map[string]any{
		"state":     "pending",
		"userCode":  d["user_code"],
		"url":       d["verification_uri"],
		"expiresAt": expires,
	}
	s.mu.Lock()
	s.device = state
	s.mu.Unlock()
	code, _ := d["device_code"].(string)
	core.Go("device login", s.log, func() { s.pollDevice(code, time.Duration(interval)*time.Second, state, expires) })
	return s.Device(), nil
}

func (s *Session) setState(state map[string]any, v string) {
	s.mu.Lock()
	state["state"] = v
	s.mu.Unlock()
}

func (s *Session) pollDevice(code string, interval time.Duration, state map[string]any, expires float64) {
	for float64(time.Now().UnixNano())/1e9 < expires {
		s.mu.Lock()
		current := s.device
		s.mu.Unlock()
		if fmt.Sprintf("%p", current) != fmt.Sprintf("%p", state) {
			return
		}
		time.Sleep(interval)
		body, _, err := s.postForm(context.Background(), s.EP.Authority+"/token", url.Values{
			"client_id": {ClientID}, "grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {code},
		})
		if err != nil {
			s.log.Warn("device login poll", "err", err)
			continue
		}
		if rt, _ := body["refresh_token"].(string); rt != "" {
			s.mu.Lock()
			s.access = map[string]access{}
			s.skype = nil
			s.account++
			s.save(rt)
			state["state"] = "done"
			s.mu.Unlock()
			return
		}
		switch body["error"] {
		case "slow_down":
			interval += 5 * time.Second
		case "authorization_pending":
		default:
			s.log.Warn("device login failed", "error", body["error"])
			s.setState(state, "failed")
			return
		}
	}
	s.mu.Lock()
	if state["state"] == "pending" {
		state["state"] = "expired"
	}
	s.mu.Unlock()
}

// Token is an access token for scope, refreshed with the stored refresh token.
func (s *Session) Token(ctx context.Context, scope string) (string, error) {
	if t, ok := s.cached(scope); ok {
		return t, nil
	}
	s.tokMu.Lock()
	defer s.tokMu.Unlock()
	if t, ok := s.cached(scope); ok {
		return t, nil
	}
	s.mu.Lock()
	refresh, account := s.refresh, s.account
	s.mu.Unlock()
	if refresh == "" {
		return "", notConnected{}
	}
	// a cancelled request must not drop a rotated refresh token: finish the refresh on its own
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	body, _, err := s.postForm(ctx, s.EP.Authority+"/token", url.Values{
		"client_id": {ClientID}, "grant_type": {"refresh_token"}, "refresh_token": {refresh}, "scope": {scope},
	})
	if err != nil {
		return "", err
	}
	at, _ := body["access_token"].(string)
	if at == "" {
		s.log.Warn("token refresh failed", "error", body["error"], "codes", body["error_codes"])
		if e := body["error"]; e == "invalid_grant" || e == "interaction_required" {
			s.mu.Lock()
			if s.account == account && s.refresh == refresh { // not when a new login came in meanwhile
				s.logoutLocked() // in the same lock section: no login can slip in between check and logout
			}
			s.mu.Unlock()
			return "", notConnected{}
		}
		msg, _ := body["error_description"].(string)
		if msg == "" {
			msg = "token refresh failed"
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return "", errors.New(msg)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.account != account || s.refresh != refresh {
		// logout or a new login while refreshing: the old account's tokens are not stored
		return "", notConnected{}
	}
	if rt, _ := body["refresh_token"].(string); rt != "" && rt != s.refresh {
		s.save(rt)
	}
	exp := num(body["expires_in"])
	if exp == 0 {
		exp = 3600
	}
	s.access[scope] = access{at, time.Now().Add(time.Duration(exp) * time.Second)}
	return at, nil
}

func (s *Session) cached(scope string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.access[scope]; ok && a.exp.After(time.Now().Add(120*time.Second)) {
		return a.token, true
	}
	return "", false
}

// Skype is the skype token and the regional chat service base URL.
func (s *Session) Skype(ctx context.Context) (string, string, error) {
	s.mu.Lock()
	if k := s.skype; k != nil && k.exp.After(time.Now().Add(300*time.Second)) {
		s.mu.Unlock()
		return k.token, k.base, nil
	}
	account := s.account
	s.mu.Unlock()
	bearer, err := s.Token(ctx, Spaces)
	if err != nil {
		return "", "", err
	}
	req, _ := http.NewRequestWithContext(ctx, "POST", s.EP.Authz, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	res, err := s.HTTP.Do(req)
	if err != nil {
		return "", "", err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		return "", "", fmt.Errorf("authz: HTTP %d", res.StatusCode)
	}
	var a struct {
		Tokens struct {
			SkypeToken string `json:"skypeToken"`
			ExpiresIn  any    `json:"expiresIn"`
		} `json:"tokens"`
		RegionGtms struct {
			ChatService string `json:"chatService"`
		} `json:"regionGtms"`
	}
	if err := json.NewDecoder(res.Body).Decode(&a); err != nil {
		return "", "", fmt.Errorf("authz: %w", err)
	}
	exp := num(a.Tokens.ExpiresIn)
	if exp == 0 {
		exp = 3600
	}
	s.mu.Lock()
	if s.account != account {
		s.mu.Unlock()
		return "", "", notConnected{}
	}
	s.skype = &skypeTok{a.Tokens.SkypeToken, a.RegionGtms.ChatService, time.Now().Add(time.Duration(exp) * time.Second)}
	s.mu.Unlock()
	return a.Tokens.SkypeToken, a.RegionGtms.ChatService, nil
}
