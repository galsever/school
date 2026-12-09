package app

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/galsever/school/server-go/internal/core"
)

// App login (APP_AUTH=password): one password, a signed long-lived session cookie (same cookie as Python).
const (
	cookieName = "tm_session"
	maxAge     = 90 * 24 * 3600
)

type auth struct {
	cfg    *core.Config
	mu     sync.Mutex
	failed []time.Time
}

func (a *auth) sign(payload string) string {
	m := hmac.New(sha256.New, []byte(a.cfg.SessionSecret))
	m.Write([]byte(payload))
	return hex.EncodeToString(m.Sum(nil))
}

func (a *auth) authenticated(r *http.Request) bool {
	if a.cfg.AppAuth == "none" {
		return true
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	issued, sig, _ := strings.Cut(c.Value, ".")
	n, err := strconv.ParseInt(issued, 10, 64)
	if err != nil || issued == "" || strings.Trim(issued, "0123456789") != "" || !hmac.Equal([]byte(sig), []byte(a.sign(issued))) {
		return false
	}
	return time.Now().Unix()-n < maxAge
}

func (a *auth) guard(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.authenticated(r) {
			core.WriteJSON(w, 401, core.O{{K: "error", V: "login_required"}, {K: "detail", V: "Login required"}})
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (a *auth) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/auth/me", func(w http.ResponseWriter, r *http.Request) {
		core.WriteJSON(w, 200, map[string]bool{"authenticated": a.authenticated(r)})
	})
	// Android login: the app opens the Pocket ID gate in a Chrome tab with rd= this URL; behind the gate the
	// request carries the gate cookie, which goes back to the app through its own scheme.
	// The cookie only leaves on a navigation the browser or the app started itself (Sec-Fetch-Site none or
	// same-origin, e.g. the Chrome tab the app opens) or on a same-origin POST from the confirm page; a link or
	// redirect from another site (also the gate's own login redirect) gets the confirm page first.
	mux.HandleFunc("GET /api/app/handoff", func(w http.ResponseWriter, r *http.Request) {
		state, cookie, ok := handoffInput(w, r, r.URL.Query().Get("state"))
		if !ok {
			return
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site == "none" || site == "same-origin" {
			handoffRedirect(w, state, cookie)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' com.galsever.school:; frame-ancestors 'none'")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		_, _ = w.Write([]byte(`<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>School</title>` +
			`<form method="post" action="/api/app/handoff" style="display:flex;height:90vh;align-items:center;justify-content:center">` +
			`<input type="hidden" name="state" value="` + core.HTMLEscape(state) + `">` +
			`<button style="font:16px system-ui;padding:12px 24px">Weiter zur App</button></form>`))
	})
	mux.HandleFunc("POST /api/app/handoff", func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			core.WriteJSON(w, 403, core.O{{K: "error", V: "forbidden"}, {K: "detail", V: "cross-site request"}})
			return
		}
		_ = r.ParseForm()
		state, cookie, ok := handoffInput(w, r, r.PostForm.Get("state"))
		if !ok {
			return
		}
		handoffRedirect(w, state, cookie)
	})
	mux.Handle("POST /api/auth/login", core.H(func(w http.ResponseWriter, r *http.Request) error {
		p, err := core.ReadBody(r)
		if err != nil {
			return err
		}
		now := time.Now()
		a.mu.Lock()
		kept := a.failed[:0]
		for _, t := range a.failed {
			if now.Sub(t) < 600*time.Second {
				kept = append(kept, t)
			}
		}
		a.failed = kept
		many := len(a.failed) >= 10
		a.mu.Unlock()
		if many {
			return core.Errf(429, "too_many_attempts", "Try again later")
		}
		if a.cfg.AppPassword == "" || !hmac.Equal([]byte(core.Args(p).Str("password")), []byte(a.cfg.AppPassword)) {
			a.mu.Lock()
			a.failed = append(a.failed, now)
			a.mu.Unlock()
			time.Sleep(time.Second)
			return core.Errf(401, "bad_password", "Wrong password")
		}
		issued := strconv.FormatInt(now.Unix(), 10)
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: issued + "." + a.sign(issued), MaxAge: maxAge, Expires: now.Add(maxAge * time.Second),
			HttpOnly: true, Secure: a.cfg.SecureCookies, SameSite: http.SameSiteStrictMode, Path: "/"})
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	mux.HandleFunc("POST /api/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, Expires: time.Unix(0, 0)})
		w.WriteHeader(http.StatusNoContent)
	})
}

func handoffInput(w http.ResponseWriter, r *http.Request, state string) (string, string, bool) {
	c, err := r.Cookie("_oauth2_proxy")
	if err != nil || c.Value == "" || state == "" || len([]rune(state)) > 64 {
		core.WriteJSON(w, 400, core.O{{K: "error", V: "error"}, {K: "detail", V: "no gate session"}})
		return "", "", false
	}
	return state, c.Value, true
}

func handoffRedirect(w http.ResponseWriter, state, cookie string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", "com.galsever.school://auth?state="+url.QueryEscape(state)+"&c="+url.QueryEscape(cookie))
	w.WriteHeader(http.StatusFound)
}

// sameOrigin: the browser says the request comes from this site (Sec-Fetch-Site, else Origin against the host).
func sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		return site == "same-origin"
	}
	o := r.Header.Get("Origin")
	return o != "" && o == core.RequestOrigin(r)
}
