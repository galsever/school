// Package core holds what every area of the school hub shares: config, errors, JSON helpers, the MCP tool
// description, signed links and the upload store. Area packages (teams, mail, absences, moodle, books) depend on
// core only, never on each other.
package core

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Config is read once from the environment, like server/school/config.py.
type Config struct {
	DataDir       string
	WebDir        string
	SecureCookies bool
	CanonicalHost string
	AppAuth       string // "none" or "password"
	SessionSecret string
	AppPassword   string
	MCPToken      string // DATA_DIR/mcp-token: legacy MCP bearer and the key of the signed links
}

// LoadConfig reads the environment and creates the secrets in DATA_DIR on first start.
func LoadConfig() (*Config, error) {
	c := &Config{
		DataDir:       env("DATA_DIR", "/data"),
		WebDir:        env("WEB_DIR", "/app/web"),
		SecureCookies: env("SECURE_COOKIES", "1") == "1",
		CanonicalHost: os.Getenv("CANONICAL_HOST"),
		AppAuth:       env("APP_AUTH", "password"),
	}
	if c.AppAuth != "none" && c.AppAuth != "password" {
		return nil, fmt.Errorf("APP_AUTH must be none or password, not %q", c.AppAuth)
	}
	if err := os.MkdirAll(c.DataDir, 0o755); err != nil {
		return nil, err
	}
	var err error
	if c.SessionSecret, err = c.SecretFile("session-secret", func() string { return randHex(32) }); err != nil {
		return nil, err
	}
	c.AppPassword = os.Getenv("APP_PASSWORD")
	if c.AppPassword == "" && c.AppAuth == "password" {
		if c.AppPassword, err = c.SecretFile("app-password", func() string { return RandToken(18) }); err != nil {
			return nil, err
		}
		if c.AppPassword == "" {
			return nil, fmt.Errorf("APP_AUTH=password with an empty password (%s)", c.Path("app-password"))
		}
	}
	if c.MCPToken, err = c.SecretFile("mcp-token", func() string { return RandToken(36) }); err != nil {
		return nil, err
	}
	return c, nil
}

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return def
}

// Path is a file in DATA_DIR.
func (c *Config) Path(name ...string) string {
	return filepath.Join(append([]string{c.DataDir}, name...)...)
}

// SecretFile reads DATA_DIR/name, creating it (0600) with factory() when missing.
func (c *Config) SecretFile(name string, factory func() string) (string, error) {
	p := c.Path(name)
	if _, err := os.Stat(p); os.IsNotExist(err) {
		if err := os.WriteFile(p, []byte(factory()), 0o600); err != nil {
			return "", err
		}
	}
	b, err := os.ReadFile(p)
	return strings.TrimSpace(string(b)), err
}

// RandToken is Python's secrets.token_urlsafe(n).
func RandToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	const hex = "0123456789abcdef"
	out := make([]byte, 2*n)
	for i, x := range b {
		out[2*i], out[2*i+1] = hex[x>>4], hex[x&15]
	}
	return string(out)
}

// Deps is what every area package gets from the app.
type Deps struct {
	Cfg     *Config
	Log     *slog.Logger
	Signer  *Signer
	Uploads *Uploads
	// Guard wraps a handler with the app login (APP_AUTH); every /api route except the signed links uses it.
	Guard func(http.Handler) http.Handler
}

// Area is the interface every area package exposes; the app mounts its routes and tools.
type Area interface {
	// Routes registers the HTTP routes (Go 1.22 patterns like "GET /api/moodle/courses/{id}") on mux.
	// Guarded routes wrap themselves with Deps.Guard; signed link routes stay public.
	Routes(mux *http.ServeMux)
	// Tools are the MCP tools of the area, in the order of the Python TOOLS dict.
	Tools() []Tool
}

type originKey struct{}

// WithOrigin stores the public origin (scheme://host) of the MCP request, for signed links in tool answers.
func WithOrigin(ctx context.Context, origin string) context.Context {
	return context.WithValue(ctx, originKey{}, origin)
}

// Origin is the public origin of the current MCP request ("" outside one).
func Origin(ctx context.Context) string {
	s, _ := ctx.Value(originKey{}).(string)
	return s
}

// RequestOrigin is scheme://host of r as the proxy saw it (x-forwarded-proto, x-forwarded-host).
func RequestOrigin(r *http.Request) string {
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	scheme := r.Header.Get("X-Forwarded-Proto")
	if scheme == "" {
		scheme = "http"
		if r.TLS != nil {
			scheme = "https"
		}
	}
	return scheme + "://" + host
}
